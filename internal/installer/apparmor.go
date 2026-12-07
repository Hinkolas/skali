package installer

import (
	"context"
	"errors"
	"strings"

	"github.com/Hinkolas/skali/internal/installer/host"
)

// k3sSignalsStackedAppArmor says whether K3sVersion's embedded containerd
// lets a container's processes signal each other when the host's AppArmor
// stacks the container's profile. Ubuntu's
// kernel.apparmor_restrict_unprivileged_unconfined turns runc's profile
// change into the stacked label <profile>//&unconfined, and containerd's
// default profile allowed signals only to the bare name until
// containerd#14487 (containerd 2.3.8 and 2.4.3). Without it PostgreSQL
// cannot signal its own backends and never starts.
//
// Set it to true with the first pin whose k3s bundles such a containerd:
// the preflight then stops refusing those hosts.
const k3sSignalsStackedAppArmor = false

// containerdProfile is the AppArmor profile containerd loads for
// containers that ask for the runtime default.
const containerdProfile = "cri-containerd.apparmor.d"

// signalProbeProfile stands in for containerd's default profile before k3s
// is installed: everything allowed, signals only to its own bare name, as
// containerd's template grants them before containerd#14487.
const signalProbeProfile = "skali-signal-probe"

const signalProbeProfileText = `profile ` + signalProbeProfile + ` flags=(attach_disconnected,mediate_deleted) {
  file,
  network,
  capability,
  umount,
  ptrace (trace,tracedby,read,readby) peer=` + signalProbeProfile + `,
  signal (send,receive) peer=` + signalProbeProfile + `,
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
var errContainerSignalsDenied = errors.New("this host's AppArmor stops processes inside a container from signalling each other " +
	"under the k3s this Skali release installs (its containerd predates the fix for stacked AppArmor labels, containerd#14487), " +
	"so PostgreSQL and other workloads cannot start. Skali does not support Ubuntu 26.04 or newer yet. " +
	"Install on Ubuntu 24.04 LTS or Debian, or wait for a Skali release whose k3s includes containerd 2.3.8 or newer")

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
	if k3sSignalsStackedAppArmor {
		return nil
	}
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
		suggest("upgrade to a Skali release whose k3s bundles containerd 2.3.8 or newer, or move the node to Ubuntu 24.04 LTS or Debian")
	}
}
