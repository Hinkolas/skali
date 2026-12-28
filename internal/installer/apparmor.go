package installer

import (
	"context"
	"errors"
	"strings"

	"github.com/Hinkolas/skali/internal/installer/host"
)

// containerdProfile is the AppArmor profile containerd loads for
// containers that ask for the runtime default.
const containerdProfile = "cri-containerd.apparmor.d"

// Match the bare and stacked peers in the pinned containerd 2.3.8
// profile (containerd#14487). AppArmor can stack the profile when
// unprivileged unconfined transitions are restricted.
const signalProbeProfile = "skali-signal-probe"

const signalProbeProfileText = `profile ` + signalProbeProfile + ` flags=(attach_disconnected,mediate_deleted) {
  file,
  network,
  capability,
  umount,
  ptrace (trace,tracedby,read,readby) peer=` + signalProbeProfile + `,
  ptrace (trace,tracedby,read,readby) peer=` + signalProbeProfile + `//&unconfined,
  signal (send,receive) peer=` + signalProbeProfile + `,
  signal (send,receive) peer=` + signalProbeProfile + `//&unconfined,
}
`

// signalVerdict is what a container signal probe found.
type signalVerdict int

const (
	// signalsUnknown: the probe could not run (no AppArmor tooling, or an
	// unexpected failure); nothing is concluded.
	signalsUnknown signalVerdict = iota
	// signalsAllowed: a process confined like a container can signal its
	// own child.
	signalsAllowed
	// signalsDenied: AppArmor refuses that signal.
	signalsDenied
)

// errContainerSignalsDenied refuses a host whose AppArmor would stop
// every container from signalling its own processes under the k3s this
// release installs.
var errContainerSignalsDenied = errors.New("AppArmor denied signals between processes in the container profile probe. " +
	"PostgreSQL requires these signals to start. Check the host's AppArmor policy and kernel audit log before retrying")

// stackingRestricted reports whether AppArmor is enabled and restricts
// unprivileged unconfined profile changes, the setting under which runc's
// change to a container's profile becomes a stack. Only then can the
// signal probe find anything.
func stackingRestricted(ctx context.Context, runner host.Runner) bool {
	enabled, err := runner.ReadFile(ctx, "/sys/module/apparmor/parameters/enabled")
	if err != nil || strings.TrimSpace(string(enabled)) != "Y" {
		return false
	}
	restricted, err := runner.ReadFile(ctx, "/proc/sys/kernel/apparmor_restrict_unprivileged_unconfined")
	return err == nil && strings.TrimSpace(string(restricted)) == "1"
}

// probeContainerSignals runs what runc does to a container process under
// profile, as an unprivileged user without CAP_MAC_OVERRIDE, and has the
// confined shell signal its own child. Whether the kernel stacks the label
// and denies the signal depends on the kernel build as much as on the
// setting, so the probe asks the kernel instead of guessing from versions.
func probeContainerSignals(ctx context.Context, runner host.Runner, profile string) signalVerdict {
	// The shell reports the kill's outcome itself, so a refusal of the
	// profile change (aa-exec's own error) never reads as a denied signal.
	result, err := runner.Run(ctx, host.Command{Name: "setpriv", Args: []string{
		"--reuid", "65534", "--regid", "65534", "--clear-groups", "--",
		"aa-exec", "-p", profile, "--",
		"sh", "-c", "sleep 1 & if kill -URG $! 2>/dev/null; then echo " + signalAllowedMarker + "; else echo " + signalDeniedMarker + "; fi",
	}})
	switch {
	case err != nil:
		return signalsUnknown
	case strings.Contains(result.Stdout, signalAllowedMarker):
		return signalsAllowed
	case strings.Contains(result.Stdout, signalDeniedMarker):
		return signalsDenied
	default:
		return signalsUnknown
	}
}

const (
	signalAllowedMarker = "skali-signal-allowed"
	signalDeniedMarker  = "skali-signal-denied"
)

// probeFreshHostSignals probes a host before k3s is installed, with a
// stand-in for containerd's default profile loaded for the duration of the
// probe.
func probeFreshHostSignals(ctx context.Context, runner host.Runner) signalVerdict {
	if !stackingRestricted(ctx, runner) {
		return signalsAllowed
	}
	load, err := runner.Run(ctx, host.Command{Name: "apparmor_parser", Args: []string{"--replace"},
		Stdin: strings.NewReader(signalProbeProfileText)})
	if err != nil || load.ExitCode != 0 {
		return signalsUnknown
	}
	defer runner.Run(context.WithoutCancel(ctx), host.Command{Name: "apparmor_parser", Args: []string{"--remove"},
		Stdin: strings.NewReader(signalProbeProfileText)})
	return probeContainerSignals(ctx, runner, signalProbeProfile)
}

// preflightContainerSignals refuses a fresh host on which the pinned k3s
// could not run PostgreSQL. A probe that cannot run refuses nothing: the
// hosts it protects all carry AppArmor's tooling.
func preflightContainerSignals(ctx context.Context, runner host.Runner) error {
	if probeFreshHostSignals(ctx, runner) == signalsDenied {
		return errContainerSignalsDenied
	}
	return nil
}

// diagnoseContainerSignals checks an installed host with containerd's own
// loaded profile: a host moved to a release that stacks container labels
// (an Ubuntu upgrade, a new kernel) breaks every PostgreSQL on it.
func diagnoseContainerSignals(ctx context.Context, runner host.Runner, diagnosis *Diagnosis, suggest func(string)) {
	if !stackingRestricted(ctx, runner) {
		return
	}
	loaded, err := runner.ReadFile(ctx, "/sys/kernel/security/apparmor/profiles")
	if err != nil || !strings.Contains(string(loaded), containerdProfile+" ") {
		return
	}
	switch probeContainerSignals(ctx, runner, containerdProfile) {
	case signalsAllowed:
		diagnosis.Checks = append(diagnosis.Checks, Check{Name: "container signals", Detail: "allowed"})
	case signalsDenied:
		diagnosis.Checks = append(diagnosis.Checks, Check{
			Name: "container signals", Severity: SeverityFail,
			Detail: "AppArmor denies signals between a container's own processes (stacked " + containerdProfile +
				" label); PostgreSQL cannot start or checkpoint",
		})
		suggest("check the loaded containerd AppArmor profile and kernel audit log. Upgrade older nodes to a k3s release with containerd 2.3.8 or 2.4.3 or newer")
	}
}
