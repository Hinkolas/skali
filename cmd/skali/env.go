package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/cliprompt"
	"github.com/Hinkolas/skali/internal/clirender"
	"github.com/Hinkolas/skali/internal/gitsource"
	"github.com/Hinkolas/skali/internal/naming"
)

// newEnvCommand lists and configures a project's environments: access
// ceiling, deploy policy, priority, creation, stop, and removal. Who may do what on
// an environment is skali access; this group is about the environment
// itself.
func newEnvCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "env",
		Short: "List and configure environments",
		Long: "Environments of the checkout's project (or --project). Listing needs\n" +
			"project read, creating needs project maintain (the creator becomes\n" +
			"admin of the new environment), settings, stop, and removal need environment\n" +
			"admin and a recent login. Automatic backups are configured with\n" +
			"skali backup schedule.",
	}
	command.AddCommand(newEnvLsCommand(), newEnvCreateCommand(), newEnvRenameCommand(), newEnvSetCommand(),
		newEnvStopCommand(), newEnvRmCommand())
	return command
}

func newEnvRenameCommand() *cobra.Command {
	var project, remote string
	command := &cobra.Command{
		Use:   "rename <environment> <new-name>",
		Short: "Rename an environment without changing its data or identity",
		Args:  cobra.ExactArgs(2),
		ValidArgsFunction: func(command *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return completeEnvironmentArg(command, args, toComplete)
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(command *cobra.Command, args []string) error {
			if err := naming.CheckKey(args[1]); err != nil {
				return fmt.Errorf("environment name %v", err)
			}
			ctx := command.Context()
			scope, err := resolveEnvScope(ctx, project, args[0], remote)
			if err != nil {
				return err
			}
			var updated *client.Environment
			err = withReauth(ctx, command.OutOrStdout(), bufio.NewReader(command.InOrStdin()), scope.api, func() (err error) {
				updated, err = scope.api.UpdateEnvironmentSettings(ctx, scope.environment.ID, client.EnvironmentSettingsPatch{Name: &args[1]})
				return err
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "renamed environment %s to %s\n", scope.environment.Name, updated.Name)
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	return command
}

func newEnvLsCommand() *cobra.Command {
	var project, remote string
	command := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the project's environments with your access and their settings",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			scope, err := resolveAccessScope(command.Context(), project, "", remote)
			if err != nil {
				return err
			}
			renderEnvironmentTable(command.OutOrStdout(), scope)
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	return command
}

func renderEnvironmentTable(out io.Writer, scope *accessScope) {
	style := clirender.StyleFor(out)
	fmt.Fprintf(out, "%s  %s %s\n\n", style.Dim("project"), scope.project.Name, style.Dim("("+scope.remoteName+")"))
	if len(scope.environments) == 0 {
		fmt.Fprintln(out, style.Dim("no environments; skali env create <name> or skali deploy creates one"))
		return
	}
	bound := ""
	if scope.binding != nil {
		bound = scope.binding.Environment
	}
	rows := make([][]string, 0, len(scope.environments))
	for i := range scope.environments {
		environment := &scope.environments[i]
		name := environment.Name
		if name == bound || slices.Contains(environment.PreviousNames, bound) {
			name += " (bound)"
		}
		if environment.Locked() || environment.Settings == nil {
			rows = append(rows, []string{name, "-", "locked", "-", "-", "-", "-", "-"})
			continue
		}
		created := "-"
		if environment.CreatedAt != nil {
			created = environment.CreatedAt.Local().Format("2006-01-02 15:04")
		}
		rows = append(rows, []string{name, environmentStateLabel(environment.State), environment.Access, environment.Settings.Priority,
			describeDeployPolicy(environment.Settings), environment.Settings.MaxRole,
			describeBackupSchedule(environment.Settings), created})
	}
	renderColumns(out, []string{"NAME", "STATE", "ACCESS", "PRIORITY", "POLICY", "CEILING", "BACKUPS", "CREATED"}, rows)
}

// environmentStateLabel names a desired presence the way the Studio does:
// a down environment is stopped, a releasing one is being removed.
func environmentStateLabel(state string) string {
	switch state {
	case "down":
		return "stopped"
	case "releasing":
		return "removing"
	case "":
		return "-"
	default:
		return state
	}
}

func describeDeployPolicy(settings *client.EnvironmentSettings) string {
	if settings.DeployPolicy != "promote-only" {
		return settings.DeployPolicy
	}
	if len(settings.PromoteFrom) == 0 {
		return "promote-only (from any)"
	}
	return "promote-only (from " + strings.Join(settings.PromoteFrom, ", ") + ")"
}

func newEnvCreateCommand() *cobra.Command {
	var project, remote, priority string
	var yes bool
	command := &cobra.Command{
		Use:               "create <name>",
		ValidArgsFunction: cobra.NoFileCompletions,
		Short:             "Create an environment",
		Long: "Creates an environment in the project; you become its admin. Priority high\n" +
			"(instance admins only) marks an environment that keeps running when\n" +
			"resources are tight; it starts with a read ceiling for inheriting members.",
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			out := command.OutOrStdout()
			style := clirender.StyleFor(out)
			if priority != "" && priority != "normal" && priority != "high" {
				return errors.New("--priority must be normal or high")
			}
			scope, err := resolveAccessScope(ctx, project, "", remote)
			if err != nil {
				return err
			}
			printHeader(out, style,
				headerRow{"remote", scope.remoteName, scope.api.Master()},
				headerRow{"project", scope.project.Name, ""},
				headerRow{"environment", args[0], "new"})
			if !yes {
				description := "You become its admin; members inherit their project role."
				if priority == "high" {
					description = "High priority keeps it running when resources are tight; it starts read-only for inheriting members."
				}
				confirmed, err := promptSession(out, bufio.NewReader(command.InOrStdin())).Confirm(ctx, cliprompt.ConfirmOptions{
					Title:       fmt.Sprintf("Create environment %s in project %s?", args[0], scope.project.Name),
					Description: description,
					Default:     true,
				})
				if err != nil {
					return confirmError(err)
				}
				if !confirmed {
					return errors.New("aborted")
				}
			}
			created, err := scope.api.CreateEnvironment(ctx, scope.project.ID, args[0], priority)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "created environment %s in project %s\n", created.Name, scope.project.Name)
			if created.Settings != nil {
				fmt.Fprintf(out, "%s\n", style.Dim(fmt.Sprintf("priority %s, ceiling %s, deploy policy %s",
					created.Settings.Priority, created.Settings.MaxRole, created.Settings.DeployPolicy)))
				if created.Settings.Priority == "high" {
					fmt.Fprintln(out, style.Dim("high priority starts read-only for inheriting members; consider skali env set --deploy-policy promote-only"))
				}
			}
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	command.Flags().StringVar(&priority, "priority", "", "normal (default) or high (instance admins only)")
	command.Flags().BoolVar(&yes, "yes", false, "skip the confirmation")
	return command
}

func newEnvSetCommand() *cobra.Command {
	var project, environment, remote string
	var maxRole, deployPolicy, promoteFrom, priority, lineage string
	var yes bool
	command := &cobra.Command{
		Use:   "set",
		Short: "Change an environment's ceiling, deploy policy, lineage check, or priority",
		Long: "Changes settings of the bound environment (or --env); only the\n" +
			"flags given change. --max-role caps the roles members inherit from their\n" +
			"project role (explicit per-environment roles and project admins are not\n" +
			"capped). --deploy-policy promote-only refuses direct deploys; --promote-from\n" +
			"names the environments promotions may come from (any to allow every\n" +
			"environment of the project). --lineage holds direct deploys to the commit\n" +
			"the environment runs: enforce refuses a checkout that does not contain it\n" +
			"(environment admins may pass --bypass-protection), warn only says so, off\n" +
			"skips the check. Raising --priority to high is instance admin only.",
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			out := command.OutOrStdout()
			in := bufio.NewReader(command.InOrStdin())
			patch := client.EnvironmentSettingsPatch{}
			if maxRole != "" {
				if !slices.Contains(cellRoles, maxRole) {
					return fmt.Errorf("--max-role must be one of %s", strings.Join(cellRoles, ", "))
				}
				patch.MaxRole = &maxRole
			}
			if deployPolicy != "" {
				if deployPolicy != "direct" && deployPolicy != "promote-only" {
					return errors.New("--deploy-policy must be direct or promote-only")
				}
				patch.DeployPolicy = &deployPolicy
			}
			if command.Flags().Changed("promote-from") {
				sources := []string{}
				if promoteFrom != "any" && promoteFrom != "" {
					for name := range strings.SplitSeq(promoteFrom, ",") {
						if name = strings.TrimSpace(name); name != "" {
							sources = append(sources, name)
						}
					}
				}
				patch.PromoteFrom = &sources
			}
			if priority != "" {
				if priority != "normal" && priority != "high" {
					return errors.New("--priority must be normal or high")
				}
				patch.Priority = &priority
			}
			if lineage != "" {
				if !gitsource.ValidMode(lineage) {
					return errors.New("--lineage must be enforce, warn, or off")
				}
				patch.Lineage = &lineage
			}
			if patch.MaxRole == nil && patch.DeployPolicy == nil && patch.PromoteFrom == nil && patch.Priority == nil && patch.Lineage == nil {
				return errors.New("nothing to change: give --max-role, --deploy-policy, --promote-from, --lineage, and/or --priority")
			}
			scope, err := resolveEnvScope(ctx, project, environment, remote)
			if err != nil {
				return err
			}
			style := clirender.StyleFor(out)
			printHeader(out, style,
				headerRow{"remote", scope.remoteName, scope.api.Master()},
				headerRow{"project", scope.project.Name, ""},
				headerRow{"environment", scope.environment.Name, ""})
			for _, change := range settingsChanges(scope.environment.Settings, patch) {
				fmt.Fprintln(out, "  "+change)
			}
			if !yes {
				confirmed, err := promptSession(out, bufio.NewReader(command.InOrStdin())).Confirm(ctx, cliprompt.ConfirmOptions{
					Title:   fmt.Sprintf("Change environment %s?", scope.environment.Name),
					Default: true,
				})
				if err != nil {
					return confirmError(err)
				}
				if !confirmed {
					return errors.New("aborted")
				}
			}
			var updated *client.Environment
			err = withReauth(ctx, out, in, scope.api, func() (err error) {
				updated, err = scope.api.UpdateEnvironmentSettings(ctx, scope.environment.ID, patch)
				return err
			})
			if err != nil {
				return err
			}
			printEnvironmentSettings(out, scope, updated)
			if patch.Priority != nil && scope.environment.Settings != nil &&
				updated.Settings != nil && scope.environment.Settings.Priority != updated.Settings.Priority {
				// Priority renders live: the kernel moves the application
				// workloads onto the class now, which rolls their pods.
				fmt.Fprintln(out, clirender.StyleFor(out).Dim(
					"application pods roll onto priority class "+priorityClassName(updated.Settings.Priority)))
			}
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	command.Flags().StringVar(&environment, "env", "", "environment to change; defaults to the checkout binding")
	command.Flags().StringVar(&maxRole, "max-role", "", "ceiling for inherited roles: none, read, deploy, maintain, or admin")
	command.Flags().StringVar(&deployPolicy, "deploy-policy", "", "direct or promote-only")
	command.Flags().StringVar(&promoteFrom, "promote-from", "", "comma-separated source environments for promotions, or any")
	command.Flags().StringVar(&priority, "priority", "", "normal or high")
	command.Flags().StringVar(&lineage, "lineage", "",
		"enforce, warn, or off: how direct deploys are held to the commit the environment runs")
	command.Flags().BoolVar(&yes, "yes", false, "skip the confirmation")
	return command
}

// settingsChanges lists what an env set patch changes, as "setting  from
// -> to" rows; the current value is blank when the server never reported
// the settings.
func settingsChanges(current *client.EnvironmentSettings, patch client.EnvironmentSettingsPatch) []string {
	if current == nil {
		current = &client.EnvironmentSettings{}
	}
	var rows []string
	row := func(label, from, to string) {
		if from == "" {
			from = "unset"
		}
		rows = append(rows, fmt.Sprintf("%-14s %s -> %s", label, from, to))
	}
	if patch.MaxRole != nil {
		row("max role", current.MaxRole, *patch.MaxRole)
	}
	if patch.DeployPolicy != nil {
		row("deploy policy", current.DeployPolicy, *patch.DeployPolicy)
	}
	if patch.PromoteFrom != nil {
		from := strings.Join(current.PromoteFrom, ", ")
		if from == "" {
			from = "any"
		}
		to := strings.Join(*patch.PromoteFrom, ", ")
		if to == "" {
			to = "any"
		}
		row("promote from", from, to)
	}
	if patch.Priority != nil {
		row("priority", current.Priority, *patch.Priority)
	}
	if patch.Lineage != nil {
		row("lineage", current.Lineage, *patch.Lineage)
	}
	return rows
}

// resolveEnvScope resolves the environment an env command changes: the
// --env flag, else the checkout binding's environment.
func resolveEnvScope(ctx context.Context, project, environment, remote string) (*accessScope, error) {
	scope, err := resolveAccessScope(ctx, project, environment, remote)
	if err != nil {
		return nil, err
	}
	if scope.environment == nil {
		if scope.binding == nil || scope.binding.Environment == "" {
			return nil, errEnvironmentRequired
		}
		scope.environment = findEnvironment(scope.environments, scope.binding.Environment)
		if scope.environment == nil {
			return nil, fmt.Errorf("environment %s does not exist in project %s on %s",
				scope.binding.Environment, scope.project.Name, scope.api.Master())
		}
	}
	return scope, nil
}

// priorityClassName mirrors the server's mapping of an environment priority
// to the PriorityClass its application pods carry (internal/layout); the
// CLI names it in its note without importing the cluster packages.
func priorityClassName(priority string) string {
	if priority == "high" {
		return "skali-high"
	}
	return "skali-normal"
}

func printEnvironmentSettings(out io.Writer, scope *accessScope, environment *client.Environment) {
	style := clirender.StyleFor(out)
	fmt.Fprintf(out, "environment    %s %s\n", environment.Name,
		style.Dim("("+scope.project.Name+" on "+scope.remoteName+")"))
	if environment.Settings == nil {
		return
	}
	fmt.Fprintf(out, "max role       %s\n", environment.Settings.MaxRole)
	fmt.Fprintf(out, "deploy policy  %s\n", describeDeployPolicy(environment.Settings))
	fmt.Fprintf(out, "priority       %s\n", environment.Settings.Priority)
	if environment.Settings.Lineage != "" {
		fmt.Fprintf(out, "lineage        %s\n", environment.Settings.Lineage)
	}
	fmt.Fprintf(out, "backups        %s\n", describeBackupScheduleLong(environment.Settings.Backup))
}

func newEnvStopCommand() *cobra.Command {
	var project, remote string
	var yes, detach bool
	command := &cobra.Command{
		Use:               "stop <name>",
		Short:             "Stop an environment's workloads but keep its data",
		ValidArgsFunction: completeEnvironmentArg,
		Long: "Takes the running workloads down. The namespace with its volumes, the values,\n" +
			"revisions, and history stay, and the next deploy starts the environment\n" +
			"again. The command follows the stop until it is done; --detach returns\n" +
			"right away, and running it again while the stop is in progress follows that\n" +
			"stop. Environment admin and a recent login are required.",
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			out := command.OutOrStdout()
			in := bufio.NewReader(command.InOrStdin())
			style := clirender.StyleFor(out)
			scope, err := resolveAccessScope(ctx, project, args[0], remote)
			if err != nil {
				return err
			}
			environment := scope.environment
			if environment.State == "releasing" {
				return fmt.Errorf("environment %s is being removed", environment.Name)
			}
			if !yes {
				confirmed, err := promptSession(out, in).Confirm(ctx, cliprompt.ConfirmOptions{
					Title: fmt.Sprintf("Stop environment %s of project %s on %s?",
						environment.Name, scope.project.Name, scope.remoteName),
					Description: "Its workloads go down; values, revisions, and volumes stay, " +
						"and the next deploy starts it again.",
				})
				if err != nil {
					return confirmError(err)
				}
				if !confirmed {
					return errors.New("aborted")
				}
			}
			var runID string
			var existing bool
			err = withReauth(ctx, out, in, scope.api, func() (err error) {
				runID, existing, err = scope.api.TeardownEnvironment(ctx, environment.ID, false)
				return err
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%s %s  stop %s\n", style.Dim("run"), style.Bold(runID), environment.Name)
			if existing {
				fmt.Fprintln(out, style.Dim("the stop was already running; this follows it instead of starting another"))
			}
			if detach {
				fmt.Fprintln(out, style.Dim("follow it with "+runAttachHint(remote, runID)))
				return nil
			}
			finished, err := followTeardown(ctx, out, scope.api, runID, remote, false)
			if err != nil || !finished {
				return err
			}
			fmt.Fprintf(out, "\n%s%s is stopped; its data is retained and the next deploy starts it again\n",
				style.Check(), environment.Name)
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	command.Flags().BoolVar(&yes, "yes", false, "skip the confirmation")
	command.Flags().BoolVar(&detach, "detach", false, "start the stop and return without following it")
	return command
}

func newEnvRmCommand() *cobra.Command {
	var project, remote string
	var yes, detach bool
	command := &cobra.Command{
		Use:               "remove <name>",
		Aliases:           []string{"rm"},
		Short:             "Remove an environment with its workloads, volumes, values, revisions, and history",
		ValidArgsFunction: completeEnvironmentArg,
		Long: "Purges the environment: the namespace with its volumes, the databases and\n" +
			"buckets with their data, and the environment with all values, revisions, and\n" +
			"history are deleted. This is one-way. The command follows the removal until\n" +
			"the environment is gone; --detach returns right away, and running it again\n" +
			"while the removal is in progress follows that removal instead of restarting\n" +
			"it. Environment admin and a recent login are required.",
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			out := command.OutOrStdout()
			in := bufio.NewReader(command.InOrStdin())
			style := clirender.StyleFor(out)
			scope, err := resolveAccessScope(ctx, project, args[0], remote)
			if err != nil {
				return err
			}
			environment := scope.environment
			if !yes {
				if !cliprompt.Interactive() {
					return errors.New("non-interactive use requires --yes")
				}
				confirmed, err := promptSession(out, in).ConfirmTyped(ctx,
					fmt.Sprintf("Remove environment %s of project %s on %s?",
						environment.Name, scope.project.Name, scope.remoteName),
					"Deletes the namespace with its volumes, the databases and buckets with "+
						"their data, and the environment with all values, revisions, and "+
						"history. This is one-way.",
					environment.Name)
				if err != nil {
					return err
				}
				if !confirmed {
					return errors.New("aborted")
				}
			}
			var runID string
			var existing bool
			err = withReauth(ctx, out, in, scope.api, func() (err error) {
				runID, existing, err = scope.api.TeardownEnvironment(ctx, environment.ID, true)
				return err
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%s %s  remove %s\n", style.Dim("run"), style.Bold(runID), environment.Name)
			if existing {
				fmt.Fprintln(out, style.Dim("the removal was already running; this follows it instead of starting another"))
			}
			if detach {
				fmt.Fprintln(out, style.Dim("follow it with "+runAttachHint(remote, runID)))
				return nil
			}
			finished, err := followTeardown(ctx, out, scope.api, runID, remote, true)
			if err != nil || !finished {
				return err
			}
			if err := waitEnvironmentGone(ctx, scope.api, environment.ID,
				"the removal is still finishing on the server; check skali env list"); err != nil {
				return err
			}
			fmt.Fprintf(out, "\n%s%s is removed; nothing of it remains\n", style.Check(), environment.Name)
			return nil
		},
	}
	addAccessScopeFlags(command, &project, &remote)
	command.Flags().BoolVar(&yes, "yes", false, "skip the typed confirmation")
	command.Flags().BoolVar(&detach, "detach", false, "start the removal and return without following it")
	return command
}

// followTeardown attaches to a stop or removal run until it settles and
// reports whether it finished (false after a detach or an interrupt). A
// removal's epilogue deletes the environment row and its runs with it, so
// losing the run there means the removal finished.
func followTeardown(ctx context.Context, out io.Writer, api *client.Client, runID, remote string, purge bool) (bool, error) {
	outcome, err := attachRun(ctx, out, api, runID, remote)
	if err != nil {
		if !purge || !isNotFound(err) {
			return false, err
		}
		outcome = attachOutcome{Status: "succeeded"}
	}
	switch outcome.Status {
	case "succeeded":
		return true, nil
	case "detached", "interrupted":
		return false, nil
	case "failed":
		return false, failedRunError(runID, outcome.Failure)
	default:
		return false, fmt.Errorf("run %s %s", runID, outcome.Status)
	}
}
