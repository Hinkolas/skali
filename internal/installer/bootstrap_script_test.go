package installer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Curl is routed through an in-process fixture server; install and mkdir are
// redirected so the real bootstrap script never touches system directories.
func TestInstallScript(t *testing.T) {
	type release struct {
		Tag        string `json:"tag_name"`
		Title      string `json:"name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Body       string `json:"body"`
		Assets     any    `json:"assets,omitempty"`
	}
	// Deliberately put names before IDs and include nested lookalikes.
	assetMetadata := json.RawMessage(`[{"name":"skali_linux_amd64","uploader":{"name":"skali_linux_amd64","id":999},"id":1},{"name":"skali-hostd_linux_amd64","id":2},{"name":"checksums.txt","id":3}]`)
	candidates := []release{
		{Tag: "v0.1.99"},
		{Tag: "v0.4.0", Title: "[WITHDRAWN] v0.4.0"},
		{Tag: "v0.5.0-rc.1", Prerelease: true, Title: "[withdrawn] v0.5.0-rc.1"},
		{Tag: "v0.3.0-rc.2", Prerelease: true},
		{Tag: "v0.3.0-rc.10", Prerelease: true, Body: `Fake metadata: {"tag_name":"v99.0.0","draft":false} and an escaped slash \\"`},
		{Tag: "v9.0.0", Draft: true},
		{Tag: "v99.0.0-dev"},
		{Tag: "v0.3.0-beta.99", Prerelease: true},
	}
	for _, tc := range []struct {
		name, channel, pin, want, failure, raw string
		releases                               []release
		private, pretty, badChecksum, noStable bool
		noCompletions                          bool
		mac, pathReady                         bool
		shell, pathHint                        string
	}{
		{name: "stable default", want: "v0.2.0"},
		{name: "withdrawn latest stable", raw: `{"tag_name":"v0.4.0","name":"[Withdrawn] v0.4.0","draft":false,"prerelease":false}`, releases: candidates, want: "v0.1.99", private: true},
		{name: "stale listing cannot restore withdrawn latest", raw: `{"tag_name":"v0.4.0","name":"[withdrawn]","draft":false,"prerelease":false}`, releases: []release{{Tag: "v0.4.0"}, {Tag: "v0.3.0"}}, want: "v0.3.0"},
		{name: "all withdrawn", channel: "beta", releases: []release{{Tag: "v0.4.0", Title: "[withdrawn]"}}, failure: "no published release"},
		{name: "only title matters", channel: "beta", releases: []release{{Tag: "v0.4.0", Body: "[withdrawn]", Assets: []map[string]string{{"name": "[withdrawn]"}}}}, want: "v0.4.0"},
		{name: "mac zsh PATH setup", want: "v0.2.0", mac: true, shell: "/bin/zsh", pathHint: `>> "${ZDOTDIR:-$HOME}/.zshrc"`},
		{name: "mac bash PATH setup", want: "v0.2.0", mac: true, shell: "/bin/bash", pathHint: `>> "$HOME/.bash_profile"`},
		{name: "mac sh PATH setup", want: "v0.2.0", mac: true, shell: "/bin/sh", pathHint: `>> "$HOME/.profile"`},
		{name: "mac fish PATH setup", want: "v0.2.0", mac: true, shell: "/opt/homebrew/bin/fish", pathHint: `fish_add_path "$HOME/.local/bin"`},
		{name: "mac unknown shell PATH setup", want: "v0.2.0", mac: true, shell: "/bin/other", pathHint: `invoke skali directly: "$HOME/.local/bin/skali"`},
		{name: "mac PATH already configured", want: "v0.2.0", mac: true, shell: "/bin/zsh", pathReady: true},
		{name: "completions skipped", want: "v0.2.0", noCompletions: true},
		{name: "beta includes prereleases", channel: "beta", releases: candidates, want: "v0.3.0-rc.10"},
		{name: "pretty metadata", channel: "beta", releases: candidates, want: "v0.3.0-rc.10", pretty: true},
		{name: "stable outranks its prereleases", channel: "beta", releases: append(append([]release{}, candidates...), release{Tag: "v0.3.0"}), want: "v0.3.0"},
		{name: "version overrides channel", pin: "v0.1.0-alpha.1", want: "v0.1.0-alpha.1"},
		{name: "legacy latest alias", channel: "beta", pin: "latest", releases: candidates, want: "v0.3.0-rc.10"},
		{name: "private asset IDs", channel: "beta", releases: candidates, want: "v0.3.0-rc.10", private: true},
		{name: "private stable cached metadata", want: "v0.2.0", private: true},
		{name: "private pinned version", pin: "v0.1.0-alpha.1", want: "v0.1.0-alpha.1", private: true},
		{name: "pagination", channel: "beta", releases: append(make([]release, 100), release{Tag: "v1.0.0-alpha.1", Prerelease: true}), want: "v1.0.0-alpha.1"},
		{name: "empty channel", channel: "beta", failure: "no published release"},
		{name: "no stable release", noStable: true, failure: "SKALI_CHANNEL=beta"},
		{name: "invalid metadata", raw: `{"tag_name":"unfinished`, failure: "invalid release metadata"},
		{name: "stable rejects prerelease metadata", raw: `{"tag_name":"v0.3.0-rc.1","draft":false,"prerelease":true}`, failure: "no published release"},
		{name: "invalid channel", channel: "nightly", failure: "SKALI_CHANNEL must be"},
		{name: "invalid version", pin: "../../main", failure: "SKALI_VERSION must be"},
		{name: "checksum mismatch", want: "v0.2.0", badChecksum: true, failure: "checksum mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			toolsDir := filepath.Join(root, "tools")
			dest := filepath.Join(root, "installed")
			assetName := "skali_linux_amd64"
			if tc.mac {
				dest = filepath.Join(root, ".local", "bin")
				assetName = "skali_darwin_arm64"
			}
			require.NoError(t, os.MkdirAll(toolsDir, 0755))
			require.NoError(t, os.MkdirAll(dest, 0755))
			shims := map[string]string{
				"curl":    `exec "$SKALI_TEST_EXECUTABLE" -test.run=^TestInstallCurlHelper$ -- "$@"`,
				"uname":   `case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; esac`,
				"id":      `echo 0`,
				"install": `cp "$3" "$SKALI_TEST_DEST/${4##*/}" && chmod 0755 "$SKALI_TEST_DEST/${4##*/}"`,
				"mkdir":   `exit 0`,
			}
			if tc.mac {
				shims["uname"] = `case "$1" in -s) echo Darwin ;; -m) echo arm64 ;; esac`
			}
			for name, script := range shims {
				require.NoError(t, os.WriteFile(filepath.Join(toolsDir, name), []byte("#!/bin/sh\n"+script+"\n"), 0755))
			}
			// The fixture CLI records how the script invokes it after the
			// install, which is where completions get installed.
			calls := filepath.Join(root, "calls")
			fixtureCLI := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SKALI_TEST_CALLS\"\n"
			assets := map[string]string{assetName: fixtureCLI}
			var checksums strings.Builder
			for name, body := range assets {
				fmt.Fprintf(&checksums, "%x  %s\n", sha256.Sum256([]byte(body)), name)
			}
			assets["checksums.txt"] = checksums.String()
			if tc.badChecksum {
				assets["skali_linux_amd64"] = "corrupted CLI"
			}
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				original := r.URL.Query().Get("url")
				mu.Lock()
				requests = append(requests, original)
				mu.Unlock()
				if strings.HasPrefix(original, "https://api.github.com/") && tc.private {
					require.Equal(t, "Bearer synthetic-fixture-token", r.Header.Get("Authorization"))
				}
				encode := func(v any) {
					enc := json.NewEncoder(w)
					if tc.pretty {
						enc.SetIndent("", "  ")
					}
					require.NoError(t, enc.Encode(v))
				}
				const api = "https://api.github.com/repos/Hinkolas/skali/releases"
				switch {
				case original == api+"/latest":
					if tc.raw != "" {
						fmt.Fprint(w, tc.raw)
						return
					}
					if tc.noStable {
						http.NotFound(w, r)
						return
					}
					encode(release{Tag: "v0.2.0", Assets: assetMetadata})
				case strings.HasPrefix(original, api+"?"):
					if strings.HasSuffix(original, "page=1") {
						if len(tc.releases) > 100 {
							encode(tc.releases[:100])
						} else if tc.releases == nil {
							encode([]release{})
						} else {
							encode(tc.releases)
						}
					} else {
						encode(tc.releases[100:])
					}
				case original == api+"/tags/"+tc.want:
					encode(release{Tag: tc.want, Assets: assetMetadata})
				case strings.HasPrefix(original, api+"/assets/"):
					require.Equal(t, "application/octet-stream", r.Header.Get("Accept"))
					names := map[string]string{"1": "skali_linux_amd64", "2": "skali-hostd_linux_amd64", "3": "checksums.txt"}
					fmt.Fprint(w, assets[names[strings.TrimPrefix(original, api+"/assets/")]])
				case strings.HasPrefix(original, "https://github.com/Hinkolas/skali/releases/download/"+tc.want+"/"):
					fmt.Fprint(w, assets[filepath.Base(original)])
				default:
					t.Errorf("unexpected download: %s", original)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			executable, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "../../install.sh")
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				if key == "PATH" || key == "HOME" || key == "SHELL" || key == "ZDOTDIR" || key == "GITHUB_TOKEN" || strings.HasPrefix(key, "SKALI_") {
					continue
				}
				cmd.Env = append(cmd.Env, entry)
			}
			searchPath := toolsDir + ":" + os.Getenv("PATH")
			if tc.pathReady {
				searchPath += ":" + dest
			}
			cmd.Env = append(cmd.Env, "PATH="+searchPath, "HOME="+root, "SHELL="+tc.shell, "SKALI_TEST_EXECUTABLE="+executable, "SKALI_TEST_SERVER="+server.URL, "SKALI_TEST_DEST="+dest, "SKALI_TEST_CALLS="+calls, "SKALI_CHANNEL="+tc.channel, "SKALI_VERSION="+tc.pin)
			if tc.noCompletions {
				cmd.Env = append(cmd.Env, "SKALI_COMPLETIONS=none")
			}
			if tc.private {
				cmd.Env = append(cmd.Env, "GITHUB_TOKEN=synthetic-fixture-token")
			}
			output, err := cmd.CombinedOutput()
			if tc.failure != "" {
				require.Error(t, err, string(output))
				require.Contains(t, string(output), tc.failure)
				_, err = os.Stat(filepath.Join(dest, "skali"))
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.NoError(t, err, string(output))
			require.Contains(t, string(output), "("+tc.want+")")
			if tc.mac && !tc.pathReady {
				require.Contains(t, string(output), "PATH setup required:")
				require.Contains(t, string(output), tc.pathHint)
				if tc.shell == "/bin/zsh" {
					// Execute the printed commands, then check that a new shell
					// can find the installed binary from the saved startup file.
					// Only the PATH setup block holds commands to run; the
					// suggestions after it are indented the same way.
					var commands []string
					inSetup := false
					for line := range strings.SplitSeq(string(output), "\n") {
						switch {
						case strings.HasPrefix(line, "PATH setup required:"):
							inSetup = true
						case line == "get started:":
							inSetup = false
						case inSetup && strings.HasPrefix(line, "  "):
							commands = append(commands, strings.TrimPrefix(line, "  "))
						}
					}
					require.NotEmpty(t, commands, string(output))
					activate := exec.CommandContext(ctx, "sh", "-ec", strings.Join(commands, "\n"))
					activate.Env = cmd.Env
					activationOutput, err := activate.CombinedOutput()
					require.NoError(t, err, string(activationOutput))
					lookup := exec.CommandContext(ctx, "sh", "-ec", `. "$HOME/.zshrc"; command -v skali`)
					lookup.Env = cmd.Env
					found, err := lookup.CombinedOutput()
					require.NoError(t, err, string(found))
					require.Equal(t, filepath.Join(dest, "skali"), strings.TrimSpace(string(found)))
				}
			} else {
				require.NotContains(t, string(output), "PATH setup required:")
			}
			got, err := os.ReadFile(filepath.Join(dest, "skali"))
			require.NoError(t, err)
			require.Equal(t, fixtureCLI, string(got))
			entries, err := os.ReadDir(dest)
			require.NoError(t, err)
			require.Len(t, entries, 1, "the CLI is the only binary installed; skali cluster fetches skali-hostd itself")
			recorded, err := os.ReadFile(calls)
			if tc.noCompletions {
				require.ErrorIs(t, err, os.ErrNotExist, "SKALI_COMPLETIONS=none skips the completion install")
			} else {
				require.NoError(t, err)
				require.Equal(t, "completion install\n", string(recorded), "the installed CLI installs completions for the login shell")
			}
			if tc.pin != "" && tc.pin != "latest" {
				mu.Lock()
				defer mu.Unlock()
				for _, request := range requests {
					require.NotContains(t, request, "/latest")
					require.NotContains(t, request, "?per_page=")
				}
			}
		})
	}
}

func TestInstallCurlHelper(t *testing.T) {
	server := os.Getenv("SKALI_TEST_SERVER")
	if server == "" {
		return
	}
	var target, output string
	headers := http.Header{}
	args := os.Args
	for i, arg := range args {
		if arg == "--" {
			args = args[i+1:]
			break
		}
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-o":
			i++
			output = args[i]
		case "-H":
			i++
			k, v, _ := strings.Cut(args[i], ":")
			headers.Add(k, strings.TrimSpace(v))
		default:
			if !strings.HasPrefix(args[i], "-") {
				target = args[i]
			}
		}
	}
	request, err := http.NewRequest("GET", server+"/?url="+url.QueryEscape(target), nil)
	if err != nil {
		os.Exit(2)
	}
	request.Header = headers
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(7)
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		os.Exit(22)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || os.WriteFile(output, body, 0600) != nil {
		os.Exit(23)
	}
	os.Exit(0)
}
