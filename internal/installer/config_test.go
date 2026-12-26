package installer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The transcript's node.yaml shapes: the fresh server and the joining
// agent.
func TestParseNodeConfig(t *testing.T) {
	t.Parallel()
	config, err := ParseNodeConfig([]byte(`role: server
capabilities: [application, database, object-storage, registry, edge]
`))
	require.NoError(t, err)
	require.Equal(t, DefaultCluster, config.Cluster)
	require.Equal(t, "server", config.Role)
	require.Len(t, config.Capabilities, 5)

	named, err := ParseNodeConfig([]byte("cluster: e2e\nrole: server\ncapabilities: [application]\n"))
	require.NoError(t, err)
	require.Equal(t, "e2e", named.Cluster)

	agent, err := ParseNodeConfig([]byte(`role: agent
capabilities: [database]
join:
  server: https://cp-1.internal:6443
  tokenFile: /root/skali-join-token
`))
	require.NoError(t, err)
	require.Empty(t, agent.Cluster, "joining clusters are derived from current Skali tokens")
	require.NotNil(t, agent.Join)
	require.Equal(t, "https://cp-1.internal:6443", agent.Join.Server)
	require.Equal(t, "/root/skali-join-token", agent.Join.TokenFile)

	joiningServer, err := ParseNodeConfig([]byte(`role: server
capabilities: [application]
join:
  server: https://cp-1.internal:6443
  tokenFile: /root/skali-join-token
`))
	require.NoError(t, err)
	require.NotNil(t, joiningServer.Join)
	require.Equal(t, "server", joiningServer.Role)

	tokenDriven, err := ParseNodeConfig([]byte(`capabilities: [edge]
join:
  tokenFile: /root/skali-join-token
`))
	require.NoError(t, err)
	require.Empty(t, tokenDriven.Role)
	require.Empty(t, tokenDriven.Cluster)
	require.Empty(t, tokenDriven.Join.Server)

	pinned, err := ParseNodeConfig([]byte("role: server\ncapabilities: [edge]\nnodeIP: 192.168.64.5\n"))
	require.NoError(t, err)
	require.Equal(t, "192.168.64.5", pinned.NodeIP)
	require.Equal(t, "192.168.64.5", pinned.NodeNetwork().ClusterIP,
		"the deprecated alias still resolves to the cluster address")

	multiHomed, err := ParseNodeConfig([]byte(`role: server
capabilities: [edge]
network:
  clusterIP: 10.0.1.2
  publicIPs: [203.0.113.7]
  extraSANs: [cluster.example.com]
  coordinatorBind: [cluster, public]
`))
	require.NoError(t, err)
	require.Equal(t, NodeNetwork{
		ClusterIP: "10.0.1.2", PublicIPs: []string{"203.0.113.7"},
		ExtraSANs:       []string{"cluster.example.com"},
		CoordinatorBind: []string{"cluster", "public"},
	}, multiHomed.NodeNetwork())

}

func TestParseNodeConfigRejections(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		yaml string
		want string
	}{
		"unknown field":      {"role: server\ncapabilities: [edge]\ncolor: blue\n", "field color not found"},
		"bad role":           {"role: primary\ncapabilities: [edge]\n", "role must be server or agent"},
		"no capabilities":    {"role: server\ncapabilities: []\n", "at least one capability"},
		"unknown capability": {"role: server\ncapabilities: [gpu]\n", "unknown capability"},
		"agent without join": {"role: agent\ncapabilities: [database]\n",
			"role agent requires a join block"},
		"server join without token file": {"role: server\ncapabilities: [edge]\njoin:\n  server: https://cp-1.internal:6443\n",
			"join.tokenFile is required"},
		"join server not https": {"role: agent\ncapabilities: [database]\njoin:\n  server: http://cp-1.internal:6443\n  tokenFile: /root/token\n",
			"join server must be an https:// URL"},
		"join without token file": {"role: agent\ncapabilities: [database]\njoin:\n  server: https://cp-1.internal:6443\n",
			"join.tokenFile is required"},
		"bad node ip": {"role: server\ncapabilities: [edge]\nnodeIP: not-an-ip\n",
			"nodeIP \"not-an-ip\" is not a valid IP address"},
		"node ip disagrees with cluster ip": {
			"role: server\ncapabilities: [edge]\nnodeIP: 10.0.1.2\nnetwork:\n  clusterIP: 10.0.1.3\n",
			"keep only network.clusterIP"},
		"bad public ip": {"role: server\ncapabilities: [edge]\nnetwork:\n  publicIPs: [nope]\n",
			"public address \"nope\" is not a valid IP address"},
		"bad certificate name": {"role: server\ncapabilities: [edge]\nnetwork:\n  extraSANs: [\"not a name\"]\n",
			"neither an IP address nor a DNS name"},
		"public bind without public address": {
			"role: server\ncapabilities: [edge]\nnetwork:\n  coordinatorBind: [public]\n",
			"no public addresses are declared"},
		"removed VM configuration": {"role: server\ncapabilities: [edge]\nvm:\n  name: skali\n", "field vm not found"},
		"multiple documents":       {"role: server\ncapabilities: [edge]\n---\nrole: agent\ncapabilities: [edge]\n", "multiple YAML documents"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseNodeConfig([]byte(testCase.yaml))
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

// A complete init.yaml, including the image it requires.
func TestParseInitConfig(t *testing.T) {
	t.Parallel()
	config, err := ParseInitConfig([]byte(`endpoints:
  api: skali.example.com
  registry: registry.example.com
tls:
  issuerEmail: ops@example.com
admin:
  email: nicholas@example.com
  passwordFile: /root/skali-admin-password
skalid:
  image: ghcr.io/hinkolas/skalid:v2.0.0
`))
	require.NoError(t, err)
	require.Equal(t, "skali.example.com", config.Endpoints.API)
	require.Equal(t, "registry.example.com", config.Endpoints.Registry)
	require.Equal(t, "ops@example.com", config.TLS.IssuerEmail)
	require.Equal(t, "/root/skali-admin-password", config.Admin.PasswordFile)
	require.Equal(t, "ghcr.io/hinkolas/skalid:v2.0.0", config.Skalid.Image)
	require.Nil(t, config.Storage)
}

func TestParseInitConfigStorageDriver(t *testing.T) {
	t.Parallel()
	base := `endpoints:
  api: skali.example.com
  registry: registry.example.com
tls:
  issuerEmail: ops@example.com
admin:
  email: a@example.com
  passwordFile: /root/pw
skalid:
  image: skalid:dev
`
	_, err := ParseInitConfig([]byte(base + "storage:\n  driver: longhorn\n"))
	require.ErrorContains(t, err, "no longer supported")

	config, err := ParseInitConfig([]byte(base + "storage:\n  driver: local\n"))
	require.NoError(t, err)
	require.Equal(t, "local", config.Storage.Driver)

	_, err = ParseInitConfig([]byte(base + "storage:\n  driver: zfs\n"))
	require.ErrorContains(t, err, "storage.driver must be local")
	config, err = ParseInitConfig([]byte(base + "storage:\n  registry: s3\n"))
	require.NoError(t, err)
	require.Equal(t, "s3", config.Storage.Registry)
	_, err = ParseInitConfig([]byte(base + "storage:\n  registry: filesystem\n"))
	require.ErrorContains(t, err, "internal S3")
	_, err = ParseInitConfig([]byte(base + "storage:\n  registry: unknown\n"))
	require.ErrorContains(t, err, "storage.registry")
}

func TestParseInitConfigPlatformPreference(t *testing.T) {
	t.Parallel()
	base := `endpoints:
  api: skali.example.com
  registry: registry.example.com
tls:
  issuerEmail: ops@example.com
admin:
  email: a@example.com
  passwordFile: /root/pw
skalid:
  image: skalid:dev
`
	config, err := ParseInitConfig([]byte(base))
	require.NoError(t, err)
	require.Empty(t, config.PlatformPreference(), "an omitted platforms block keeps the recorded preference")

	config, err = ParseInitConfig([]byte(base + "platforms:\n  preference: [linux/arm64, linux/amd64]\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"linux/arm64", "linux/amd64"}, config.PlatformPreference(),
		"the preference keeps its authored order")

	_, err = ParseInitConfig([]byte(base + "platforms:\n  preference: [linux/riscv64]\n"))
	require.ErrorContains(t, err, "platforms.preference")

	_, err = ParseInitConfig([]byte(base + "platforms:\n  preference: [linux/arm64, linux/arm64]\n"))
	require.ErrorContains(t, err, "twice")
}

func TestParseInitConfigEdge(t *testing.T) {
	t.Parallel()
	base := `endpoints:
  api: skali.example.com
  registry: registry.example.com
tls:
  issuerEmail: ops@example.com
admin:
  email: a@example.com
  passwordFile: /root/pw
skalid:
  image: skalid:dev
`
	config, err := ParseInitConfig([]byte(base))
	require.NoError(t, err)
	require.Nil(t, config.Edge, "an omitted edge block keeps the recorded settings")

	config, err = ParseInitConfig([]byte(base + "edge:\n  proxyProtocol:\n    trustedIPs: [10.0.0.2, 2001:db8::/64]\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.2", "2001:db8::/64"}, config.Edge.ProxyProtocolTrustedIPs())

	config, err = ParseInitConfig([]byte(base + "edge: {}\n"))
	require.NoError(t, err)
	require.NotNil(t, config.Edge, "an empty edge block is an explicit choice: PROXY protocol off")
	require.Empty(t, config.Edge.ProxyProtocolTrustedIPs())

	_, err = ParseInitConfig([]byte(base + "edge:\n  proxyProtocol:\n    trustedIPs: [10.42.0.0/16]\n"))
	require.ErrorContains(t, err, "init config: edge:")

	_, err = ParseInitConfig([]byte(base + "edge:\n  proxyProtocol:\n    trusted: [10.0.0.2]\n"))
	require.Error(t, err, "the edge block is strict like the rest of init.yaml")
}

func TestParseInitConfigRejections(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"endpoints": "endpoints:\n  api: skali.example.com\n  registry: registry.example.com\n",
		"tls":       "tls:\n  issuerEmail: ops@example.com\n",
		"admin":     "admin:\n  email: a@example.com\n  passwordFile: /root/pw\n",
		"skalid":    "skalid:\n  image: skalid:dev\n",
	}
	build := func(omit string) string {
		var document strings.Builder
		for _, key := range []string{"endpoints", "tls", "admin", "skalid"} {
			if key != omit {
				document.WriteString(base[key])
			}
		}
		return document.String()
	}
	cases := map[string]string{
		"endpoints": "endpoints.api is required",
		"tls":       "tls.issuerEmail is required",
		"admin":     "admin.email is required",
		"skalid":    "skalid.image is required",
	}
	for omit, want := range cases {
		t.Run("missing "+omit, func(t *testing.T) {
			t.Parallel()
			_, err := ParseInitConfig([]byte(build(omit)))
			require.ErrorContains(t, err, want)
		})
	}

	t.Run("missing endpoints.registry", func(t *testing.T) {
		t.Parallel()
		document := "endpoints:\n  api: skali.example.com\n" + base["tls"] + base["admin"] + base["skalid"]
		_, err := ParseInitConfig([]byte(document))
		require.ErrorContains(t, err, "endpoints.registry is required")
	})

	_, err := ParseInitConfig([]byte(build("") + "extra: field\n"))
	require.ErrorContains(t, err, "field extra not found")
}

// The generated schemas stay in sync with the wire types.
func TestConfigSchemas(t *testing.T) {
	t.Parallel()
	node, err := NodeConfigJSONSchema()
	require.NoError(t, err)
	require.Contains(t, string(node), NodeSchemaID)
	require.Contains(t, string(node), `"server"`)
	require.NotContains(t, string(node), `"vm"`)

	initSchema, err := InitConfigJSONSchema()
	require.NoError(t, err)
	require.Contains(t, string(initSchema), InitSchemaID)
	require.Contains(t, string(initSchema), "issuerEmail")
	require.Contains(t, string(initSchema), "managed-registry domain")
}
