package registrymigration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Hinkolas/skali/internal/registrytoken"
)

type descriptor struct{ Digest string }
type manifest struct {
	Manifests []descriptor
	Config    descriptor
	Layers    []descriptor
}

var web = &http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Read every current tag, digest-only revision and linked blob through
// Distribution. Follow descriptors too: an absent layer link must fail
// even when all files that still existed on disk copied successfully.
func (inv inventory) verify(ctx context.Context, client *http.Client, base string, token func(string) (string, error), sample bool) error {
	pending := inv.pulls
	if sample {
		for _, p := range pending {
			if p.kind == "manifests" {
				pending = []pull{p}
				if p.ref != p.digest {
					break
				}
			}
		}
	}
	if len(pending) == 0 {
		req, err := http.NewRequestWithContext(ctx, "GET", base+"/v2/", nil)
		if err != nil {
			return err
		}
		res, err := get(client, req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 401 || res.Header.Get("Docker-Distribution-Api-Version") != "registry/2.0" {
			return fmt.Errorf("expected registry challenge at %s, got %s", base, res.Status)
		}
	}
	seen := map[pull]bool{}
	for len(pending) > 0 {
		p := pending[0]
		pending = pending[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		bearer, err := token(p.repo)
		if err != nil {
			return err
		}
		m, err := p.read(ctx, client, base, bearer)
		if err != nil {
			return fmt.Errorf("pull %s/%s/%s via %s: %w", p.repo, p.kind, p.ref, base, err)
		}
		for _, d := range m.Manifests {
			pending = append(pending, pull{p.repo, "manifests", d.Digest, d.Digest})
		}
		if m.Config.Digest != "" {
			m.Layers = append(m.Layers, m.Config)
		}
		for _, d := range m.Layers {
			pending = append(pending, pull{p.repo, "blobs", d.Digest, d.Digest})
		}
	}
	return nil
}

func (p pull) read(ctx context.Context, client *http.Client, base, bearer string) (manifest, error) {
	var m manifest
	if strings.ContainsAny(p.ref, "/?#%") || p.ref == "." || p.ref == ".." || p.ref == "" {
		return m, fmt.Errorf("invalid registry reference %q", p.ref)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/v2/"+p.repo+"/"+p.kind+"/"+p.ref, nil)
	if err != nil {
		return m, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := get(client, req)
	if err != nil {
		return m, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return m, fmt.Errorf("registry returned %s", res.Status)
	}
	var r io.Reader = res.Body
	var raw bytes.Buffer
	if p.kind == "manifests" {
		r = io.TeeReader(io.LimitReader(r, 16<<20), &raw)
	}
	got, err := digest(r)
	if err != nil {
		return m, err
	}
	if got != p.digest {
		return m, fmt.Errorf("digest mismatch: got %s, expected %s", got, p.digest)
	}
	if p.kind == "manifests" {
		err = json.Unmarshal(raw.Bytes(), &m)
	}
	return m, err
}

func pullToken(signer *registrytoken.Signer) func(string) (string, error) {
	return func(repo string) (string, error) {
		return signer.Mint(registrytoken.Service, "registry-migration", []registrytoken.Access{{Type: "repository", Name: repo, Actions: []string{"pull"}}}, time.Now(), registrytoken.TokenTTL)
	}
}

// Traefik can briefly route to a terminating endpoint after a rollout.
// Retry gateway failures only. Never excuse a missing or corrupt object.
func get(client *http.Client, req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		res, err := client.Do(req)
		if err != nil || attempt == 5 || (res.StatusCode != 502 && res.StatusCode != 503 && res.StatusCode != 504) {
			return res, err
		}
		res.Body.Close()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(2 * time.Second):
		}
	}
}
