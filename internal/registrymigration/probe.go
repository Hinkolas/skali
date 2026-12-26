package registrymigration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrytoken"
)

func (m *migration) verifyWritable(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := m.waitPods(ctx, registry); err != nil {
		return err
	}
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	if err := bundle.CheckRegistryStorage(ctx, m.Client); err != nil {
		return err
	}
	defer m.ForgetServiceAddress(platform.Namespace, platform.S3Service, platform.S3Port)
	dst, closeDestination, err := m.destination(ctx)
	if err != nil {
		return err
	}
	defer closeDestination()
	if sample := m.journal.SampleDigest; sample != "" {
		if err := verifyBlob(ctx, dst, sample); err != nil {
			return fmt.Errorf("check migrated manifest: %w", err)
		}
	}
	signer, err := registrytoken.LoadSigner([]byte(m.profile.Production.TokenKeyPEM))
	if err != nil {
		return err
	}
	repo := "skali-migration/" + uuid.NewString()
	token, err := signer.Mint(registrytoken.Service, "registry-migration", []registrytoken.Access{
		{Type: "repository", Name: repo, Actions: []string{"pull", "push", "delete"}},
	}, time.Now(), registrytoken.TokenTTL)
	if err != nil {
		return err
	}
	return probeRegistry(ctx, fmt.Sprintf("http://127.0.0.1:%d", bundle.RegistryNodePort), repo, token, dst)
}

func verifyBlob(ctx context.Context, dst destination, sum string) error {
	h := strings.TrimPrefix(sum, "sha256:")
	if len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return errors.New("invalid registry blob digest")
	}
	got, err := objectDigest(ctx, dst, tree+"blobs/sha256/"+h[:2]+"/"+h+"/data")
	if err != nil {
		return err
	}
	if got != sum {
		return errors.New("registry blob digest mismatch")
	}
	return nil
}

// A unique config forces a cold read. Checking the same bytes directly in
// the migration root also detects a healthy registry pointing at another root.
func probeRegistry(ctx context.Context, base, repo, token string, dst destination) error {
	root := "/v2/" + repo + "/"
	request := func(method, path, mime, body string, want int) (string, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if mime != "" {
			req.Header.Set("Content-Type", mime)
		}
		res, err := web.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			return "", fmt.Errorf("registry probe %s: got %s, expected %d", method, res.Status, want)
		}
		return res.Header.Get("Location"), nil
	}
	uploads := root + "blobs/uploads/"
	location, err := request("POST", uploads, "", "", http.StatusAccepted)
	if err != nil {
		return err
	}
	u, err := url.Parse(location)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, uploads) || u.RawPath != "" || strings.Contains(u.Path, "..") {
		return errors.New("unexpected registry upload location")
	}
	config := fmt.Sprintf(`{"architecture":"amd64","os":"linux","config":{"Labels":{"probe":%q}},"rootfs":{"type":"layers","diff_ids":[]}}`, uuid.NewString())
	hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(config)))
	query := u.Query()
	query.Set("digest", hash)
	u.RawQuery = query.Encode()
	if _, err := request("PUT", u.RequestURI(), "application/octet-stream", config, http.StatusCreated); err != nil {
		return err
	}
	const mime = "application/vnd.oci.image.manifest.v1+json"
	body := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","size":%d,"digest":%q},"layers":[]}`, mime, len(config), hash)
	sum := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
	manifest := root + "manifests/" + sum
	if _, err := request("PUT", manifest, mime, body, http.StatusCreated); err != nil {
		return err
	}
	for _, p := range []pull{{repo, "manifests", sum, sum}, {repo, "blobs", hash, hash}} {
		if _, err := p.read(ctx, web, base, token); err != nil {
			return err
		}
	}
	if err := verifyBlob(ctx, dst, hash); err != nil {
		return err
	}
	for _, path := range []string{manifest, root + "blobs/" + hash} {
		if _, err := request("DELETE", path, "", "", http.StatusAccepted); err != nil {
			return err
		}
		if _, err := request("GET", path, "", "", http.StatusNotFound); err != nil {
			return err
		}
	}
	return nil
}
