// Package registrymigration moves an offline Distribution tree into a
// private, per-attempt S3 root, then proves it through the registry API.
package registrymigration

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/minio/minio-go/v7"

	"github.com/Hinkolas/skali/internal/registrys3"
)

const tree = "docker/registry/v2/"

type pull struct{ repo, kind, ref, digest string }
type inventory struct {
	pulls  []pull
	hashes map[string]string
	bytes  int64
}

type destination interface {
	list(context.Context) (map[string]int64, error)
	put(context.Context, string, io.Reader, int64) error
	get(context.Context, string) (io.ReadCloser, error)
}

type bucket struct {
	client *minio.Client
	prefix string
}

func (b bucket) list(ctx context.Context) (map[string]int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := map[string]int64{}
	for obj := range b.client.ListObjects(ctx, registrys3.Bucket, minio.ListObjectsOptions{Prefix: b.prefix, Recursive: true}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		result[strings.TrimPrefix(obj.Key, b.prefix)] = obj.Size
	}
	return result, ctx.Err()
}

func (b bucket) put(ctx context.Context, key string, r io.Reader, n int64) error {
	_, err := b.client.PutObject(ctx, registrys3.Bucket, b.prefix+key, r, n, minio.PutObjectOptions{})
	return err
}

func (b bucket) get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.client.GetObject(ctx, registrys3.Bucket, b.prefix+key, minio.GetObjectOptions{})
}

func digest(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

// Stream directly from the read-only mount. No extraction, local disk
// staging, ETag assumptions or repository enumeration via the catalog.
func copyTree(ctx context.Context, archive io.Reader, dst destination, verified func(int, int64) error) (inventory, error) {
	inv := inventory{hashes: map[string]string{}}
	existing, err := dst.list(ctx)
	if err != nil {
		return inv, err
	}
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return inv, err
		}
		key := strings.TrimPrefix(hdr.Name, "./")
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || !fs.ValidPath(key) || !strings.HasPrefix(key, tree) || strings.ContainsAny(key, "\\?#%") {
			return inv, fmt.Errorf("unexpected registry path %q", hdr.Name)
		}
		if strings.HasPrefix(key, tree+"repositories/") && strings.Contains(key, "/_uploads/") {
			continue
		}
		if _, ok := inv.hashes[key]; ok {
			return inv, fmt.Errorf("duplicate source object %q", key)
		}
		if err := inv.copyFile(ctx, dst, existing, key, tr, hdr.Size); err != nil {
			return inv, fmt.Errorf("copy %s: %w", key, err)
		}
		if verified != nil {
			if err := verified(len(inv.hashes), inv.bytes); err != nil {
				return inv, err
			}
		}
	}
	// The remote tar process must have exited successfully before verification.
	if _, err := io.Copy(io.Discard, archive); err != nil {
		return inv, err
	}
	keys, err := dst.list(ctx)
	if err != nil {
		return inv, err
	}
	if len(keys) != len(inv.hashes) {
		return inv, fmt.Errorf("inventory mismatch: source %d objects, destination %d", len(inv.hashes), len(keys))
	}
	for key := range inv.hashes {
		if _, ok := keys[key]; !ok {
			return inv, fmt.Errorf("missing destination key %s", key)
		}
	}
	return inv, nil
}

func (inv *inventory) copyFile(ctx context.Context, dst destination, existing map[string]int64, key string, r io.Reader, size int64) error {
	h := sha256.New()
	var link bytes.Buffer
	if path.Base(key) == "link" {
		if size > 1024 {
			return errors.New("oversized link")
		}
		r = io.TeeReader(r, &link)
	}
	r = io.TeeReader(r, h)
	if n, ok := existing[key]; ok {
		if n != size {
			return errors.New("existing object size differs")
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
	} else if err := dst.put(ctx, key, r, size); err != nil {
		return err
	}
	sum := fmt.Sprintf("sha256:%x", h.Sum(nil))
	if strings.HasPrefix(key, tree+"blobs/sha256/") && path.Base(key) == "data" && path.Base(path.Dir(key)) != strings.TrimPrefix(sum, "sha256:") {
		return errors.New("source blob digest mismatch")
	}
	obj, err := dst.get(ctx, key)
	if err != nil {
		return err
	}
	defer obj.Close()
	got, err := digest(obj)
	if err != nil {
		return err
	}
	if got != sum {
		return errors.New("destination SHA-256 mismatch")
	}
	inv.hashes[key] = sum
	inv.bytes += size
	if path.Base(key) == "link" {
		repo, ref, ok := strings.Cut(strings.TrimPrefix(key, tree+"repositories/"), "/_")
		if !ok || repo == "" || !strings.HasPrefix(key, tree+"repositories/") {
			return errors.New("invalid repository link")
		}
		d := link.String()
		if len(d) != 71 || !strings.HasPrefix(d, "sha256:") || strings.Trim(d[7:], "0123456789abcdef") != "" {
			return errors.New("invalid link digest")
		}
		if strings.HasPrefix(ref, "layers/") || strings.HasPrefix(ref, "manifests/revisions/") {
			if !strings.HasSuffix(ref, "/sha256/"+d[7:]+"/link") {
				return errors.New("link path and digest disagree")
			}
		}
		p := pull{repo, "manifests", d, d}
		switch {
		case strings.HasPrefix(ref, "layers/"):
			p.kind = "blobs"
		case strings.HasPrefix(ref, "manifests/tags/") && strings.HasSuffix(ref, "/current/link"):
			p.ref = strings.TrimSuffix(strings.TrimPrefix(ref, "manifests/tags/"), "/current/link")
		case strings.HasPrefix(ref, "manifests/revisions/"):
		default:
			return nil // historical tag index and other metadata copied byte for byte
		}
		inv.pulls = append(inv.pulls, p)
	}
	return nil
}
