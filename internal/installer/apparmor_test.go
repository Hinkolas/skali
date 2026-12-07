package installer

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/installer/host"
)

// stackingHost is a host whose AppArmor stacks unprivileged profile
// changes; signal answers the confined shell's kill.
func stackingHost(signal string) *host.Fake {
	fake := &host.Fake{FS: map[string][]byte{
		"/sys/module/apparmor/parameters/enabled":                    []byte("Y\n"),
		"/proc/sys/kernel/apparmor_restrict_unprivileged_unconfined": []byte("1\n"),
	}}
	fake.Handlers = map[string]func(host.Command) (host.Result, error){
		"apparmor_parser": func(host.Command) (host.Result, error) { return host.Result{}, nil },
		"setpriv": func(host.Command) (host.Result, error) {
			switch signal {
			case "allowed":
				return host.Result{Stdout: signalAllowedMarker + "\n"}, nil
			case "denied":
				return host.Result{Stdout: signalDeniedMarker + "\n"}, nil
			default:
				return host.Result{ExitCode: 127, Stderr: "setpriv: failed to execute aa-exec: No such file or directory"}, nil
			}
		},
	}
	return fake
}

// A fresh host on which a container could not signal its own processes is
// refused before anything is installed; the stand-in profile is loaded for
// the probe and removed after it.
func TestPreflightContainerSignalsDenied(t *testing.T) {
	t.Parallel()
	fake := stackingHost("denied")
	err := preflightContainerSignals(context.Background(), fake)
	require.ErrorIs(t, err, errContainerSignalsDenied)
	require.Len(t, fake.Commands, 3)
	require.Equal(t, []string{"--replace"}, fake.Commands[0].Args)
	profile, err := io.ReadAll(fake.Commands[0].Stdin)
	require.NoError(t, err)
	require.Contains(t, string(profile), "signal (send,receive) peer="+signalProbeProfile+",")
	require.Equal(t, "setpriv", fake.Commands[1].Name)
	require.Contains(t, fake.Commands[1].Args, "aa-exec")
	require.Contains(t, fake.Commands[1].Args, signalProbeProfile)
	require.Equal(t, []string{"--remove"}, fake.Commands[2].Args)
	require.Empty(t, fake.Writes, "the probe leaves nothing on the host")
}

func TestPreflightContainerSignalsPasses(t *testing.T) {
	t.Parallel()
	// The kernel does not stack, or stacks without denying.
	require.NoError(t, preflightContainerSignals(context.Background(), stackingHost("allowed")))

	// A probe that cannot run refuses nothing.
	require.NoError(t, preflightContainerSignals(context.Background(), stackingHost("missing")))

	// Without the restriction (or without AppArmor) nothing is probed.
	for _, fs := range []map[string][]byte{
		{},
		{"/sys/module/apparmor/parameters/enabled": []byte("Y\n"),
			"/proc/sys/kernel/apparmor_restrict_unprivileged_unconfined": []byte("0\n")},
		{"/sys/module/apparmor/parameters/enabled": []byte("N\n"),
			"/proc/sys/kernel/apparmor_restrict_unprivileged_unconfined": []byte("1\n")},
	} {
		fake := &host.Fake{FS: fs}
		require.NoError(t, preflightContainerSignals(context.Background(), fake))
		require.Empty(t, fake.Commands)
	}

	// A host that cannot load the stand-in profile is not refused.
	fake := stackingHost("denied")
	fake.Handlers["apparmor_parser"] = func(host.Command) (host.Result, error) {
		return host.Result{ExitCode: 1, Stderr: "apparmor_parser: Access denied"}, nil
	}
	require.NoError(t, preflightContainerSignals(context.Background(), fake))
}

// An installed host is checked with containerd's own loaded profile, so a
// node moved to a kernel that stacks container labels fails its diagnosis
// with the cause.
func TestDiagnoseContainerSignals(t *testing.T) {
	t.Parallel()
	loaded := []byte("snap.lxd (enforce)\n" + containerdProfile + " (enforce)\n")

	fake := stackingHost("denied")
	fake.FS["/sys/kernel/security/apparmor/profiles"] = loaded
	diagnosis := &Diagnosis{}
	var suggestions []string
	diagnoseContainerSignals(context.Background(), fake, diagnosis, func(s string) { suggestions = append(suggestions, s) })
	require.Len(t, diagnosis.Checks, 1)
	require.Equal(t, SeverityFail, diagnosis.Checks[0].Severity)
	require.Contains(t, diagnosis.Checks[0].Detail, "PostgreSQL cannot start")
	require.Len(t, suggestions, 1)
	require.Len(t, fake.Commands, 1, "the loaded profile is probed as it is")
	require.Contains(t, fake.Commands[0].Args, containerdProfile)

	fake = stackingHost("allowed")
	fake.FS["/sys/kernel/security/apparmor/profiles"] = loaded
	diagnosis = &Diagnosis{}
	diagnoseContainerSignals(context.Background(), fake, diagnosis, func(string) {})
	require.Equal(t, []Check{{Name: "container signals", Detail: "allowed"}}, diagnosis.Checks)

	// Before containerd loaded its profile there is nothing to probe.
	fake = stackingHost("denied")
	diagnosis = &Diagnosis{}
	diagnoseContainerSignals(context.Background(), fake, diagnosis, func(string) {})
	require.Empty(t, diagnosis.Checks)
	require.Empty(t, fake.Commands)
}

// The refusal is tied to the k3s pin: a new pin must say whether its
// containerd signals stacked peers.
func TestK3sPinStackedAppArmorReviewed(t *testing.T) {
	t.Parallel()
	require.Equal(t, "v1.36.5+k3s1", K3sVersion,
		"a new k3s pin: set k3sSignalsStackedAppArmor to whether its containerd is 2.3.8, 2.4.3 or newer "+
			"(containerd#14487), then update this pin")
	require.False(t, k3sSignalsStackedAppArmor)
}
