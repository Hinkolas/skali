package updates

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeGitHub serves a releases listing and its release.json assets; the
// SERVER placeholder in asset links becomes the server's own URL.
func fakeGitHub(t *testing.T, releases string, metadata map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var serverURL string
	mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "30", r.URL.Query().Get("per_page"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.ReplaceAll(releases, "SERVER", serverURL)))
	})
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		body, ok := metadata[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})
	server := httptest.NewServer(mux)
	serverURL = server.URL
	t.Cleanup(server.Close)
	return server
}

func TestGitHubFeedPicksNewestByVersionPerChannel(t *testing.T) {
	t.Parallel()
	server := fakeGitHub(t, `[
		{"tag_name":"v0.3.0-rc.1","prerelease":true,"published_at":"2026-09-01T00:00:00Z","html_url":"h/rc",
		 "assets":[{"name":"release.json","browser_download_url":"SERVER/assets/rc"}]},
		{"tag_name":"v0.2.1","prerelease":false,"published_at":"2026-08-20T00:00:00Z","html_url":"h/021",
		 "assets":[{"name":"checksums.txt","browser_download_url":"SERVER/assets/sums"}]},
		{"tag_name":"v0.2.2","prerelease":false,"draft":true,"published_at":"2026-08-25T00:00:00Z","html_url":"h/draft"},
		{"tag_name":"v0.10.0","prerelease":false,"published_at":"2026-08-01T00:00:00Z","html_url":"h/010",
		 "assets":[{"name":"release.json","browser_download_url":"SERVER/assets/010"}]},
		{"tag_name":"nightly","prerelease":false,"published_at":"2026-09-02T00:00:00Z","html_url":"h/nightly"}
	]`, map[string]string{
		"/assets/rc":  `{"version":"v0.3.0-rc.1","k3s":"v1.37.0+k3s1"}`,
		"/assets/010": `{"version":"v0.10.0","k3s":"v1.36.3+k3s1"}`,
	})
	feed := &GitHubFeed{URL: server.URL + "/releases", Client: server.Client()}
	ctx := context.Background()

	stable, err := feed.Latest(ctx, ChannelStable)
	require.NoError(t, err)
	require.Equal(t, "v0.10.0", stable.Version, "newest by version order, drafts and untagged builds ignored")
	require.False(t, stable.Prerelease)
	require.Equal(t, "v1.36.3+k3s1", stable.K3s)
	require.Equal(t, "h/010", stable.URL)

	beta, err := feed.Latest(ctx, ChannelBeta)
	require.NoError(t, err)
	require.Equal(t, "v0.10.0", beta.Version, "a prerelease of an older line never outranks a release")

	empty := fakeGitHub(t, `[]`, nil)
	none, err := (&GitHubFeed{URL: empty.URL + "/releases", Client: empty.Client()}).Latest(ctx, ChannelStable)
	require.NoError(t, err)
	require.Nil(t, none)

	_, err = (&GitHubFeed{URL: empty.URL + "/missing", Client: empty.Client()}).Latest(ctx, ChannelStable)
	var failure *FeedError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, FeedNotFound, failure.Kind, "a private or renamed repository answers 404")
	require.ErrorContains(t, err, "HTTP 404")
}

// Every way the feed can fail lands as a classified FeedError, so the
// Studio can tell "the update servers are offline" from "the feed URL is
// wrong" without parsing error text.
func TestGitHubFeedClassifiesFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	kindOf := func(t *testing.T, feed *GitHubFeed) FeedErrorKind {
		t.Helper()
		_, err := feed.Latest(ctx, ChannelStable)
		var failure *FeedError
		require.ErrorAs(t, err, &failure)
		return failure.Kind
	}

	// Nothing listens: connection refused is offline.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	offline := &GitHubFeed{URL: closedURL + "/releases"}
	require.Equal(t, FeedOffline, kindOf(t, offline))
	require.ErrorContains(t, &FeedError{Kind: FeedOffline, Detail: "x"}, "update servers unreachable")

	// An unresolvable host is offline too.
	require.Equal(t, FeedOffline, kindOf(t, &GitHubFeed{URL: "https://releases.invalid/releases"}))

	answer := func(code int, body string) *GitHubFeed {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return &GitHubFeed{URL: server.URL + "/releases", Client: server.Client()}
	}
	require.Equal(t, FeedNotFound, kindOf(t, answer(http.StatusNotFound, "")))
	require.Equal(t, FeedRateLimited, kindOf(t, answer(http.StatusForbidden, `{"message":"API rate limit exceeded"}`)))
	require.Equal(t, FeedRateLimited, kindOf(t, answer(http.StatusTooManyRequests, "")))
	require.Equal(t, FeedUnavailable, kindOf(t, answer(http.StatusBadGateway, "")))
	require.Equal(t, FeedInvalid, kindOf(t, answer(http.StatusOK, "<html>not json</html>")))
}

func TestGitHubFeedBetaIncludesPrereleases(t *testing.T) {
	t.Parallel()
	server := fakeGitHub(t, `[
		{"tag_name":"v0.3.0-rc.1","prerelease":true,"published_at":"2026-09-01T00:00:00Z","html_url":"h/rc"},
		{"tag_name":"v0.2.1","prerelease":false,"published_at":"2026-08-20T00:00:00Z","html_url":"h/021"}
	]`, nil)
	feed := &GitHubFeed{URL: server.URL + "/releases", Client: server.Client()}
	stable, err := feed.Latest(context.Background(), ChannelStable)
	require.NoError(t, err)
	require.Equal(t, "v0.2.1", stable.Version)
	beta, err := feed.Latest(context.Background(), ChannelBeta)
	require.NoError(t, err)
	require.Equal(t, "v0.3.0-rc.1", beta.Version)
	require.True(t, beta.Prerelease)

	_, err = ParseChannel("nightly")
	require.Error(t, err)
}

func TestGitHubFeedUserAgent(t *testing.T) {
	t.Parallel()
	var agents []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.Header.Get("User-Agent"))
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(server.Close)
	ctx := context.Background()

	_, err := (&GitHubFeed{URL: server.URL, Client: server.Client()}).Latest(ctx, ChannelStable)
	require.NoError(t, err)
	_, err = (&GitHubFeed{URL: server.URL, Client: server.Client(), UserAgent: "skali/v0.1.0"}).Latest(ctx, ChannelStable)
	require.NoError(t, err)
	require.Len(t, agents, 2)
	require.True(t, strings.HasPrefix(agents[0], "skalid/"), "the daemon scan is the default identity")
	require.Equal(t, "skali/v0.1.0", agents[1])
}

func TestGitHubFeedWithdrawal(t *testing.T) {
	t.Parallel()
	server := fakeGitHub(t, `[
		{"tag_name":"v0.5.0-rc.2","name":"[withdrawn] Skali RC2","prerelease":true},
		{"tag_name":"v0.5.0-rc.1","name":"Skali RC1","prerelease":true},
		{"tag_name":"v0.4.0","name":" [WITHDRAWN] Skali v0.4.0"},
		{"tag_name":"v0.3.0","body":"[withdrawn] older builds","assets":[{"name":"[withdrawn]"}]}
	]`, nil)
	feed := &GitHubFeed{URL: server.URL + "/releases"}
	stable, err := feed.Latest(t.Context(), ChannelStable)
	require.NoError(t, err)
	require.Equal(t, "v0.3.0", stable.Version)
	beta, err := feed.Latest(t.Context(), ChannelBeta)
	require.NoError(t, err)
	require.Equal(t, "v0.5.0-rc.1", beta.Version)

	feed.URL = fakeGitHub(t, `[{"tag_name":"v0.4.0","name":"[Withdrawn]"}]`, nil).URL + "/releases"
	none, err := feed.Latest(t.Context(), ChannelBeta)
	require.NoError(t, err)
	require.Nil(t, none)
}

func TestGitHubFeedCheckTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, response, wantErr string }{
		{"available", `{"tag_name":"v0.4.0","name":"Skali v0.4.0"}`, ""},
		{"withdrawn", `{"tag_name":"v0.4.0","name":"[withdrawn] v0.4.0"}`, "v0.4.0 has been withdrawn"},
		{"mismatch", `{"tag_name":"v0.3.0"}`, "cannot verify"},
		{"draft", `{"tag_name":"v0.4.0","draft":true}`, "cannot verify"},
		{"invalid", `[broken`, "cannot verify"},
		{"outage", "", "HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /releases/tags/v0.4.0", func(w http.ResponseWriter, _ *http.Request) {
				if tc.response == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				_, _ = w.Write([]byte(tc.response))
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			feed := &GitHubFeed{URL: server.URL + "/releases/"}
			err := feed.CheckTarget(t.Context(), "v0.4.0")
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}
