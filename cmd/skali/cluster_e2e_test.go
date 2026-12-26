package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
)

// The end-to-end suite drives the built skali binary's cluster group inside
// the skali-e2e Lima VMs (faithful fresh Ubuntu hosts with real systemd)
// through the full cycle: install, init, status, version upgrade, agent
// token/join, repeat-run no-op, scoped uninstall. Gated: it installs k3s
// (twice: an older pin, then the upgrade to the current one) and pulls
// operator images inside the VMs and takes many minutes on the first run.
//
//	task lima:up
//	task test:cluster
//
// The VM lifecycle belongs to the lima:up/lima:down tasks; the suite
// leaves both hosts fresh again through the node uninstalls it exercises.
const (
	e2eVM      = "skali-e2e"
	e2eAgentVM = "skali-e2e-agent"

	// e2eOlderK3s is the pin of the simulated older installer build the
	// upgrade phase moves away from; it must be a real k3s release older
	// than the current installer.K3sVersion pin.
	e2eOlderK3s = "v1.36.2+k3s1"
)

type installerHarness struct {
	t        *testing.T
	repoRoot string
	// binary and fixtures live under /tmp inside the VMs.
}

// newBareHarness carries only the helper core; each suite adds its own
// gate and VM expectations on top.
func newBareHarness(t *testing.T) *installerHarness {
	t.Helper()
	repoRoot, err := filepath.Abs("../..")
	require.NoError(t, err)
	return &installerHarness{t: t, repoRoot: repoRoot}
}

func newInstallerHarness(t *testing.T) *installerHarness {
	t.Helper()
	if os.Getenv("TEST_SKALI_CLUSTER") == "" {
		t.Skip("set TEST_SKALI_CLUSTER=1 to run the cluster end-to-end suite")
	}
	harness := newBareHarness(t)
	harness.ensureVM(e2eVM)
	harness.ensureVM(e2eAgentVM)
	return harness
}

// ensureVM requires the named VM to exist (task lima:up) and starts it if
// it is only stopped.
func (h *installerHarness) ensureVM(name string) {
	h.t.Helper()
	out, code := h.hostCommand("limactl", "list", "--format", "{{.Name}} {{.Status}}")
	require.Equal(h.t, 0, code, "limactl list: %s", out)
	switch {
	case strings.Contains(out, name+" Running"):
	case strings.Contains(out, name+" Stopped"):
		out, code = h.hostCommand("limactl", "start", name)
		require.Equal(h.t, 0, code, "limactl start: %s", out)
	default:
		h.t.Fatalf("the %s VM does not exist; create it with `task lima:up` first", name)
	}
}

// hostCommand runs a command on the developer machine.
func (h *installerHarness) hostCommand(name string, args ...string) (string, int) {
	h.t.Helper()
	return h.hostCommandEnv(nil, name, args...)
}

// hostCommandEnv runs a command on the developer machine with env as its
// whole environment; nil inherits this process's.
func (h *installerHarness) hostCommandEnv(env []string, name string, args ...string) (string, int) {
	h.t.Helper()
	command := exec.Command(name, args...)
	command.Dir = h.repoRoot
	command.Env = env
	out, err := command.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		return string(out), exit.ExitCode()
	}
	require.NoError(h.t, err, "%s %s: %s", name, strings.Join(args, " "), out)
	return string(out), 0
}

// invitationPattern finds the credential in the join command an
// invitation prints.
var invitationPattern = regexp.MustCompile(`sudo skali cluster join --token '(skali\.[^'\s]+)'`)

// invitationToken extracts the join token from cluster token output.
func invitationToken(t *testing.T, out string) string {
	t.Helper()
	match := invitationPattern.FindStringSubmatch(out)
	require.NotNil(t, match, "no join command in:\n%s", out)
	return match[1]
}

// vmOn runs a command inside the named VM.
func (h *installerHarness) vmOn(name string, args ...string) (string, int) {
	h.t.Helper()
	return h.hostCommand("limactl", append([]string{"shell", name, "--"}, args...)...)
}

// vmOKOn runs a command inside the named VM and requires success.
func (h *installerHarness) vmOKOn(name string, args ...string) string {
	h.t.Helper()
	out, code := h.vmOn(name, args...)
	require.Equal(h.t, 0, code, "%s: %s", strings.Join(args, " "), out)
	return out
}

func (h *installerHarness) copyInTo(name, local, remote string) {
	h.t.Helper()
	out, code := h.hostCommand("limactl", "cp", local, name+":"+remote)
	require.Equal(h.t, 0, code, "limactl cp %s: %s", local, out)
}

func (h *installerHarness) writeFixtureOn(name, fname, content string) string {
	h.t.Helper()
	local := filepath.Join(h.t.TempDir(), fname)
	require.NoError(h.t, os.WriteFile(local, []byte(content), 0o644))
	remote := "/tmp/" + fname
	h.copyInTo(name, local, remote)
	return remote
}

// vmIP reads the address of the shared network. The user-v2 network
// replaces the default NIC, so eth0 carries the address the VMs can reach
// each other on.
func (h *installerHarness) vmIP(name string) string {
	h.t.Helper()
	out := h.vmOKOn(name, "sh", "-c",
		"ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1")
	ip := strings.TrimSpace(out)
	require.Regexp(h.t, `^\d+\.\d+\.\d+\.\d+$`, ip,
		"no IPv4 address on eth0 in %s; the VM predates the shared-network "+
			"template and must be recreated (task lima:down && task lima:up)", name)
	return ip
}

// Server-VM shorthands keep the single-node phases readable.
func (h *installerHarness) vm(args ...string) (string, int) {
	h.t.Helper()
	return h.vmOn(e2eVM, args...)
}

func (h *installerHarness) vmOK(args ...string) string {
	h.t.Helper()
	return h.vmOKOn(e2eVM, args...)
}

func (h *installerHarness) copyIn(local, remote string) {
	h.t.Helper()
	h.copyInTo(e2eVM, local, remote)
}

func (h *installerHarness) writeFixture(name, content string) string {
	h.t.Helper()
	return h.writeFixtureOn(e2eVM, name, content)
}

func TestClusterEndToEnd(t *testing.T) {
	mode := os.Getenv("SKALI_TEST_REGISTRY_STORAGE")
	require.Contains(t, []string{"", "s3", "migrate"}, mode)
	migrate := mode == "migrate"
	h := newInstallerHarness(t)

	// Cross-compile two builds for the VM's architecture: build A
	// simulates the older release the host was first installed with (its
	// own version stamp and an older k3s pin), and the plain build is the
	// current installer under test, which later upgrades A's work.
	arch := strings.TrimSpace(h.vmOK("uname", "-m"))
	vmGoArch := map[string]string{"aarch64": "arm64", "x86_64": "amd64"}[arch]
	require.NotEmpty(t, vmGoArch, "unexpected VM architecture %q", arch)
	binary := filepath.Join(t.TempDir(), "skali")
	build := exec.Command("go", "build", "-o", binary, "./cmd/skali")
	build.Dir = h.repoRoot
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+vmGoArch, "CGO_ENABLED=0")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "cross-compile: %s", out)
	h.copyIn(binary, "/tmp/skali")
	hostdBinary := filepath.Join(t.TempDir(), "skali-hostd")
	buildHostd := exec.Command("go", "build", "-o", hostdBinary, "./cmd/skali-hostd")
	buildHostd.Dir = h.repoRoot
	buildHostd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+vmGoArch, "CGO_ENABLED=0")
	hostdOut, hostdErr := buildHostd.CombinedOutput()
	require.NoError(t, hostdErr, "cross-compile hostd: %s", hostdOut)
	h.copyInTo(e2eAgentVM, hostdBinary, "/tmp/skali-hostd")
	h.vmOKOn(e2eAgentVM, "sudo", "install", "-D", "-m", "0755", "/tmp/skali-hostd",
		installer.HostdBinaryPath)
	installHostd := func(binary string) {
		t.Helper()
		h.copyIn(binary, "/tmp/skali-hostd")
		h.vmOK("sudo", "install", "-D", "-m", "0755", "/tmp/skali-hostd", installer.HostdBinaryPath)
	}

	buildDir := t.TempDir()
	buildA := exec.Command("go", "build", "-ldflags",
		"-X github.com/Hinkolas/skali/internal/version.Version=v0.0.0-e2e-a"+
			" -X github.com/Hinkolas/skali/internal/installer.K3sVersion="+e2eOlderK3s,
		"-o", buildDir, "./cmd/skali")
	buildA.Dir = h.repoRoot
	if migrate {
		// Only the old installer can create a managed filesystem registry.
		archive := filepath.Join(t.TempDir(), "legacy.tar")
		// Its coordinator must also render that release's bundle during init.
		buildA.Args = append(buildA.Args, "./cmd/skali-hostd")
		buildA.Dir = t.TempDir()
		log, code := h.hostCommand("git", "archive", "--format=tar", "-o", archive, "v0.1.4")
		require.Equal(t, 0, code, log)
		log, code = h.hostCommand("tar", "-xf", archive, "-C", buildA.Dir)
		require.Equal(t, 0, code, log)
	}
	buildA.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+vmGoArch, "CGO_ENABLED=0")
	outA, errA := buildA.CombinedOutput()
	require.NoError(t, errA, "cross-compile older build: %s", outA)
	h.copyIn(filepath.Join(buildDir, "skali"), "/tmp/skali-a")
	if migrate {
		installHostd(filepath.Join(buildDir, "skali-hostd"))
	} else {
		installHostd(hostdBinary)
	}

	// Fresh detection before anything is installed.
	statusOut, code := h.vm("sudo", "/tmp/skali-a", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "fresh")

	// Install: pinned k3s server with every capability. The advertised
	// address is pinned to the shared vmnet interface so the agent VM can
	// reach the server (and so its address lands in the serving cert).
	serverIP := h.vmIP(e2eVM)
	nodeConfig := h.writeFixture("node.yaml", fmt.Sprintf(
		"cluster: e2e\nrole: server\ncapabilities: [application, database, object-storage, registry, edge]\nnodeIP: %s\n", serverIP))
	installOut, code := h.vm("sudo", "/tmp/skali-a", "cluster", "install", "--config", nodeConfig)
	require.Equal(t, 0, code, installOut)

	record := h.vmOK("sudo", "cat", "/var/lib/skali/installation.yaml")
	require.Contains(t, record, "cluster: e2e")
	require.Contains(t, record, "role: server")
	require.Contains(t, record, "k3s: "+e2eOlderK3s)

	// The first server initializes the embedded etcd cluster; every later
	// phase (upgrade, server join) runs on etcd from day one.
	serverConfig := h.vmOK("sudo", "cat", "/etc/rancher/k3s/config.yaml")
	require.Contains(t, serverConfig, "cluster-init: true")
	h.vmOK("sudo", "test", "-d", "/var/lib/rancher/k3s/server/db/etcd")

	labels := h.vmOK("sudo", "k3s", "kubectl", "get", "nodes", "-o", "jsonpath={.items[0].metadata.labels}")
	for _, capability := range []string{"application", "database", "object-storage", "registry", "edge"} {
		require.Contains(t, labels, "skali.dev/capability-"+capability)
	}

	// A repeated matching install is an idempotent successful no-op.
	repeatOut, code := h.vm("sudo", "/tmp/skali-a", "cluster", "install", "--config", nodeConfig)
	require.Equal(t, 0, code, repeatOut)

	// Stage the control-plane image: built on the host and handed to init
	// as a tar (bootstrap images never come from the managed registry).
	imageTar := filepath.Join(t.TempDir(), "skalid-dev.tar")
	buildOut, code := h.hostCommand("docker", "build", "-t", "skalid:dev",
		"-f", filepath.Join(h.repoRoot, "build", "skalid.Dockerfile"), h.repoRoot)
	require.Equal(t, 0, code, buildOut)
	saveOut, code := h.hostCommand("docker", "save", "skalid:dev", "-o", imageTar)
	require.Equal(t, 0, code, saveOut)
	h.copyIn(imageTar, "/tmp/skalid-dev.tar")

	// Init: the ACME staging directory keeps pending issuance away from
	// production rate limits; skali.e2e.test never resolves, so
	// certificates stay pending by design and nothing asserts TLS.
	passwordFile := h.writeFixture("admin-password", "e2e-admin-password\n")
	initConfig := h.writeFixture("init.yaml", fmt.Sprintf(`endpoints:
  api: skali.e2e.test
  registry: registry.skali.e2e.test
tls:
  issuerEmail: e2e@skali.e2e.test
  acmeServer: https://acme-staging-v02.api.letsencrypt.org/directory
admin:
  email: admin@skali.e2e.test
  passwordFile: %s
skalid:
  image: skalid:dev
`, passwordFile))
	// The tar imports the daemon, including its Studio, into containerd.
	initOut, code := h.vm("sudo", "/tmp/skali-a", "cluster", "init", "--config", initConfig,
		"--image-tar", "/tmp/skalid-dev.tar")
	require.Equal(t, 0, code, initOut)
	require.Contains(t, initOut, "Import image skalid:dev")
	require.Contains(t, initOut, "https://skali.e2e.test/api")
	require.Contains(t, initOut, "https://registry.skali.e2e.test")
	checkStorage := func() {
		t.Helper()
		pvc := h.vmOK("sudo", "k3s", "kubectl", "get", "pvc", "skali-registry-data", "-n", "skali-system", "--ignore-not-found", "-o", "name")
		require.Empty(t, strings.TrimSpace(pvc))
		h.vmOK("sudo", "grep", "-q", "^registryBackend: s3", "/var/lib/skali/installation.yaml")
		h.vmOK("sudo", "k3s", "kubectl", "get", "secret", "skali-registry-s3", "-n", "skali-system", "-o", "name")
	}

	// The control plane answers through the service proxy and the
	// in-cluster record exists.
	health := h.vmOK("sudo", "k3s", "kubectl", "get", "--raw",
		"/api/v1/namespaces/skali-system/services/skalid:80/proxy/healthz")
	require.NotEmpty(t, health)
	h.vmOK("sudo", "k3s", "kubectl", "get", "configmap", "-n", "skali-system", "skali-installation")

	// The single public surface through the Traefik edge: the web
	// entrypoint answers a permanent redirect to HTTPS preserving host and
	// path. Certificates stay pending by design (strict SNI refuses the
	// TLS side), so content proofs go through the service proxy instead:
	// the Studio owns the domain root and the daemon answers behind /api.
	edgeRedirect := h.vmOK("curl", "-s", "-o", "/dev/null", "-w", "%{http_code} %{redirect_url}",
		"--resolve", "skali.e2e.test:80:127.0.0.1", "http://skali.e2e.test/api/healthz")
	require.Regexp(t, `^30[18] https://skali\.e2e\.test/api/healthz`, edgeRedirect)
	// The edge identity route outranks every Host-scoped router on the
	// plain entrypoint: a tenant hostname the cluster has never heard of
	// still reaches the daemon there, which is how the kernel probes a
	// route domain for itself. Compare with the redirect above.
	edgeIdentity := h.vmOK("curl", "-s", "-D", "-", "--resolve", "tenant.e2e.test:80:127.0.0.1",
		"http://tenant.e2e.test/.well-known/skali-edge")
	require.Contains(t, edgeIdentity, " 200")
	require.Contains(t, edgeIdentity, "Skali-Instance: ")
	require.Contains(t, edgeIdentity, `"instance_id"`)
	consoleHTML := h.vmOK("sudo", "k3s", "kubectl", "get", "--raw",
		"/api/v1/namespaces/skali-system/services/skalid:80/proxy/200.html")
	require.Contains(t, strings.ToLower(consoleHTML), "<!doctype html")
	resources := h.vmOK("sudo", "k3s", "kubectl", "get", "deploy,svc,networkpolicy", "-n", "skali-system", "-o", "name")
	require.NotContains(t, resources, "skali-web")

	statusOut, code = h.vm("sudo", "/tmp/skali-a", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "Skali server")
	require.Contains(t, statusOut, "database healthy")
	require.Contains(t, statusOut, "skalid healthy")

	skalidIP := strings.TrimSpace(h.vmOK("sudo", "k3s", "kubectl", "get", "svc",
		"-n", "skali-system", "skalid", "-o", "jsonpath={.spec.clusterIP}"))
	mintUserToken := func(scope string) string {
		t.Helper()
		// Login exercises skalid's /api-prefixed surface exactly as the edge
		// forwards it (the websecure router keeps the path; plain HTTP only
		// redirects now); the token mint below stays on the ClusterIP root,
		// proving root paths still work exactly as the registry-domain route
		// delivers them to the realm.
		loginJSON := h.vmOK("curl", "-s", "-X", "POST",
			"-H", "Content-Type: application/json",
			"-d", `{"email":"admin@skali.e2e.test","password":"e2e-admin-password"}`,
			"http://"+skalidIP+"/api/v1/auth/login")
		var login struct {
			Session struct {
				Token string `json:"token"`
			} `json:"session"`
		}
		require.NoError(t, json.Unmarshal([]byte(loginJSON), &login), loginJSON)
		require.NotEmpty(t, login.Session.Token, loginJSON)

		mintJSON := h.vmOK("curl", "-s", "-u", "admin@skali.e2e.test:"+login.Session.Token,
			"http://"+skalidIP+"/token?service=skali-registry&scope="+scope)
		var minted struct {
			Token string `json:"token"`
		}
		require.NoError(t, json.Unmarshal([]byte(mintJSON), &minted), mintJSON)
		require.NotEmpty(t, minted.Token, mintJSON)
		return minted.Token
	}
	if migrate {
		// The tar-based upgrade below cannot perform coordinated migrations.
		legacyOut, code := h.vm("sudo", "/tmp/skali", "cluster", "upgrade", "--yes",
			"--image-tar", "/tmp/skalid-dev.tar")
		require.NotEqual(t, 0, code, legacyOut)
		require.Contains(t, legacyOut, "requires migration to S3")
		installHostd(hostdBinary)
		h.vmOK("sudo", "systemctl", "restart", installer.HostdCoordinatorUnit, installer.HostdAgentUnit)
		require.Eventually(t, func() bool {
			raw, code := h.vm("sudo", "k3s", "kubectl", "get", "configmap", clusterstate.StateName,
				"-n", clusterstate.Namespace, "-o", `jsonpath={.data.updates\.json}`)
			var journal clusterstate.UpdateJournal
			if code != 0 || json.Unmarshal([]byte(raw), &journal) != nil {
				return false
			}
			for _, report := range journal.Coordinators {
				if report.RegistryMigration {
					return true
				}
			}
			return false
		}, time.Minute, 2*time.Second)
		h.migrateRegistry(mintUserToken("repository:cache/docker.io/library/alpine:push,pull"))
	} else {
		require.Contains(t, initOut, "internal S3")
		require.Contains(t, initOut, "one storage node")
	}
	checkStorage()

	// Upgrade phase: the current build takes over the installation build A
	// created, moving k3s to the current pin and re-converging the bundle
	// under the current version. It runs before the protocol and join
	// phases so those exercise the upgraded cluster and the agent joins a
	// server already on the current pin.
	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "(expected "+installer.K3sVersion+")")
	require.Contains(t, statusOut, "(skali is v0.0.0-dev)")

	// An older record missing a later-added field fails cleanly under
	// --yes, naming the field, and mutates nothing.
	h.vmOK("sudo", "cp", "/var/lib/skali/installation.yaml", "/tmp/installation-backup.yaml")
	h.vmOK("sudo", "sed", "-i", "/registry:/d", "/var/lib/skali/installation.yaml")
	missingOut, code := h.vm("sudo", "/tmp/skali", "cluster", "upgrade", "--yes",
		"--image-tar", "/tmp/skalid-dev.tar")
	require.NotEqual(t, 0, code, missingOut)
	require.Contains(t, missingOut, "registry domain")
	require.Contains(t, missingOut, "interactively")
	h.vmOK("sudo", "cp", "/tmp/installation-backup.yaml", "/var/lib/skali/installation.yaml")

	// Simulate a host installed before the registry required auth: drop
	// the configs section (the pull credential) from registries.yaml. The
	// upgrade must heal it, and every later phase (token minting, the
	// composite join token, the agent's containerd config) then exercises
	// the minted credential end to end.
	h.vmOK("sudo", "sed", "-i", "/^configs:/,$d", "/etc/rancher/k3s/registries.yaml")
	registriesStripped := h.vmOK("sudo", "cat", "/etc/rancher/k3s/registries.yaml")
	require.NotContains(t, registriesStripped, "password:")

	// The upgrade itself, reusing the already-staged image tars.
	upgradeOut, code := h.vm("sudo", "/tmp/skali", "cluster", "upgrade", "--yes",
		"--image-tar", "/tmp/skalid-dev.tar")
	require.Equal(t, 0, code, upgradeOut)
	require.Contains(t, upgradeOut, e2eOlderK3s+" -> "+installer.K3sVersion)
	require.Contains(t, upgradeOut, "v0.0.0-e2e-a -> v0.0.0-dev")
	require.Contains(t, upgradeOut, "node registry credential missing")
	require.Contains(t, upgradeOut, "Mint registry pull credential")
	checkStorage()
	require.Contains(t, upgradeOut, "Upgrade k3s to "+installer.K3sVersion)
	require.Contains(t, upgradeOut, "upgrade complete:")

	versionOut := h.vmOK("k3s", "--version")
	require.Contains(t, versionOut, installer.K3sVersion)
	record = h.vmOK("sudo", "cat", "/var/lib/skali/installation.yaml")
	require.Contains(t, record, "k3s: "+installer.K3sVersion)
	require.Contains(t, record, "bundle: v0.0.0-dev")

	// The converge restamped the bundle hash on the namespace.
	namespaceJSON := h.vmOK("sudo", "k3s", "kubectl", "get", "namespace", "skali-system", "-o", "json")
	require.Contains(t, namespaceJSON, `"skali.dev/bundle-hash"`)
	require.NotContains(t, namespaceJSON, `"skali.dev/bundle-hash": ""`)

	// The k3s script re-run must preserve the host-owned config files, and
	// the heal must have put the minted credential back.
	registriesAfter := h.vmOK("sudo", "cat", "/etc/rancher/k3s/registries.yaml")
	require.Contains(t, registriesAfter, "registry.skali.internal")
	require.Contains(t, registriesAfter, "password:")

	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, installer.K3sVersion+" (current)")
	require.Contains(t, statusOut, "v0.0.0-dev (current)")
	require.Contains(t, statusOut, "skalid healthy")

	// Without --image-tar, upgrading a reconciled cluster is a managed
	// update submitted through a Skali remote. Root has none in the VM, so
	// the bare upgrade refuses instead of acting locally.
	repeatUpgrade, code := h.vm("sudo", "/tmp/skali", "cluster", "upgrade", "--yes")
	require.NotEqual(t, 0, code, repeatUpgrade)
	require.Contains(t, repeatUpgrade, "select and authenticate a Skali remote first")

	// Registry token protocol phase, driven with curl against the NodePort
	// and skalid's ClusterIP (both reachable from the node without DNS or
	// TLS): anonymous requests are challenged, skalid-minted tokens are
	// verified offline by the registry, and a token cannot push outside
	// the repository it was granted.
	challenge := h.vmOK("curl", "-si", "http://127.0.0.1:30500/v2/")
	require.Contains(t, challenge, "401")
	require.Contains(t, challenge, `realm="https://registry.skali.e2e.test/token"`)
	require.Contains(t, challenge, `service="skali-registry"`)

	registryStatus := func(token, method, path string) string {
		args := []string{"curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-X", method}
		if token != "" {
			args = append(args, "-H", "Authorization: Bearer "+token)
		}
		return h.vmOK(append(args, "http://127.0.0.1:30500"+path)...)
	}

	// The init transcript created no projects yet, so the granted
	// repository rides the cache prefix; the admin is a deployer everywhere.
	pushToken := mintUserToken("repository:cache/docker.io/library/alpine:push,pull")
	require.Equal(t, "202", registryStatus(pushToken, "POST", "/v2/cache/docker.io/library/alpine/blobs/uploads/"),
		"a skalid-minted token must clear the registry's offline verification")
	require.Equal(t, "401", registryStatus(pushToken, "POST", "/v2/cache/docker.io/library/other/blobs/uploads/"),
		"a token must not push outside its granted repository")
	require.Equal(t, "401", registryStatus("", "POST", "/v2/cache/docker.io/library/alpine/blobs/uploads/"),
		"anonymous pushes must be refused")

	// The node credential from registries.yaml earns pull-only tokens.
	registriesFile := h.vmOK("sudo", "cat", "/etc/rancher/k3s/registries.yaml")
	nodeSecret := ""
	for line := range strings.SplitSeq(registriesFile, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "password:") {
			nodeSecret = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "password:")), `"`)
			break
		}
	}
	require.NotEmpty(t, nodeSecret, registriesFile)
	nodeMintJSON := h.vmOK("curl", "-s", "-u", "skali-node:"+nodeSecret,
		"http://"+skalidIP+"/token?service=skali-registry&scope=repository:cache/docker.io/library/alpine:push,pull")
	var nodeMinted struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(nodeMintJSON), &nodeMinted), nodeMintJSON)
	require.Equal(t, "401", registryStatus(nodeMinted.Token, "POST", "/v2/cache/docker.io/library/alpine/blobs/uploads/"),
		"the node credential must never earn push access")
	require.Equal(t, "404", registryStatus(nodeMinted.Token, "GET", "/v2/cache/docker.io/library/alpine/manifests/latest"),
		"a pull-scoped node token must pass authorization and hit the absent manifest")

	h.pushRegistryBlob(pushToken)

	// Join phases: the second VM first enrolls as an additional SERVER
	// (etcd pair), is asserted and removed again (exercising drain, the
	// self node delete, and etcd member removal 2 -> 1), then re-enrolls
	// as an agent so the remaining single-node phases run unchanged.
	agentArch := strings.TrimSpace(h.vmOKOn(e2eAgentVM, "uname", "-m"))
	require.Equal(t, arch, agentArch, "both VMs must share one architecture for one binary")
	h.copyInTo(e2eAgentVM, binary, "/tmp/skali")
	agentIP := h.vmIP(e2eAgentVM)

	// Reachability preflight: a failure here is vzNAT inter-VM traffic
	// being blocked (see build/lima/skali-e2e.yaml), not an installer bug.
	preflight, code := h.vmOn(e2eAgentVM, "curl", "-ksS", "-o", "/dev/null", "--max-time", "15",
		"https://"+serverIP+":6444/healthz")
	require.Equal(t, 0, code,
		"agent VM cannot reach the server on the shared vmnet (%s:6444): %s; "+
			"vzNAT inter-VM traffic may be blocked on this host", serverIP, preflight)

	agentStatus, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, agentStatus)
	require.Contains(t, agentStatus, "fresh")

	// Exercise a registry-only host first, then one sharing database duties.
	serverCapability, agentCapabilities := "registry", "database,registry"
	checkRegistryPods := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool {
			names, code := h.vm("sudo", "k3s", "kubectl", "get", "pods", "-n", "skali-system",
				"-l", "app.kubernetes.io/name=skali-registry", "-o", "jsonpath={.items[*].spec.nodeName}")
			hosts := strings.Fields(names)
			return code == 0 && len(hosts) == want && (want == 1 || hosts[0] != hosts[1])
		}, time.Minute, 2*time.Second)
		checkStorage()
	}

	// Server enrollment uses a one-time invitation. It carries coordinator
	// discovery hints but no k3s credential; the coordinator verifies the
	// role and capabilities.
	serverTokenOut, code := h.vm("sudo", "/tmp/skali", "cluster", "token", "--role", "server")
	require.Equal(t, 0, code, serverTokenOut)
	require.Contains(t, serverTokenOut, "one-time server invitation")
	require.Contains(t, serverTokenOut, "coordinator discovery hints")
	serverJoinToken := invitationToken(t, serverTokenOut)

	serverTokenFile := h.writeFixtureOn(e2eAgentVM, "server-join-token", serverJoinToken+"\n")
	h.vmOKOn(e2eAgentVM, "chmod", "600", serverTokenFile)

	// A mistyped/incorrect endpoint fails authenticated network preflight
	// (after retrying for the enrollment budget, about two minutes) before
	// the joining host receives a binary, config, or ownership record. The
	// same token can immediately be retried with the right endpoint.
	wrongJoinOut, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "join",
		"--server", "https://127.0.0.1:6444", "--token-file", serverTokenFile,
		"--role", "server", "--capabilities", serverCapability, "--cluster", "e2e",
		"--node-ip", agentIP)
	require.NotEqual(t, 0, code, wrongJoinOut)
	require.Contains(t, wrongJoinOut, "refused the connection")
	require.Contains(t, wrongJoinOut, "No changes were made.")
	_, code = h.vmOn(e2eAgentVM, "test", "-e", installer.K3sBinaryPath)
	require.NotEqual(t, 0, code, "failed preflight must not install k3s")
	_, code = h.vmOn(e2eAgentVM, "test", "-e", installer.RecordPath)
	require.NotEqual(t, 0, code, "failed preflight must not create a transaction record")

	serverJoinOut, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "join",
		"--server", serverIP, "--token-file", serverTokenFile,
		"--role", "server", "--capabilities", serverCapability, "--cluster", "e2e",
		"--node-ip", agentIP)
	require.Equal(t, 0, code, serverJoinOut)
	require.Contains(t, serverJoinOut, "pending cluster apply")
	require.Contains(t, serverJoinOut, "No k3s files or services were installed")
	_, code = h.vmOn(e2eAgentVM, "test", "-e", installer.K3sBinaryPath)
	require.NotEqual(t, 0, code, "enrollment must not install k3s")

	serverPlan, code := h.vm("sudo", "/tmp/skali", "cluster", "plan")
	require.Equal(t, 0, code, serverPlan)
	require.Contains(t, serverPlan, "add server")
	serverApply, code := h.vm("sudo", "/tmp/skali", "cluster", "apply",
		"--yes", "--wait")
	require.Equal(t, 0, code, serverApply)
	require.Contains(t, serverApply, "cluster converged")

	secondName := strings.TrimSpace(h.vmOKOn(e2eAgentVM, "hostname"))
	secondLabels := h.vmOK("sudo", "k3s", "kubectl", "get", "node", secondName,
		"-o", "jsonpath={.metadata.labels}")
	require.Contains(t, secondLabels, "node-role.kubernetes.io/control-plane")
	require.Contains(t, secondLabels, "node-role.kubernetes.io/etcd")
	require.Contains(t, secondLabels, "skali.dev/capability-"+serverCapability)
	checkRegistryPods(2)

	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "2 joined (2 servers)")
	require.Contains(t, statusOut, "even count")

	// Version-2 has no init owner: every active server can inspect the
	// shared coordinator, and a bare upgrade there takes the same managed
	// path as on the first server.
	secondStatus, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, secondStatus)
	require.Contains(t, secondStatus, "converged")
	secondUpgrade, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "upgrade", "--yes")
	require.NotEqual(t, 0, code, secondUpgrade)
	require.Contains(t, secondUpgrade, "select and authenticate a Skali remote first")

	// Removal is staged centrally. Apply drains and deletes membership,
	// then the remote agent acknowledges installer-owned local cleanup.
	removeOut, code := h.vm("sudo", "/tmp/skali", "cluster", "node", "remove",
		secondName)
	require.Equal(t, 0, code, removeOut)
	require.Contains(t, removeOut, "staged removal")
	serverLeave, code := h.vm("sudo", "/tmp/skali", "cluster", "apply",
		"--yes", "--wait")
	require.Equal(t, 0, code, serverLeave)
	require.Contains(t, serverLeave, "cluster converged")
	checkRegistryPods(1)
	_, code = h.vmOn(e2eAgentVM, "test", "-e", "/usr/local/bin/k3s")
	require.NotEqual(t, 0, code, "k3s must be gone from the leaving server VM")
	remainingNodes := strings.TrimSpace(h.vmOK("sh", "-c",
		"sudo k3s kubectl get nodes --no-headers | wc -l"))
	require.Equal(t, "1", remainingNodes, "the remaining server must answer with one node")
	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "skalid healthy")

	// The transient cleanup timer is due after two seconds, but systemd
	// can coalesce timers for up to another minute. Wait for host state and the
	// hostd binary to disappear before re-enrolling the same host.
	require.Eventually(t, func() bool {
		_, stateCode := h.vmOn(e2eAgentVM, "sudo", "test", "-e", installer.StateDir)
		_, binCode := h.vmOn(e2eAgentVM, "test", "-e", installer.HostdBinaryPath)
		return stateCode != 0 && binCode != 0
	}, 90*time.Second, 2*time.Second,
		"the removed node's self-cleanup must leave the host fresh")
	h.vmOKOn(e2eAgentVM, "sudo", "install", "-D", "-m", "0755", "/tmp/skali-hostd",
		installer.HostdBinaryPath)

	// Agent enrollment is another one-use invitation.
	tokenOut, code := h.vm("sudo", "/tmp/skali", "cluster", "token")
	require.Equal(t, 0, code, tokenOut)
	require.Contains(t, tokenOut, `one-time agent invitation for cluster "e2e"`)
	joinToken := invitationToken(t, tokenOut)

	tokenFile := h.writeFixtureOn(e2eAgentVM, "join-token", joinToken+"\n")
	h.vmOKOn(e2eAgentVM, "chmod", "600", tokenFile)

	joinOut, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "join",
		"--server", serverIP, "--token-file", tokenFile,
		"--role", "agent", "--capabilities", agentCapabilities, "--cluster", "e2e",
		"--node-ip", agentIP)
	require.Equal(t, 0, code, joinOut)
	require.Contains(t, joinOut, "pending cluster apply")
	agentPlan, code := h.vm("sudo", "/tmp/skali", "cluster", "plan")
	require.Equal(t, 0, code, agentPlan)
	require.Contains(t, agentPlan, "add agent")
	agentApply, code := h.vm("sudo", "/tmp/skali", "cluster", "apply",
		"--yes", "--wait")
	require.Equal(t, 0, code, agentApply)
	checkRegistryPods(2)

	agentRecord := h.vmOKOn(e2eAgentVM, "sudo", "cat", "/var/lib/skali/installation.yaml")
	require.Contains(t, agentRecord, "role: agent")
	require.Contains(t, agentRecord, "cluster: e2e")
	require.Contains(t, agentRecord, "server: https://"+serverIP+":6443")

	// The composite join token carried the cluster's registry pull
	// credential into the agent's containerd config.
	agentRegistries := h.vmOKOn(e2eAgentVM, "sudo", "cat", "/etc/rancher/k3s/registries.yaml")
	require.Contains(t, agentRegistries, nodeSecret,
		"the agent must receive the same pull credential the server minted")

	// Cluster-side truth from the server: the node is Ready and carries
	// exactly the labels the join stamped.
	agentName := strings.TrimSpace(h.vmOKOn(e2eAgentVM, "hostname"))
	h.vmOK("sudo", "k3s", "kubectl", "wait", "--for=condition=Ready",
		"node/"+agentName, "--timeout=180s")
	agentLabels := h.vmOK("sudo", "k3s", "kubectl", "get", "node", agentName,
		"-o", "jsonpath={.metadata.labels}")
	require.Contains(t, agentLabels, "skali.dev/capability-database")
	require.Contains(t, agentLabels, `"skali.dev/cluster":"e2e"`)
	require.NotContains(t, agentLabels, "node-role.kubernetes.io/control-plane")

	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "2 joined")

	// The target revision reconciles the database once after membership,
	// so there is no separate tier command or intermediate drift.
	require.Contains(t, statusOut, "database healthy (asynchronous)")
	diagnoseOut, code := h.vm("sudo", "/tmp/skali", "cluster", "diagnose")
	require.Equal(t, 0, code, diagnoseOut)
	require.Contains(t, diagnoseOut, "k3s service: active")
	require.Contains(t, diagnoseOut, "kubernetes api: reachable")
	require.Contains(t, diagnoseOut, "nodes: 2/2 ready")
	require.Contains(t, diagnoseOut, "registry storage: internal S3, authenticated listing succeeded")
	require.Contains(t, diagnoseOut, "2/2 replicas ready on ")
	require.Contains(t, diagnoseOut, agentName)
	require.Contains(t, diagnoseOut, "skali-registry bucket, ")
	require.Contains(t, diagnoseOut, " live, ")
	require.Contains(t, diagnoseOut, "replication 000, single copy")
	require.Contains(t, diagnoseOut, "slots free, room for")
	require.Contains(t, diagnoseOut, "filer listing succeeded")
	require.Contains(t, diagnoseOut, "PostgreSQL pg")
	require.Contains(t, statusOut, "v0.0.0-dev (current)",
		"the topology apply must restamp the bundle hash")

	// A repeat join with the same identity is a successful no-op.
	repeatJoin, code := h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "join",
		"--server", serverIP, "--token-file", tokenFile,
		"--role", "agent", "--capabilities", agentCapabilities, "--cluster", "e2e")
	require.Equal(t, 0, code, repeatJoin)

	// The agent host reports itself from local state without requiring the
	// Kubernetes API.
	agentStatus, code = h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, agentStatus)
	require.Contains(t, agentStatus, "Skali agent")

	// Declarative removal drains membership, asks the agent to uninstall,
	// and reconciles the database back to one healthy replica.
	agentRemove, code := h.vm("sudo", "/tmp/skali", "cluster", "node",
		"remove", agentName)
	require.Equal(t, 0, code, agentRemove)
	agentUninstall, code := h.vm("sudo", "/tmp/skali", "cluster", "apply",
		"--yes", "--wait")
	require.Equal(t, 0, code, agentUninstall)
	checkRegistryPods(1)
	_, code = h.vmOn(e2eAgentVM, "test", "-e", "/usr/local/bin/k3s")
	require.NotEqual(t, 0, code, "k3s must be gone from the agent VM")
	agentStatus, code = h.vmOn(e2eAgentVM, "sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, agentStatus)
	require.Contains(t, agentStatus, "fresh")

	nodeCount := strings.TrimSpace(h.vmOK("sh", "-c",
		"sudo k3s kubectl get nodes --no-headers | wc -l"))
	require.Equal(t, "1", nodeCount)
	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "database healthy (single)")

	// Repair phase: stop k3s, watch diagnose fail with the suggested
	// action, let repair restart it, and prove the repeat is a no-op.
	h.vmOK("sudo", "systemctl", "stop", "k3s")
	diagnoseOut, code = h.vm("sudo", "/tmp/skali", "cluster", "diagnose")
	require.NotEqual(t, 0, code, diagnoseOut)
	require.Contains(t, diagnoseOut, "k3s service")
	require.Contains(t, diagnoseOut, "skali cluster repair")

	repairOut, code := h.vm("sudo", "/tmp/skali", "cluster", "repair", "--yes")
	require.Equal(t, 0, code, repairOut)
	require.Contains(t, repairOut, "Restart k3s")
	require.Contains(t, repairOut, "authenticated listing succeeded")

	diagnoseOut, code = h.vm("sudo", "/tmp/skali", "cluster", "diagnose")
	require.Equal(t, 0, code, diagnoseOut)

	repeatRepair, code := h.vm("sudo", "/tmp/skali", "cluster", "repair", "--yes")
	require.Equal(t, 0, code, repeatRepair)
	require.Contains(t, repeatRepair, "nothing to repair")

	// Restore is an entry point only: it prints the recovery contract and
	// refuses.
	restoreOut, code := h.vm("sudo", "/tmp/skali", "cluster", "restore")
	require.NotEqual(t, 0, code, restoreOut)
	require.Contains(t, restoreOut, "installation record")
	require.Contains(t, restoreOut, "database backup")
	require.Contains(t, restoreOut, "restore is not available yet")

	// Repeat bare execution with closed stdin performs no mutation.
	before := h.vmOK("sudo", "k3s", "kubectl", "get", "deploy", "-n", "skali-system",
		"-o", "jsonpath={range .items[*]}{.metadata.name}={.metadata.resourceVersion} {end}")
	repeatRun, code := h.vm("sh", "-c", "sudo /tmp/skali cluster </dev/null")
	require.Equal(t, 0, code, repeatRun)
	after := h.vmOK("sudo", "k3s", "kubectl", "get", "deploy", "-n", "skali-system",
		"-o", "jsonpath={range .items[*]}{.metadata.name}={.metadata.resourceVersion} {end}")
	require.Equal(t, before, after, "read-only detection must not mutate the cluster")

	// Scoped uninstall: bundle first (bare k3s survives), then the node.
	bundleOut, code := h.vm("sudo", "/tmp/skali", "cluster", "uninstall", "--scope", "bundle", "--confirm", "e2e")
	require.Equal(t, 0, code, bundleOut)
	_, code = h.vm("sudo", "k3s", "kubectl", "get", "namespace", "skali-system")
	require.NotEqual(t, 0, code, "skali-system must be gone after the bundle uninstall")
	active := strings.TrimSpace(h.vmOK("systemctl", "is-active", "k3s"))
	require.Equal(t, "active", active, "bare k3s must keep running")

	nodeOut, code := h.vm("sudo", "/tmp/skali", "cluster", "uninstall", "--scope", "node", "--confirm", "e2e")
	require.Equal(t, 0, code, nodeOut)
	_, code = h.vm("test", "-e", "/usr/local/bin/k3s")
	require.NotEqual(t, 0, code, "k3s must be uninstalled")
	_, code = h.vm("sudo", "test", "-e", "/var/lib/skali")
	require.NotEqual(t, 0, code, "/var/lib/skali must be gone")

	// The host detects as fresh again.
	statusOut, code = h.vm("sudo", "/tmp/skali", "cluster", "status")
	require.Equal(t, 0, code, statusOut)
	require.Contains(t, statusOut, "fresh")
}

// A small manifest can fit entirely in filer metadata. Write a larger
// blob so that the diagnostic has a real registry volume to measure.
func (h *installerHarness) pushRegistryBlob(token string) {
	t := h.t
	t.Helper()
	const registry = "http://127.0.0.1:30500"
	data := strings.Repeat("skali", 256<<10)
	file := h.writeFixture("registry-blob", data)
	auth := "Authorization: Bearer " + token
	headers, code := h.vm("curl", "-fsSi", "-H", auth, "-X", "POST", registry+"/v2/cache/docker.io/library/alpine/blobs/uploads/")
	require.Equal(t, 0, code, headers)
	location := regexp.MustCompile(`(?im)^location: (\S+)`).FindStringSubmatch(headers)
	require.Len(t, location, 2)
	upload := strings.TrimPrefix(location[1], registry)
	require.True(t, strings.HasPrefix(upload, "/v2/"))
	out, code := h.vm("curl", "-fsS", "-X", "PUT", "-H", auth, "-H", "Content-Type: application/octet-stream",
		"--data-binary", "@"+file, registry+upload+fmt.Sprintf("&digest=sha256:%x", sha256.Sum256([]byte(data))))
	require.Equal(t, 0, code, out)
}

// migrateRegistry exercises a real cached manifest and a digest-only pull
// using the same node credential and Traefik routes as the installed CLI.
func (h *installerHarness) migrateRegistry(token string) {
	t := h.t
	t.Helper()
	const base = "http://127.0.0.1:30500/v2/cache/docker.io/library/alpine"
	curl := func(args ...string) string {
		t.Helper()
		out, code := h.vm(append([]string{"curl", "-fsS", "-H", "Authorization: Bearer " + token}, args...)...)
		require.Equal(t, 0, code, out)
		return out
	}
	uid := func() string {
		return h.vmOK("sudo", "k3s", "kubectl", "get", "pvc", "skali-registry-data", "-n", "skali-system", "-o", "jsonpath={.metadata.uid}")
	}
	before := uid()
	require.NotEmpty(t, before)
	const config = `{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(config)))
	headers := curl("-i", "-X", "POST", base+"/blobs/uploads/")
	location := regexp.MustCompile(`(?im)^location: (\S+)`).FindStringSubmatch(headers)
	require.Len(t, location, 2)
	curl("-X", "PUT", "-H", "Content-Type: application/octet-stream", "--data", config, location[1]+"&digest="+hash)
	const mime = "application/vnd.oci.image.manifest.v1+json"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","size":%d,"digest":%q},"layers":[]}`, mime, len(config), hash)
	curl("-X", "PUT", "-H", "Content-Type: "+mime, "--data", manifest, base+"/manifests/migrated")
	// Scope the test DNS and trust anchor to the migrating process. No
	// changes to the host's resolver or system trust store.
	script := `set -eu
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -keyout "$d/key" -out "$d/crt" -subj '/CN=registry.skali.e2e.test' -addext 'subjectAltName=DNS:registry.skali.e2e.test' 2>/dev/null
k3s kubectl create secret tls skali-registry-tls -n skali-system --cert="$d/crt" --key="$d/key"
cp /etc/hosts "$d/hosts"
echo "$(k3s kubectl get svc traefik -n kube-system -o jsonpath='{.spec.clusterIP}') registry.skali.e2e.test" >>"$d/hosts"
mount --bind "$d/hosts" /etc/hosts
export SSL_CERT_FILE="$d/crt"
/tmp/skali cluster migrate-registry --yes`
	out := h.vmOK("sudo", "unshare", "-m", "--", "sh", "-c", script)
	require.Contains(t, out, "Registry migration complete")
	require.Equal(t, before, uid())
	require.Equal(t, config, curl(base+"/blobs/"+hash))
	require.Equal(t, manifest, curl("-H", "Accept: "+mime, base+fmt.Sprintf("/manifests/sha256:%x", sha256.Sum256([]byte(manifest)))))
	_, code := h.vm("sudo", "/tmp/skali", "cluster", "migrate-registry", "--abort", "--yes")
	require.NotEqual(t, 0, code)
	journal := func() clusterstate.RegistryMigration {
		var m clusterstate.RegistryMigration
		raw := h.vmOK("sudo", "k3s", "kubectl", "get", "configmap", clusterstate.StateName, "-n", clusterstate.Namespace, "-o", `jsonpath={.data.registry-migration\.json}`)
		require.NoError(t, json.Unmarshal([]byte(raw), &m))
		return m
	}
	require.True(t, journal().RetireAfter.After(time.Now().Add(23*time.Hour)))
	path := clusterstate.RegistrySourcePath(strings.TrimSpace(before))
	require.NotEmpty(t, path)
	h.vmOK("sudo", "test", "-d", path)
	h.vmOK("sudo", "/tmp/skali", "cluster", "migrate-registry", "--retire-source", "--yes")
	require.Eventually(t, func() bool { return journal().Phase == clusterstate.RegistryRetired }, 2*time.Minute, 3*time.Second)
	h.vmOK("sudo", "test", "!", "-e", path)
	require.Equal(t, config, curl(base+"/blobs/"+hash))
}
