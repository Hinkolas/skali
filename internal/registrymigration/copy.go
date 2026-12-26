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
	// MinIO retries single PUTs by seeking back to the start, even when
	// its progress wrapper sits on a one-way tar reader. Hash the source
	// only once and give the SDK a replayable body. For multipart uploads
	// the SDK already buffers and rewinds each part independently.
	const partSize = 16 << 20
	if n < 0 {
		return errors.New("negative registry object size")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n <= partSize {
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return fmt.Errorf("read registry object for upload: %w", err)
		}
		r = bytes.NewReader(buf)
	}
	opts := minio.PutObjectOptions{}
	// Let the SDK scale up the part size beyond S3's 10,000-part limit.
	if n <= partSize*10_000 {
		opts.PartSize = partSize
	}
	_, err := b.client.PutObject(ctx, registrys3.Bucket, b.prefix+key, r, n, opts)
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

// A retry reads the fenced source once to size the remaining work. Only
// exact, verified matches count as reusable. Never credit unrelated keys,
// or treat a failed S3 read as permission to overwrite an object.
type copyPlan struct {
	reuse     map[string]int64
	remaining int64
}

func planRetry(ctx context.Context, archive io.Reader, dst destination, existing map[string]int64, scanned func(int, int64) error) (copyPlan, error) {
	plan := copyPlan{reuse: make(map[string]int64)}
	var count int
	var bytesRead int64
	err := walkTree(archive, func(key string, r io.Reader, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sum, err := digest(r)
		if err != nil {
			return err
		}
		if err := checkBlob(key, sum); err != nil {
			return err
		}
		count++
		bytesRead += size
		if scanned != nil {
			if err := scanned(count, bytesRead); err != nil {
				return err
			}
		}
		if n, ok := existing[key]; ok {
			delete(existing, key)
			if n == size {
				got, err := objectDigest(ctx, dst, key)
				if err != nil {
					return fmt.Errorf("check %s: %w", key, err)
				}
				if got == sum {
					plan.reuse[key] = size
					return nil
				}
			}
		}
		plan.remaining += size
		return nil
	})
	if err == nil && len(existing) != 0 {
		err = errors.New("unexpected objects in migration destination")
	}
	return plan, err
}

func walkTree(archive io.Reader, visit func(string, io.Reader, int64) error) error {
	seen := map[string]bool{}
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		key := strings.TrimPrefix(hdr.Name, "./")
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || !fs.ValidPath(key) || !strings.HasPrefix(key, tree) || strings.ContainsAny(key, "\\?#%") {
			return fmt.Errorf("unexpected registry path %q", hdr.Name)
		}
		if strings.HasPrefix(key, tree+"repositories/") && strings.Contains(key, "/_uploads/") {
			continue
		}
		if seen[key] {
			return fmt.Errorf("duplicate source object %q", key)
		}
		seen[key] = true
		if err := visit(key, tr, hdr.Size); err != nil {
			return err
		}
	}
	// Wait for the remote tar command to exit, including any late errors.
	_, err := io.Copy(io.Discard, archive)
	return err
}

func copyTree(ctx context.Context, archive io.Reader, dst destination, reuse map[string]int64, verified func(int, int64) error) (inventory, error) {
	inv := inventory{hashes: map[string]string{}}
	err := walkTree(archive, func(key string, r io.Reader, size int64) error {
		if err := inv.copyFile(ctx, dst, reuse, key, r, size); err != nil {
			return fmt.Errorf("copy %s: %w", key, err)
		}
		if verified != nil {
			return verified(len(inv.hashes), inv.bytes)
		}
		return nil
	})
	if err != nil {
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
	if err := checkBlob(key, sum); err != nil {
		return err
	}
	got, err := objectDigest(ctx, dst, key)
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

func checkBlob(key, sum string) error {
	if strings.HasPrefix(key, tree+"blobs/sha256/") && path.Base(key) == "data" && path.Base(path.Dir(key)) != strings.TrimPrefix(sum, "sha256:") {
		return errors.New("source blob digest mismatch")
	}
	return nil
}

func objectDigest(ctx context.Context, dst destination, key string) (string, error) {
	obj, err := dst.get(ctx, key)
	if err != nil {
		return "", err
	}
	defer obj.Close()
	return digest(obj)
}
