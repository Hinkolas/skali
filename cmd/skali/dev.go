package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/cliconfig"
	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/cliprompt"
	"github.com/Hinkolas/skali/internal/clirender"
	"github.com/Hinkolas/skali/internal/devports"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/localdev"
	"github.com/Hinkolas/skali/internal/manifest"
	"github.com/Hinkolas/skali/internal/utils"
	versionpkg "github.com/Hinkolas/skali/internal/version"
)

const localRemoteName = cliconfig.LocalRemoteName

// devRemote is the dev group's --remote: the local platform runs at the
// release that remote's cluster runs. The dispatcher reads the same flag
// before cobra does; dev itself only names it in the reason line.
var devRemote string

const localEnvironmentName = "local"

func newDevCommand() *cobra.Command {
	var envFile, skalidImage, platform string
	var detach, force, rebuild, preview, pruneValues, pickEnvFile bool
	// runUp is the project verb: shared by bare skali dev and skali dev up,
	// the way docker compose and compose up are the same command.
	runUp := func(command *cobra.Command, args []string) error {
		// The whole session runs on one signal-scoped context: INT,
		// TERM, and HUP (a closed terminal) all end it, and the
		// epilogue pauses the project unless -d asked for a background
		// project.
		sessionCtx, stopSignals := signal.NotifyContext(command.Context(),
			os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignals()
		command.SetContext(sessionCtx)

		var window atomic.Value // open artifact window's deployment ID
		window.Store("")

		// Dev-block applications run on the host instead of building,
		// unless --preview asks for the full in-cluster deployment.
		// They are child processes of this session, so a detached
		// session cannot host them.
		project, err := loadLocalProject("", command.ErrOrStderr())
		if err != nil {
			return err
		}
		devApps := map[string]manifest.Dev{}
		if !preview {
			devApps = devApplications(project)
		}
		if detach && len(devApps) > 0 {
			return fmt.Errorf("--detach cannot host local dev processes (%s); "+
				"use --preview for a detached full deployment",
				strings.Join(utils.SortedKeys(devApps), ", "))
		}
		// Host ports are resolved up front so a busy pin fails before
		// any platform or server work: manifest pins verbatim, every
		// other service port deterministically auto-allocated. One
		// allocator spans the session so applications never collide.
		devPorts := map[string]map[string]int{}
		if len(devApps) > 0 {
			allocator := devports.Default()
			for _, key := range utils.SortedKeys(devApps) {
				allocated, err := allocator.Allocate(
					project.Result.Definition.Name, key,
					kubernetes.InterceptPortNames(project.Result.Definition.Applications[key]),
					devApps[key].Ports)
				if err != nil {
					return err
				}
				devPorts[key] = allocated
			}
		}

		if _, err := ensureLocalPlatform(command, skalidImage, false); err != nil {
			if sessionCtx.Err() != nil {
				return errors.New("interrupted")
			}
			return err
		}
		// followWithChildren starts the host dev processes (none under
		// --preview) and hands the session to the log follow.
		followWithChildren := func(api *client.Client, environmentID string) error {
			var children *devChildren
			var mux *logMux
			if len(devApps) > 0 {
				mux = newLogMux(command.OutOrStdout())
				var err error
				children, err = startDevChildren(sessionCtx, mux, command.OutOrStdout(),
					api, environmentID, project.Root, devApps, devPorts)
				if err != nil {
					if sessionCtx.Err() != nil {
						return finishInterrupted(command, window.Load().(string), detach)
					}
					return err
				}
			}
			return devFollowLogs(command, api, environmentID, &window, children, mux)
		}
		// A run already holding the environment's slot (a rollout still
		// settling, a pause finishing) is resolved before the deploy
		// flow: adopt it instead of failing with deployment_in_flight,
		// or cancel it when --force asked for a fresh deploy. A failed
		// environment lookup means nothing is deployed yet.
		attachToRunning := func(api *client.Client, environmentID string) error {
			printDevReady(command, api, environmentID, devPorts)
			if detach {
				return nil
			}
			if len(devApps) > 0 {
				out := command.OutOrStdout()
				fmt.Fprintf(out, "  %s\n", clirender.StyleFor(out).Yellow(
					"note: attached to an in-flight run; route interception may lag until the next deploy"))
			}
			return followWithChildren(api, environmentID)
		}
		if api, environmentID, err := localProjectEnvironment(command); err == nil {
			action, err := devResolveInFlight(sessionCtx, command.OutOrStdout(),
				api, environmentID, force || rebuild)
			if sessionCtx.Err() != nil {
				return finishInterrupted(command, window.Load().(string), detach)
			}
			if err != nil {
				return err
			}
			switch action {
			case devInFlightDetached:
				return nil
			case devInFlightAttached:
				return attachToRunning(api, environmentID)
			}
		}
		opts := &deployOptions{
			Remote:             localRemoteName,
			Environment:        localEnvironmentName,
			EnvFile:            envFile,
			PickEnvFile:        pickEnvFile,
			AutoEnvFile:        true,
			Yes:                true,
			CreateMissing:      true,
			Platform:           platform,
			Force:              force || rebuild,
			Rebuild:            rebuild,
			PruneValues:        pruneValues,
			Attach:             attachSessionEnds,
			OnDeploymentOpened: func(id string) { window.Store(id) },
			OnDeploymentClosed: func() { window.Store("") },
			SkipReadySummary:   true,
			SkipLineage:        true,
		}
		if len(devApps) > 0 {
			opts.LocalApplications = make(map[string]client.LocalApplication, len(devApps))
			for key := range devApps {
				opts.LocalApplications[key] = client.LocalApplication{Ports: devPorts[key]}
			}
		}
		var outcome string
		for attempt := 0; ; attempt++ {
			var err error
			outcome, err = runDeployFlow(command, opts, false)
			if sessionCtx.Err() != nil {
				return finishInterrupted(command, window.Load().(string), detach)
			}
			if err == nil {
				break
			}
			// A run can still take the slot between the up-front check
			// and the open (a cancelled deployment's fallback reconcile,
			// a concurrent session); resolve it the same way instead of
			// surfacing the 409, with a cap so a pathological server
			// cannot loop us forever.
			if !isDeploymentInFlight(err) || attempt >= 2 {
				return err
			}
			api, environmentID, lookupErr := localProjectEnvironment(command)
			if lookupErr != nil {
				return err
			}
			action, resolveErr := devResolveInFlight(sessionCtx, command.OutOrStdout(),
				api, environmentID, force || rebuild)
			if sessionCtx.Err() != nil {
				return finishInterrupted(command, window.Load().(string), detach)
			}
			if resolveErr != nil {
				return resolveErr
			}
			switch action {
			case devInFlightDetached:
				return nil
			case devInFlightAttached:
				return attachToRunning(api, environmentID)
			}
		}
		api, environmentID, err := localProjectEnvironment(command)
		if err != nil {
			return err
		}
		printDevReady(command, api, environmentID, devPorts)
		if detach || outcome == deployOutcomeDetached {
			return nil
		}
		return followWithChildren(api, environmentID)
	}
	command := &cobra.Command{
		Use:   "dev",
		Short: "Run the project on the local Skali platform",
		Long: "Bare skali dev (shorthand for skali dev up) is the complete paved\n" +
			"path: it ensures the disposable local platform (k3d cluster with\n" +
			"in-cluster skalid, Postgres, and registry), builds and deploys the\n" +
			"current project, attaches to the rollout, and follows the runtime\n" +
			"logs. Like docker compose, ending the session (Ctrl-C, closing the\n" +
			"terminal) pauses the project; its data is retained and the next\n" +
			"skali dev brings it back. Pressing d while the logs follow detaches\n" +
			"instead: the session ends and the project keeps running, as if\n" +
			"started with -d. A rollout already in flight is adopted: dev\n" +
			"attaches to it instead of failing; --force cancels it and\n" +
			"redeploys. Use -d for a background project that keeps running,\n" +
			"skali dev down to pause it explicitly, and skali dev list to see\n" +
			"everything on the local platform. The platform runs the same\n" +
			"Skali release as the project's target cluster (the checkout\n" +
			"binding, else the current remote, else this skali), using that release\n" +
			"in one local cluster; skali dev upgrade moves it to a newer release in\n" +
			"place. The platform lifecycle lives under skali dev start, stop,\n" +
			"upgrade, and reset. Values come from the env file remembered for the local\n" +
			"environment in .skali/ (a lone .env/.env.* file is taken as is, several\n" +
			"are picked from once); --pick-env-file asks again. Local values never\n" +
			"leave this machine.",
		Args: cobra.NoArgs,
		RunE: runUp,
		// The nearest PersistentPreRun wins in cobra; the root's own hook
		// only records completion requests, which dev never completes.
		PersistentPreRunE: func(command *cobra.Command, args []string) error {
			if devRemote == localRemoteName {
				return errors.New("--remote local names the platform dev runs, not a release; " +
					"pass a remote cluster to run its release locally")
			}
			return nil
		},
	}
	command.PersistentFlags().StringVar(&skalidImage, "skalid-image", "",
		"control-plane image for the local platform (defaults to the recorded image, "+
			"the published image of a released skali, or a working-tree build)")
	command.PersistentFlags().Bool("offline", false, "use the recorded target release without contacting the remote or downloading a CLI")
	command.PersistentFlags().StringVar(&devRemote, "remote", "",
		"run the local platform at the release this remote's cluster runs, ignoring the checkout binding and the current remote")

	up := &cobra.Command{
		Use:   "up",
		Short: "Build, deploy, and attach to the current project (same as bare skali dev)",
		Args:  cobra.NoArgs,
		RunE:  runUp,
	}
	// The project flags live on both spellings of the verb, bound to the
	// same variables; only one of the two ever runs per invocation.
	addProjectFlags := func(c *cobra.Command) {
		c.Flags().StringVar(&envFile, "env-file", "",
			"explicit local env file for this run only (default: the choice remembered for local, else the lone .env/.env.* file, else a one-time pick)")
		c.Flags().BoolVar(&pickEnvFile, "pick-env-file", false,
			"ask which env file (or the stored values) to use and remember the answer")
		c.Flags().StringVar(&platform, "platform", "",
			"override the build platform(s), e.g. linux/amd64 or a comma list (default: the cluster architecture)")
		c.Flags().BoolVarP(&detach, "detach", "d", false,
			"exit once the rollout settles instead of following runtime logs")
		c.Flags().BoolVar(&force, "force", false,
			"deploy even when nothing changed, cancelling any in-flight run first; application workloads are restarted (data is untouched)")
		c.Flags().BoolVar(&rebuild, "rebuild", false,
			"rebuild and re-import artifacts without caches, picking up moved base images (implies --force)")
		c.Flags().BoolVar(&preview, "preview", false,
			"build and deploy every application in the cluster, ignoring dev blocks; no local dev processes run")
		c.Flags().BoolVar(&pruneValues, "prune-values", false,
			"remove stored values the manifest no longer references as part of this deployment")
	}
	addProjectFlags(command)
	addProjectFlags(up)

	status := &cobra.Command{
		Use:   "status",
		Short: "Show platform and current-project state",
		Args:  cobra.NoArgs,
		RunE:  runDevStatus,
	}

	status.Flags().Bool("project-only", false, "internal project inspection continuation")
	_ = status.Flags().MarkHidden("project-only")

	logs := &cobra.Command{
		Use:               "logs [service]",
		Short:             "Stream the local project's runtime logs",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServiceArg,
		RunE: func(command *cobra.Command, args []string) error {
			service := ""
			if len(args) == 1 {
				service = args[0]
			}
			api, environmentID, err := localProjectEnvironment(command)
			if err != nil {
				return err
			}
			return streamRuntimeLogs(command, api, environmentID, service)
		},
	}

	var purge, yes bool
	down := &cobra.Command{
		Use:   "down",
		Short: "Remove the project from the local platform; data is retained",
		Long: "Removes the current project's running workloads from the local\n" +
			"platform, like docker compose down: the cluster and every other\n" +
			"project keep running, and this project's volumes, values, and\n" +
			"revision history are retained, so the next skali dev brings it\n" +
			"back with its data. With --purge the project's local environment\n" +
			"is destroyed completely, including volumes and all values,\n" +
			"revisions, and history; that decision is one-way.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			return runDevDown(command, purge, yes)
		},
	}
	down.Flags().BoolVar(&purge, "purge", false, "destroy the environment completely, including volumes and all data")
	down.Flags().BoolVar(&yes, "yes", false, "skip the confirmation for --purge")

	ls := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List projects on the local platform",
		Args:    cobra.NoArgs,
		RunE:    runDevLs,
	}

	stop := &cobra.Command{
		Use:   "stop",
		Short: "Stop the running local platform; state is retained",
		Args:  cobra.NoArgs,
		RunE:  runDevStop,
	}

	var startForce bool
	start := &cobra.Command{
		Use:   "start",
		Short: "Start the local platform, creating it when absent",
		Long: "Boots the local platform: creates it when absent, starts it when\n" +
			"stopped, and leaves a running one untouched beyond a health check.\n" +
			"Project data survives a stop/start cycle. --force runs a full\n" +
			"converge pass (re-applying the complete platform bundle) even when\n" +
			"the platform looks healthy; it is the repair verb for a platform\n" +
			"whose recorded state lies. The platform's release is this skali's;\n" +
			"an older release or k3s pin needs skali dev upgrade first.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			clusterStatus, err := localdev.Status(command.Context())
			if err != nil {
				return err
			}
			if _, err := ensureLocalPlatform(command, skalidImage, startForce); err != nil {
				return err
			}
			out := command.OutOrStdout()
			if clusterStatus == localdev.ClusterAbsent {
				fmt.Fprintf(out, "%slocal platform created and running\n",
					clirender.StyleFor(out).Check())
				return nil
			}
			fmt.Fprintf(out, "%slocal platform running; state is retained\n",
				clirender.StyleFor(out).Check())
			return nil
		},
	}
	start.Flags().BoolVar(&startForce, "force", false,
		"force a full converge pass even when the platform looks healthy")

	var resetYes bool
	reset := &cobra.Command{
		Use:   "reset",
		Short: "Destroy the local dev platform completely",
		Long: "Deletes the fixed local cluster and its data, even if its installation record is missing,\n" +
			"together with its development CA. Requires confirmation or --yes. Moving to a newer\n" +
			"release does not need it: skali dev upgrade keeps the platform's data and CA.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, args []string) error {
			return runDevReset(command, resetYes)
		},
	}
	reset.Flags().BoolVar(&resetYes, "yes", false, "skip the confirmation")

	command.AddCommand(up, status, logs, newDevExecCommand(), newDevSQLCommand(), newDevRunCommand(),
		newDevValuesCommand(), newDevTrustCommand(), newDevProxyCommand(), newDevExposeCommand(),
		down, ls, stop, start, newDevUpgradeCommand(&skalidImage), reset)
	return command
}

// runDevStop stops the fixed local platform without resolving a remote.
func runDevStop(command *cobra.Command, args []string) error {
	ctx := command.Context()
	unlock, err := localdev.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := localdev.LoadState()
	if errors.Is(err, localdev.ErrNotInstalled) {
		fmt.Fprintln(command.OutOrStdout(), "no local platform is installed")
		return nil
	}
	if err != nil {
		return err
	}
	status, err := localdev.Status(ctx)
	if err != nil {
		return err
	}
	if status == localdev.ClusterAbsent {
		fmt.Fprintln(command.OutOrStdout(), "local platform cluster is absent; retained installation record can be cleared with skali dev reset")
		return nil
	}
	if status == localdev.ClusterStopped {
		fmt.Fprintln(command.OutOrStdout(), "local platform is already stopped; state is retained")
		return nil
	}
	if status == localdev.ClusterRunning {
		if err := localdev.Stop(ctx); err != nil {
			return err
		}
	}
	fmt.Fprintf(command.OutOrStdout(), "stopped local platform %s (%s); state is retained\n", localdev.ClusterName(), platformLabel(localdev.Record{Version: state.Version}))
	return nil
}

func platformLabel(record localdev.Record) string {
	if record.Version == "" {
		return "working tree"
	}
	return "skalid " + record.Version
}

func requireRunningPlatform(ctx context.Context) error {
	state, err := localdev.LoadState()
	if err != nil {
		return err
	}
	if err := localdev.CheckVersion(state); err != nil {
		return err
	}
	status, err := localdev.Status(ctx)
	if err != nil {
		return err
	}
	if status != localdev.ClusterRunning {
		return errors.New("local platform is not running; run skali dev")
	}
	return nil
}

// runDevDown tears the current project down on the local platform. Plain
// down is reversible (data is retained) and needs no confirmation; purge
// demands the typed project name unless --yes.
func runDevDown(command *cobra.Command, purge, yes bool) error {
	ctx := command.Context()
	out := command.OutOrStdout()
	style := clirender.StyleFor(out)
	project, err := readLocalProject("", nil)
	if err != nil {
		return err
	}
	name := project.Result.Definition.Name
	api, environmentID, err := localProjectEnvironment(command)
	if err != nil {
		return fmt.Errorf("%s is not on the local platform: %w", name, err)
	}

	if purge && !yes {
		fmt.Fprintln(out, style.BoldRed(fmt.Sprintf("This destroys the local environment of %s completely:", name)))
		fmt.Fprintln(out, "  its namespace including all volumes, and its values,")
		fmt.Fprintln(out, "  revisions, and history on the local platform.")
		fmt.Fprintln(out, "Nothing outside this machine is affected.")
		confirmed, err := cliprompt.New(os.Stdin, out).Confirm(ctx, cliprompt.ConfirmOptions{
			Title: fmt.Sprintf("Purge %s from the local platform?", name),
		})
		if err != nil {
			return err
		}
		if !confirmed {
			return errors.New("aborted")
		}
	}

	status, err := teardownLocalEnvironment(ctx, out, api, environmentID, name, purge)
	if err != nil {
		return err
	}
	if status == "detached" || status == "interrupted" {
		return nil
	}

	if purge {
		if err := waitEnvironmentGone(ctx, api, environmentID,
			"the purge is still finishing on the server; check skali dev list"); err != nil {
			return err
		}
		fmt.Fprintf(out, "\n%s%s is purged from the local platform; nothing of it remains\n",
			style.Check(), name)
		return nil
	}
	fmt.Fprintf(out, "\n%s%s is down; its data is retained\n", style.Check(), name)
	fmt.Fprintf(out, "  %s  skali dev\n", style.Dim("bring it back"))
	return nil
}

// teardownLocalEnvironment issues the teardown (with the recorded-password
// reauth retry) and attaches to its run; shared by skali dev down and the
// session's pause-on-exit.
func teardownLocalEnvironment(ctx context.Context, out io.Writer, api *client.Client,
	environmentID, name string, purge bool) (string, error) {
	style := clirender.StyleFor(out)
	runID, existing, err := api.TeardownEnvironment(ctx, environmentID, purge)
	if isReauthRequired(err) {
		if err := reauthLocal(ctx, api); err != nil {
			return "", err
		}
		runID, existing, err = api.TeardownEnvironment(ctx, environmentID, purge)
	}
	if err != nil {
		return "", err
	}

	verb := "take down"
	if purge {
		verb = "purge"
	}
	fmt.Fprintf(out, "%s %s  %s %s\n", style.Dim("run"), style.Bold(runID), verb, name)
	if existing {
		fmt.Fprintln(out, style.Dim("already running; this follows it instead of starting another"))
	}
	outcome, err := attachRunMode(ctx, out, api, runID, localRemoteName, attachSessionEnds)
	if err != nil {
		// The purge epilogue deletes the environment row and every run
		// with it; losing the run mid-poll means the purge finished.
		if !purge || !isNotFound(err) {
			return "", err
		}
		outcome = attachOutcome{Status: "succeeded"}
	}
	switch outcome.Status {
	case "succeeded", "detached", "interrupted":
		return outcome.Status, nil
	case "failed":
		return "", failedRunError(runID, outcome.Failure)
	default:
		return "", fmt.Errorf("run %s %s", runID, outcome.Status)
	}
}

// finishInterrupted is the signaled session's epilogue, on a fresh context
// (the session context is already dead and on SIGHUP the terminal may be
// gone, so prints are best-effort): close an interrupted artifact window so
// the pause is not refused as an in-flight deployment, then pause the
// project unless -d asked for a background one.
func finishInterrupted(command *cobra.Command, window string, keepRunning bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	out := command.OutOrStdout()
	style := clirender.StyleFor(out)

	project, projectErr := readLocalProject("", nil)
	cfg, cfgErr := cliconfig.Load()
	if projectErr != nil || cfgErr != nil || cfg.Remotes[localRemoteName] == nil {
		return errors.New("interrupted")
	}
	localRemote := cfg.Remotes[localRemoteName]
	api := remoteClient(cfg, localRemote)

	if window != "" {
		// The interrupted build client owns the open window; failing it
		// discards the staged values and unblocks the pause immediately
		// instead of after the stale-build sweep.
		if err := api.FailDeployment(ctx, window, "the local build was interrupted"); err != nil {
			fmt.Fprintf(out, "%s\n", style.Dim("close interrupted deployment: "+err.Error()))
		}
	}
	if keepRunning {
		return errors.New("interrupted")
	}
	name := project.Result.Definition.Name
	_, environmentID, err := resolveEnvironmentIDs(ctx, api, name, localEnvironmentName)
	if err != nil {
		// Nothing deployed yet, nothing to pause.
		return errors.New("interrupted")
	}
	fmt.Fprintf(out, "\npausing %s\n", name)
	status, err := teardownLocalEnvironment(ctx, out, api, environmentID, name, false)
	if err != nil {
		return err
	}
	switch status {
	case "detached":
		fmt.Fprintln(out, "the pause continues on the server; check skali dev list")
		return nil
	case "interrupted":
		// The epilogue's own deadline expired while the server was still
		// finishing; claiming a completed pause here would be a guess.
		fmt.Fprintln(out, "the pause is still finishing on the server; check skali dev list")
		return nil
	}
	fmt.Fprintf(out, "\n%s%s is paused; its data is retained\n", style.Check(), name)
	fmt.Fprintf(out, "  %s  skali dev\n", style.Dim("bring it back"))
	return nil
}

// dev in-flight resolutions: what devResolveInFlight decided about a run
// already holding the environment's slot.
const (
	devInFlightProceed  = "proceed"  // slot free (or freed): run the deploy flow
	devInFlightAttached = "attached" // adopted a deployment run to success: skip the deploy flow
	devInFlightDetached = "detached" // the user detached during the attach; the session epilogue decides
)

// devResolveInFlight inspects the local environment's run slot before the
// deploy flow. A running deployment run is adopted (attach instead of the
// deployment_in_flight error) and --force cancels it for a fresh deploy. A
// running teardown or reconcile is waited out but never cancelled without
// --force: their journal rows do not drive the underlying work, so
// cancelling would only misreport it.
func devResolveInFlight(ctx context.Context, out io.Writer, api *client.Client,
	environmentID string, force bool) (string, error) {
	running, err := findRunningRun(ctx, api, environmentID)
	if err != nil || running == nil {
		// Lookup errors resurface in the deploy flow with full context.
		return devInFlightProceed, nil
	}
	style := clirender.StyleFor(out)
	if force {
		fmt.Fprintf(out, "cancelling in-flight %s run %s (--force)\n",
			running.Kind, style.Bold(running.ID))
		if _, err := api.CancelRun(ctx, running.ID); err != nil && !isRunAlreadyFinished(err) {
			return "", err
		}
		return devInFlightProceed, nil
	}
	if running.Kind != "deployment" {
		fmt.Fprintf(out, "a %s is in flight; waiting for run %s to finish\n",
			running.Kind, style.Bold(running.ID))
		outcome, err := attachRunMode(ctx, out, api, running.ID, localRemoteName, attachSessionEnds)
		if err != nil {
			return "", err
		}
		if outcome.Status == "detached" || outcome.Status == "interrupted" {
			return devInFlightDetached, nil
		}
		return devInFlightProceed, nil
	}
	fmt.Fprintf(out, "a deployment is already in flight; attaching to run %s\n",
		style.Bold(running.ID))
	outcome, err := attachRunMode(ctx, out, api, running.ID, localRemoteName, attachSessionEnds)
	if err != nil {
		return "", err
	}
	switch outcome.Status {
	case "succeeded":
		fmt.Fprintln(out, "\n"+style.Check()+style.Bold(style.Green("ready")))
		return devInFlightAttached, nil
	case "failed":
		return "", failedRunError(running.ID, outcome.Failure)
	case "cancelled":
		return "", fmt.Errorf("run %s was cancelled", running.ID)
	default:
		return devInFlightDetached, nil
	}
}

// findRunningRun returns the environment's running run, or nil. At most one
// can exist (the journal's unique running-run index); pending runs never
// hold the slot.
func findRunningRun(ctx context.Context, api *client.Client, environmentID string) (*client.Run, error) {
	runs, err := api.ListRuns(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	for index := range runs {
		if runs[index].Status == "running" {
			return &runs[index], nil
		}
	}
	return nil, nil
}

// devFollowLogs hands the rest of the session to the runtime logs. On a
// terminal the d key detaches: the follow ends and the project keeps
// running, exactly as if the session had started with -d; host dev
// processes are terminated first, since they cannot outlive the CLI.
// Everything else that ends the logs terminates the children and reaches
// the epilogue, which pauses the project.
func devFollowLogs(command *cobra.Command, api *client.Client, environmentID string,
	window *atomic.Value, children *devChildren, mux *logMux) error {
	out := command.OutOrStdout()
	sessionCtx := command.Context()
	followCtx := sessionCtx
	var detached atomic.Bool
	keys, restoreTerminal := watchDetachKey()
	defer restoreTerminal()
	if keys != nil {
		var cancelFollow context.CancelFunc
		followCtx, cancelFollow = context.WithCancel(sessionCtx)
		defer cancelFollow()
		go func() {
			select {
			case <-keys:
				detached.Store(true)
				cancelFollow()
			case <-followCtx.Done():
			}
		}()
		fmt.Fprintln(out,
			"\nfollowing logs; Ctrl-C pauses the project, d detaches and keeps it running")
	} else {
		fmt.Fprintln(out,
			"\nfollowing logs; Ctrl-C pauses the project (skali dev -d keeps it running)")
	}
	// Cluster lines interleave with child output through the mux; the pod
	// prefix printLogEvent writes already labels them.
	followOut := out
	if mux != nil {
		followOut = mux.Writer("")
	}
	if err := followRuntimeLogs(followCtx, followOut, api, environmentID, ""); err != nil {
		children.Terminate(childGrace)
		return err
	}
	// A dead session context wins over a simultaneous keypress: the user's
	// Ctrl-C asked for the pause. Children terminate on both paths.
	children.Terminate(childGrace)
	if detached.Load() && sessionCtx.Err() == nil {
		style := clirender.StyleFor(out)
		fmt.Fprintf(out, "\n%sdetached; the project keeps running\n", style.Check())
		if children != nil {
			fmt.Fprintln(out, "  local dev processes stopped; apps with dev blocks are down until the next skali dev")
		}
		fmt.Fprintf(out, "  %s  skali dev\n", style.Dim("reattach"))
		fmt.Fprintf(out, "  %s     skali dev down\n", style.Dim("pause"))
		return nil
	}
	return finishInterrupted(command, window.Load().(string), false)
}

// waitEnvironmentGone polls until the purged environment's row is deleted;
// the 404 is the authoritative completion signal.
func waitEnvironmentGone(ctx context.Context, api *client.Client, environmentID, stillFinishing string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := api.GetEnvironment(ctx, environmentID)
		if isNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New(stillFinishing)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// reauthLocal refreshes the sudo window with the recorded bootstrap
// credentials: the local platform's admin password already lives on this
// machine, so prompting would be theater.
func reauthLocal(ctx context.Context, api *client.Client) error {
	state, err := localdev.LoadState()
	if err != nil || state.AdminPassword == "" {
		return errors.New("recent authentication required; run skali dev start first")
	}
	if err := api.Reauthenticate(ctx, state.AdminPassword); err != nil {
		return fmt.Errorf("reauthenticate against the local platform: %w", err)
	}
	return nil
}

func isReauthRequired(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "reauth_required"
}

func isNotFound(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 404
}

func isDeploymentInFlight(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "deployment_in_flight"
}

// isRunAlreadyFinished matches the cancel endpoint's refusal to cancel a
// terminal run; for --force the slot is free either way.
func isRunAlreadyFinished(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "conflict"
}

// runDevLs lists every project on the local platform with the state of its
// environments, the docker compose ls of the local cluster. One request:
// the daemon's list rollup carries state and revision pointers per
// environment, so the table never asks for a status projection per row.
func runDevLs(command *cobra.Command, args []string) error {
	ctx := command.Context()
	out := command.OutOrStdout()
	if err := requireRunningPlatform(ctx); err != nil {
		return err
	}
	cfg, err := cliconfig.Load()
	if err != nil {
		return err
	}
	localRemote := cfg.Remotes[localRemoteName]
	if localRemote == nil {
		return errors.New("the local platform is not set up; run skali dev start first")
	}
	api := remoteClient(cfg, localRemote)
	projects, err := api.ListProjectSummaries(ctx)
	if err != nil {
		return err
	}
	style := clirender.StyleFor(out)
	fmt.Fprintln(out, style.Dim(fmt.Sprintf("%-24s  %-13s  %-10s  %s", "PROJECT", "ENVIRONMENT", "STATE", "ACTIVE")))
	for _, project := range projects {
		if project.Summary == nil {
			continue
		}
		for _, environment := range project.Summary.Environments {
			// A locked environment lists by name only; its state is not
			// the caller's to see.
			state, active := "locked", "-"
			if environment.State != "" {
				state = environment.State
				if environment.ActiveRevision != nil {
					active = utils.ShortChecksum(environment.ActiveRevision.Checksum)
				}
			}
			fmt.Fprintf(out, "%-24s  %-13s  %s  %s\n", project.Name, environment.Name,
				stateColor(style, fmt.Sprintf("%-10s", state)), active)
		}
	}
	return nil
}

// ensureLocalPlatform brings the platform up and logs the CLI into it,
// storing the local remote.
func ensureLocalPlatform(command *cobra.Command, skalidImage string, forceConverge bool) (*localdev.State, error) {
	if err := refuseWhileProxying(); err != nil {
		return nil, err
	}
	locked, unlock, err := localdev.LockContext(command.Context())
	if err != nil {
		return nil, err
	}
	defer unlock()
	original := command.Context()
	command.SetContext(locked)
	defer command.SetContext(original)
	ctx := command.Context()
	out := command.OutOrStdout()
	if err := localdev.ObsoletePlatforms(); err != nil {
		return nil, err
	}
	recorded, err := localdev.LoadState()
	if err != nil && !errors.Is(err, localdev.ErrNotInstalled) {
		return nil, err
	}
	if err := localdev.CheckVersion(recorded); err != nil {
		return nil, err
	}

	// A released CLI runs only its published platform image.
	if skalidImage != "" && versionpkg.IsRelease(versionpkg.Version) && skalidImage != versionpkg.PublishedSkalidImage(versionpkg.Version) {
		return nil, fmt.Errorf("--skalid-image must be %s for this released CLI", versionpkg.PublishedSkalidImage(versionpkg.Version))
	}
	if platform, ok := versionpkg.PublishedSkalidVersion(skalidImage); ok && !versionpkg.IsRelease(versionpkg.Version) {
		return nil, fmt.Errorf("--skalid-image names released skalid %s; this working-tree CLI requires a development image; omit --skalid-image to build it, or use skali %s for that release", platform, platform)
	}
	fmt.Fprintln(out, devVersionReason())
	if status, err := localdev.Status(ctx); err == nil && status != localdev.ClusterRunning {
		fmt.Fprintln(out, "Local platform is not running. Creating it now.")
	}
	tasks := clirender.NewTasks(out)
	if skalidImage == "" {
		skalidImage = defaultSkalidImage(ctx, tasks)
	}
	progress := &taskProgress{tasks: tasks}
	opts := localdev.EnsureOptions{
		SkalidImage:   skalidImage,
		ForceConverge: forceConverge,
		Progress:      progress,
	}
	state, err := localdev.Ensure(ctx, opts)
	if err != nil {
		progress.Abort()
		// An unrepairable node has one remaining cure, the destructive
		// reset; with a person present it is offered right here instead
		// of round-tripping through the error text.
		if unhealthy, ok := errors.AsType[*localdev.NodeUnhealthyError](err); ok && cliprompt.Interactive() {
			state, err = offerPlatformRecreate(ctx, out, unhealthy, opts)
		}
		if err != nil {
			return nil, err
		}
	}
	// A released platform of another version would refuse this released
	// CLI on its first authenticated request; name the gap and the fix
	// here instead; this also guards an image swapped under the record.
	if err := devSkewError(state.SkalidImage); err != nil {
		return nil, err
	}
	if err := loginLocalRemote(ctx, state); err != nil {
		return nil, err
	}
	maybeTrustCA(ctx, out, state)
	return state, nil
}

// offerPlatformRecreate turns an unrepairable-node failure into the one
// remaining cure when a person is present: the same destructive reset
// skali dev reset performs, behind the same default-No confirm, followed
// by one fresh Ensure. Declining keeps the original error.
func offerPlatformRecreate(ctx context.Context, out io.Writer,
	unhealthy *localdev.NodeUnhealthyError, opts localdev.EnsureOptions) (*localdev.State, error) {
	style := clirender.StyleFor(out)
	fmt.Fprintln(out, style.Red("The local platform cannot be repaired: "+unhealthy.Diagnosis+"."))
	fmt.Fprintln(out, style.BoldRed("Recreating destroys the complete local installation:"))
	fmt.Fprintf(out, "  cluster %s, its volumes, the local registry and its artifacts,\n", localdev.ClusterName())
	fmt.Fprintln(out, "  local Skali state, and all locally deployed project data.")
	fmt.Fprintln(out, "Nothing outside this machine is affected.")
	confirmed, err := cliprompt.New(os.Stdin, out).Confirm(ctx, cliprompt.ConfirmOptions{
		Title: "Destroy and recreate the local installation?",
	})
	if err != nil {
		return nil, err
	}
	if !confirmed {
		return nil, unhealthy
	}
	if err := destroyLocalPlatform(ctx, out); err != nil {
		return nil, err
	}
	// A fresh progress: the failed run's task list is settled and this is
	// a new Ensure from nothing (the state wipe makes it a fresh create).
	progress := &taskProgress{tasks: clirender.NewTasks(out)}
	opts.Progress = progress
	state, err := localdev.Ensure(ctx, opts)
	if err != nil {
		progress.Abort()
		return nil, err
	}
	return state, nil
}

// defaultSkalidImage prefers the recorded image (this platform's own),
// then the image this binary stands for: a released skali runs the
// published image of its release, never a working tree, because the
// platform is that release's replica; a development build builds the
// working tree when it runs inside the repository.
func defaultSkalidImage(ctx context.Context, tasks *clirender.Tasks) string {
	if state, err := localdev.LoadState(); err == nil && state.SkalidImage != "" {
		return state.SkalidImage
	}
	if release := localdev.PlatformVersion(); release != "" {
		image := versionpkg.PublishedSkalidImage(release)
		task := tasks.Start("Pull " + image)
		if err := localdev.EnsureHostImage(ctx, image); err == nil {
			task.Done("")
			return image
		}
		task.Fail()
		return ""
	}
	if root := findRepoRoot(); root != "" {
		task := tasks.Start("Build skalid:dev from the working tree")
		if err := localdev.BuildSkalidImage(ctx, root, "skalid:dev", task.NoteWriter()); err == nil {
			task.Done("")
			return "skalid:dev"
		}
		task.Fail()
	}
	return ""
}

// findRepoRoot detects a skali working tree by its skalid Dockerfile.
func findRepoRoot() string {
	directory, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "build", "skalid.Dockerfile")); err == nil {
			if _, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil {
				return directory
			}
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return ""
		}
		directory = parent
	}
}

// loginLocalRemote authenticates against the local installation with the
// recorded bootstrap credentials and stores the local remote.
func loginLocalRemote(ctx context.Context, state *localdev.State) error {
	cfg, err := cliconfig.Load()
	if err != nil {
		return err
	}
	// The local platform is owned by skali dev, so its identity is always
	// trusted: both paths re-pin whatever the platform answers with, and a
	// recreated platform (invalid token) simply falls through to a fresh
	// login instead of a mismatch prompt.
	existing := cfg.Remotes[localRemoteName]
	if existing != nil && existing.Token != "" {
		probe := client.New(localdev.MasterURL(), existing.Token, caller())
		if _, err := probe.CurrentSession(ctx); err == nil {
			// The address is the CLI's, not the record's: a record from
			// before the edge moved (http on 8080) follows the platform to
			// its current URL, which reauth compares against exactly.
			existing.Master = localdev.MasterURL()
			if observed := probe.ObservedInstance(); observed != "" {
				existing.Instance = observed
			}
			if version := probe.ObservedVersion(); version != "" {
				existing.Version = version
			}
			return cliconfig.Save(cfg)
		}
	}
	api := client.New(localdev.MasterURL(), "", caller())
	result, err := api.Login(ctx, state.AdminEmail, state.AdminPassword)
	if err != nil {
		return fmt.Errorf("log in to the local platform: %w", err)
	}
	if result.Session == nil {
		return errors.New("the local platform unexpectedly demanded a second factor")
	}
	if cfg.Remotes == nil {
		cfg.Remotes = map[string]*cliconfig.Remote{}
	}
	cfg.Remotes[localRemoteName] = &cliconfig.Remote{
		Master:   localdev.MasterURL(),
		Token:    result.Session.Token,
		Instance: api.ObservedInstance(),
		Version:  api.ObservedVersion(),
	}
	return cliconfig.Save(cfg)
}

// localProjectEnvironment resolves the current project's local environment
// through the local remote.
func localProjectEnvironment(command *cobra.Command) (*client.Client, string, error) {
	project, err := readLocalProject("", nil)
	if err != nil {
		return nil, "", err
	}
	if err := requireRunningPlatform(command.Context()); err != nil {
		return nil, "", err
	}
	cfg, err := cliconfig.Load()
	if err != nil {
		return nil, "", err
	}
	localRemote := cfg.Remotes[localRemoteName]
	if localRemote == nil {
		return nil, "", errors.New("the local platform is not set up; run skali dev first")
	}
	api := remoteClient(cfg, localRemote)
	_, environmentID, err := resolveEnvironmentIDs(command.Context(), api,
		project.Result.Definition.Name, localEnvironmentName)
	if err != nil {
		return nil, "", err
	}
	return api, environmentID, nil
}

func runDevStatus(command *cobra.Command, args []string) error {
	ctx := command.Context()
	out := command.OutOrStdout()
	style := clirender.StyleFor(out)
	projectOnly, _ := command.Flags().GetBool("project-only")
	if !projectOnly {
		printRemoteDevSessions(out, style)
	}
	state, err := localdev.LoadState()
	if err != nil && !errors.Is(err, localdev.ErrNotInstalled) {
		return err
	}
	clusterStatus, err := localdev.Status(ctx)
	if err != nil {
		// Asking k3d needs Docker. A machine without an installation,
		// such as a laptop that only runs skali dev proxy, has nothing to
		// report and should not need Docker running to say so.
		if state == nil {
			if !projectOnly {
				fmt.Fprintln(out, "platform   not installed")
			}
			return nil
		}
		return err
	}
	k3sImage, installedRelease, releaseLabel := "unknown k3s", "", "no installation record"
	if state != nil {
		installedRelease = state.Version
		releaseLabel = platformLabel(localdev.Record{Version: state.Version})
		if state.K3sImage != "" {
			k3sImage = state.K3sImage
		}
	}
	// Docker's running bit hides a crash-looping k3s; a node whose
	// apiserver does not answer is reported as what it is, and the
	// project section is skipped (it could only add connection errors).
	if clusterStatus == localdev.ClusterRunning {
		if health := devNodeHealth(ctx); !health.Ready {
			detail := health.Detail
			if detail == "" {
				detail = "the kube apiserver does not answer"
			}
			fmt.Fprintf(out, "platform   %s (cluster %s, %s, %s; %s; skali dev repairs this)\n",
				stateColor(style, "unhealthy"), localdev.ClusterName(), releaseLabel, k3sImage, detail)
			return nil
		}
	}
	if !projectOnly {
		fmt.Fprintf(out, "platform   %s (cluster %s, %s, %s)\n",
			stateColor(style, string(clusterStatus)), localdev.ClusterName(),
			releaseLabel, k3sImage)
		if state != nil && state.Upgrade != nil {
			fmt.Fprintf(out, "upgrade    %s from %s to %s; skali dev upgrade continues it\n",
				stateColor(style, "unfinished"), releaseName(state.Upgrade.FromVersion), releaseName(state.Upgrade.ToVersion))
		}
		if state != nil {
			printRemoteCommand(out)
		}
	}
	if clusterStatus != localdev.ClusterRunning || state == nil {
		return nil
	}
	if err := dispatchDevInspection(command, installedRelease); err != nil {
		return err
	}
	api, environmentID, err := localProjectEnvironment(command)
	if err != nil {
		fmt.Fprintf(out, "project    (not deployed: %v)\n", err)
		return nil
	}
	status, err := api.EnvironmentStatus(ctx, environmentID)
	if err != nil {
		return err
	}
	switch {
	case status.IncompleteRestore != nil:
		fmt.Fprintf(out, "project    %s (restore %s did not complete; its data may be partial: "+
			"re-run the restore, or skali backup accept --remote local)\n",
			stateColor(style, "down"), status.IncompleteRestore.ID)
		return nil
	case status.State == "down":
		fmt.Fprintf(out, "project    %s (workloads removed; data retained; skali dev brings it back)\n",
			stateColor(style, "down"))
		return nil
	case status.State == "releasing":
		fmt.Fprintf(out, "project    %s (purge in progress)\n", stateColor(style, "releasing"))
		return nil
	}
	active := "none"
	if status.ActiveRevision != nil {
		active = utils.ShortChecksum(status.ActiveRevision.Checksum)
	}
	fmt.Fprintf(out, "project    active revision %s (observation %s)\n", active, status.Observation.State)
	for _, service := range status.Services {
		ready := 0
		for _, pod := range service.Pods {
			if pod.Ready {
				ready++
			}
		}
		fmt.Fprintf(out, "  %-24s %s %s%d/%d ready\n",
			service.Type+"."+service.Key,
			stateColor(style, fmt.Sprintf("%-11s", service.Health)),
			replicaDots(style, ready, len(service.Pods)), ready, len(service.Pods))
		for _, route := range service.Routes {
			fmt.Fprintf(out, "    %s\n", routeLine(style, route))
			for _, alias := range route.Aliases {
				fmt.Fprintf(out, "    %s %s\n", style.Dim("alias"), routeLine(style, aliasRoute(alias)))
			}
		}
		for _, diagnostic := range service.Diagnostics {
			fmt.Fprintf(out, "    %s %s\n",
				severityColor(style, diagnostic.Severity+":"), diagnostic.Message)
		}
	}
	return nil
}

// devNodeHealth diagnoses the running node through the local kubeconfig;
// without one (or an unloadable one) the docker-side inspection alone
// answers.
func devNodeHealth(ctx context.Context) localdev.NodeHealth {
	var kubeClient *kube.Client
	if path, err := localdev.KubeconfigPath(); err == nil {
		if client, err := kube.New(path); err == nil {
			kubeClient = client
		}
	}
	return localdev.DiagnoseNode(ctx, kubeClient)
}

// routeLine renders one public route of the local platform: its URL on
// the local edge, a non-default strategy, and the certificate state.
func routeLine(style *clirender.Style, route client.RouteStatus) string {
	line := routeURL(route, localEdgePorts())
	if route.Strategy == "least-requests" {
		line += " (least-requests)"
	}
	if certificate := route.Certificate; certificate != nil {
		detail := stateColor(style, certificate.State)
		if certificate.State != "active" && certificate.Reason != "" {
			detail += " (" + certificate.Reason + ")"
		}
		line += "  cert " + detail
	}
	return line
}

// stateColor paints a lifecycle word by its meaning; padding around the
// word survives because the switch trims before matching.
func stateColor(style *clirender.Style, state string) string {
	switch strings.TrimSpace(state) {
	case "running", "healthy", "active", "succeeded", "ready":
		return style.Green(state)
	case "stopped", "down", "releasing", "progressing", "degraded", "waiting", "pending", "issuing":
		return style.Yellow(state)
	case "failed", "unhealthy", "error", "cancelled", "failing", "expired", "unfinished":
		return style.Red(state)
	}
	return state
}

func severityColor(style *clirender.Style, severity string) string {
	switch strings.TrimSuffix(severity, ":") {
	case "error", "fatal":
		return style.Red(severity)
	case "warning":
		return style.Yellow(severity)
	}
	return style.Dim(severity)
}

// replicaDots draws one dot per replica, green when ready; plain output
// keeps the bare counts.
func replicaDots(style *clirender.Style, ready, total int) string {
	if !style.Enabled || total == 0 {
		return ""
	}
	dots := style.Green(strings.Repeat("●", ready))
	if total > ready {
		dots += style.Dim(strings.Repeat("○", total-ready))
	}
	return dots + " "
}

func runDevReset(command *cobra.Command, yes bool) error {
	ctx, unlock, err := localdev.LockContext(command.Context())
	if err != nil {
		return err
	}
	defer unlock()
	out := command.OutOrStdout()
	style := clirender.StyleFor(out)
	if !yes {
		fmt.Fprintln(out, style.BoldRed("This destroys the local dev platform completely:"))
		fmt.Fprintf(out, "  cluster %s, its volumes, the local registry and its artifacts,\n", localdev.ClusterName())
		fmt.Fprintln(out, "  its Skali state, and all project data deployed to it.")
		fmt.Fprintln(out, "Everything outside this local dev platform is unaffected.")
		confirmed, err := cliprompt.New(os.Stdin, out).Confirm(ctx, cliprompt.ConfirmOptions{
			Title: "Destroy the local platform?",
		})
		if err != nil {
			return err
		}
		if !confirmed {
			return errors.New("aborted")
		}
	}
	return destroyLocalPlatform(ctx, out)
}

// destroyLocalPlatform deletes the cluster and its volumes, removes the
// local installation record, and drops the stored local remote;
// confirmation is the caller's job.
func destroyLocalPlatform(ctx context.Context, out io.Writer) error {
	ctx, unlock, err := localdev.LockContext(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Cleanup must tolerate incomplete remote entries too. Parse before deleting
	// anything, and conditionally remove only the local credentials afterwards.
	cfg, err := cliconfig.LoadForRepair()
	if err != nil {
		return err
	}
	tasks := clirender.NewTasks(out)
	if _, err := localdev.LoadState(); err != nil && !errors.Is(err, localdev.ErrNotInstalled) {
		return err
	}
	// Delete runs even when k3d cluster list omits the cluster: a partial
	// cluster hides from the listing but still holds the name (#232). It
	// must succeed before the record and credentials go, so a failed
	// cleanup can be retried.
	task := tasks.Start("Delete cluster " + localdev.ClusterName() + ", its volumes and network")
	if err := localdev.Delete(ctx); err != nil {
		task.Fail()
		return err
	}
	task.Done("")
	// The CA goes with the record; a trust store entry for it outlives the
	// platform and signs nothing anymore, so say so once.
	trusted, _ := localdev.LoadCA()
	task = tasks.Start("Remove local installation record")
	if err := localdev.RemoveState(); err != nil {
		task.Fail()
		return err
	}
	task.Done("")
	if trusted != nil {
		fmt.Fprintf(out, "  %s\n", clirender.StyleFor(out).Dim("the development CA \""+trusted.CommonName+
			"\" may still sit in your trust store; it signs nothing anymore and can be removed"))
	}

	// Drop the stored local remote; its token died with the cluster.
	return cliconfig.Remove(localRemoteName, cfg.Remotes[localRemoteName])
}

// printDevReady prints the local ready summary: the dashboard, every
// route as a clickable localhost URL, and the host dev process behind an
// intercepted application.
func printDevReady(command *cobra.Command, api *client.Client, environmentID string,
	devPorts map[string]map[string]int) {
	printReadySummary(command.Context(), command.OutOrStdout(), api, environmentID, readySummary{
		Dashboard: localdev.MasterURL(),
		Edge:      localEdgePorts(),
		DevPorts:  devPorts,
	})
}
