package substrate

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/kubetest"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
)

const (
	registryRepo = "skali/contract/app"
	registryPath = "/v2/" + registryRepo + "/"
)

// Run the unmodified Distribution image in a disposable claim holder's
// namespace. This exercises the real S3 policy without changing the installer
// or admitting any extra namespaces to the store.
func runRegistryS3(t *testing.T, f *bucketLiveFixture) {
	ctx := t.Context()
	c := f.controller(nil)
	project, env := f.newEnvironment(t, c)
	bucket := driveLiveBucket(t, c, f.db, project, env, "registry")
	other := driveLiveBucket(t, c, f.db, project, env, "other")
	ns := kubernetes.NamespaceName(env.ID.String())
	// Exercise the registry policy on the disposable claim, leaving the other
	// bucket on the ordinary application policy.
	_, err := c.deps.Seaweed.EnsureBucketConfiguration(ctx, bucket.BucketName, seaweed.RegistryBucketPolicy(bucket.BucketName), nil)
	require.NoError(t, err)
	token := configureTestRegistry(t, f, ns, bucket.BucketName)
	web := &http.Client{
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(web.CloseIdleConnections)
	start := func(pod, backend string) registryReplica {
		return registryReplica{host: startRegistry(t, f, ns, pod, backend), token: token, web: web}
	}
	a, b := start("registry-a", "s3"), start("registry-b", "s3")
	t.Logf("Testing %s against %s", bundle.RegistryImage, seaweed.Image)
	opts := []remote.Option{
		remote.WithContext(ctx), remote.WithPageSize(1),
		remote.WithAuth(authn.FromConfig(authn.AuthConfig{RegistryToken: token})),
	}
	repoA, repoB := a.repo(t), b.repo(t)
	index := registryIndex(t)
	// Compute the shared layer digest before timing either backend. The
	// filesystem control is ephemeral, and timings are diagnostic only.
	_, err = index.Digest()
	require.NoError(t, err)
	measure := func(backend string, src, dst registryReplica) {
		t.Helper()
		started := time.Now()
		require.NoError(t, remote.WriteIndex(src.repo(t).Tag("multi"), index, opts...))
		elapsed := time.Since(started)
		started = time.Now()
		dst.checkIndex(t, index)
		t.Logf("%s 34 MiB shared layer, push %s, verify both platforms %s", backend, elapsed, time.Since(started))
	}
	measure("S3", a, b)
	checkRegistryBucket(t, f, ns, bucket.BucketName, other.BucketName)
	control := start("registry-control", "filesystem")
	measure("filesystem", control, control)

	bad := b
	bad.token = "invalid"
	bad.request(t, "GET", registryPath+"manifests/multi", nil, "", 401)

	first, err := random.Image(1024, 1)
	require.NoError(t, err)
	second, err := random.Image(2048, 1)
	require.NoError(t, err)
	var writes errgroup.Group
	writes.Go(func() error { return remote.Write(repoA.Tag("one"), first, opts...) })
	writes.Go(func() error { return remote.Write(repoB.Tag("two"), second, opts...) })
	require.NoError(t, writes.Wait())
	a.checkImage(t, "two", second)
	b.checkImage(t, "one", first)
	require.NoError(t, remote.Write(repoB.Tag("one"), second, opts...))
	a.checkImage(t, "one", second)
	tags, err := remote.List(repoA, opts...)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"multi", "one", "two"}, tags)
	digest, err := first.Digest()
	require.NoError(t, err)
	a.request(t, "DELETE", registryPath+"manifests/"+digest.String(), nil, "", 202)
	b.request(t, "GET", registryPath+"manifests/"+digest.String(), nil, "", 404)
	a.checkImage(t, "one", second)

	checkRegistryRecovery(t, f, ns, a, b, second)
	control.request(t, "GET", registryPath+"manifests/two", nil, "", 404)
}

// Read through the very same Secret mounted by the pods. Successful image
// pulls alone would not reveal a mistakenly privileged S3 identity.
func checkRegistryBucket(t *testing.T, f *bucketLiveFixture, ns, bucket, other string) {
	t.Helper()
	ctx := t.Context()
	secret, err := f.client.Clientset.CoreV1().Secrets(ns).Get(ctx, kubernetes.OutputSecretName("buckets", "registry"), metav1.GetOptions{})
	require.NoError(t, err)
	endpoint := kubetest.PortForward(t, f.config, Namespace, "app="+seaweed.AllInOneApp, seaweed.S3Port)
	client, err := minio.New(endpoint, &minio.Options{
		Transport: liveS3Transport(t), Region: seaweed.Region, BucketLookup: minio.BucketLookupPath,
		Creds: credentials.NewStaticV4(string(secret.Data["access_key"]), string(secret.Data["secret_key"]), ""),
	})
	require.NoError(t, err)
	var size int64
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true, MaxKeys: 3}) {
		require.NoError(t, object.Err)
		require.NotContains(t, object.Key, "/_uploads/")
		size += object.Size
	}
	require.Greater(t, size, int64(32<<20))
	require.Less(t, size, int64(36<<20), "the two platforms should share a single copy of the large layer")
	// Distribution sets this header even for ordinary object writes. Verify
	// the exception is limited to private ACLs on the registry's own objects.
	put := func(target, acl string) error {
		_, err := client.PutObject(ctx, target, "probe", strings.NewReader("probe"), 5,
			minio.PutObjectOptions{UserMetadata: map[string]string{"X-Amz-Acl": acl}})
		return err
	}
	require.NoError(t, put(bucket, "private"))
	require.NoError(t, client.RemoveObject(ctx, bucket, "probe", minio.RemoveObjectOptions{}))
	err = put(bucket, "public-read")
	require.Equal(t, "AccessDenied", minio.ToErrorResponse(err).Code, "public ACL: %v", err)
	err = put(other, "private")
	require.Equal(t, "AccessDenied", minio.ToErrorResponse(err).Code, "cross-bucket write: %v", err)
}

func configureTestRegistry(t *testing.T, f *bucketLiveFixture, ns, bucket string) string {
	t.Helper()
	ctx := t.Context()
	key, cert, err := registrytoken.GenerateSigningKeypair()
	require.NoError(t, err)
	signer, err := registrytoken.LoadSigner(key)
	require.NoError(t, err)
	jwks, err := registrytoken.TrustedKeySet(cert)
	require.NoError(t, err)
	s3 := fmt.Sprintf(`  s3:
    region: %s
    regionendpoint: %s
    forcepathstyle: true
    secure: false
    bucket: %s`, seaweed.Region, InternalBucketEndpoint(), bucket)
	for backend, storage := range map[string]string{
		"s3":         s3,
		"filesystem": "  filesystem:\n    rootdirectory: /var/lib/registry",
	} {
		config := fmt.Sprintf(`version: 0.1
storage:
%s
  redirect:
    disable: true
  delete:
    enabled: true
http:
  addr: :5000
  secret: %q
  relativeurls: true
auth:
  token:
    realm: https://registry.invalid/token
    service: %s
    issuer: %s
    rootcertbundle: /etc/distribution/cert.pem
    jwks: /etc/distribution/jwks.json
`, storage, rand.Text(), registrytoken.Service, registrytoken.Issuer)
		_, err = f.client.Clientset.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "registry-" + backend},
			Data:       map[string][]byte{"config.yml": []byte(config), "cert.pem": cert, "jwks.json": jwks},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	token, err := signer.Mint(registrytoken.Service, "test", []registrytoken.Access{
		{Type: "repository", Name: registryRepo, Actions: []string{"pull", "push", "delete"}},
	}, time.Now(), registrytoken.TokenTTL)
	require.NoError(t, err)
	return token
}

func checkRegistryRecovery(t *testing.T, f *bucketLiveFixture, ns string, a, b registryReplica, second v1.Image) {
	t.Helper()
	ctx := t.Context()
	// An acknowledged PATCH can continue on a different pod using only the
	// upload URL. Leave a second PATCH open while the first pod disappears.
	data := make([]byte, 12<<20)
	_, err := rand.Read(data)
	require.NoError(t, err)
	const offset = 11 << 20
	location := a.beginUpload(t)
	headers, _ := a.request(t, "PATCH", location, data[:offset], "", 202)
	require.Equal(t, fmt.Sprintf("0-%d", offset-1), headers.Get("Range"))
	resumed := headers.Get("Location")
	require.NotEmpty(t, resumed)

	retry := bytes.Clone(data)
	retry[0] ^= 1
	interrupted := a.beginUpload(t)
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, "PATCH", "http://"+a.host+interrupted, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = int64(len(data))
	failed := make(chan error, 1)
	go func() {
		resp, err := a.web.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		failed <- err
	}()
	_, err = writer.Write(retry[:1<<20])
	require.NoError(t, err)
	require.NoError(t, f.client.Clientset.CoreV1().Pods(ns).Delete(ctx, "registry-a", metav1.DeleteOptions{GracePeriodSeconds: new(int64(1))}))
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	require.NoError(t, waitLivePods(wait, f.client, ns, "app=registry-a"))
	writer.Close()
	require.Error(t, <-failed)
	digestPath := registryPath + "blobs/" + contentDigest(data)
	b.request(t, "HEAD", digestPath, nil, "", 404)
	b.finishUpload(t, resumed, data[offset:], data)
	replacement := registryReplica{startRegistry(t, f, ns, "registry-replacement", "s3"), b.token, b.web}
	_, part := replacement.request(t, "GET", digestPath, nil, fmt.Sprintf("bytes=%d-%d", offset-8, offset+7), 206)
	require.Equal(t, data[offset-8:offset+8], part)
	_, full := replacement.request(t, "GET", digestPath, nil, "", 200)
	require.Equal(t, contentDigest(data), contentDigest(full))
	replacement.checkImage(t, "two", second)
	// Restart the interrupted transfer from scratch with a distinct digest.
	b.request(t, "HEAD", registryPath+"blobs/"+contentDigest(retry), nil, "", 404)
	b.finishUpload(t, b.beginUpload(t), retry, retry)
	_, got := replacement.request(t, "GET", registryPath+"blobs/"+contentDigest(retry), nil, "", 200)
	require.Equal(t, contentDigest(retry), contentDigest(got))
}

func (r registryReplica) beginUpload(t *testing.T) string {
	t.Helper()
	hdr, _ := r.request(t, "POST", registryPath+"blobs/uploads/", nil, "", 202)
	require.NotEmpty(t, hdr.Get("Location"))
	return hdr.Get("Location")
}

func (r registryReplica) finishUpload(t *testing.T, location string, chunk, full []byte) {
	t.Helper()
	u, err := url.Parse(location)
	require.NoError(t, err)
	q := u.Query()
	q.Set("digest", contentDigest(full))
	u.RawQuery = q.Encode()
	r.request(t, "PUT", u.RequestURI(), chunk, "", 201)
}

func startRegistry(t *testing.T, f *bucketLiveFixture, ns, pod, backend string) string {
	t.Helper()
	credential := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: kubernetes.OutputSecretName("buckets", "registry")}, Key: key,
		}}}
	}
	env := []corev1.EnvVar{{Name: "OTEL_TRACES_EXPORTER", Value: "none"}}
	if backend == "s3" {
		env = append(env, credential("REGISTRY_STORAGE_S3_ACCESSKEY", "access_key"), credential("REGISTRY_STORAGE_S3_SECRETKEY", "secret_key"))
	}
	_, err := f.client.Clientset.CoreV1().Pods(ns).Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: pod, Labels: map[string]string{"app": pod}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "registry", Image: bundle.RegistryImage,
				Env:            env,
				ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(5000)}}, PeriodSeconds: 1},
				VolumeMounts:   []corev1.VolumeMount{{Name: "config", MountPath: "/etc/distribution", ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "registry-" + backend}}}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	endpoint := kubetest.PortForward(t, f.config, ns, "app="+pod, 5000)
	require.Equal(t, http.StatusUnauthorized, status(t, &http.Client{Timeout: 10 * time.Second}, "GET", "http://"+endpoint+"/v2/", nil, nil))
	return endpoint
}

// Give each pod its own loopback address. Never follow redirects. An S3 URL
// returned to the caller would be unusable outside the cluster.
type registryReplica struct {
	host, token string
	web         *http.Client
}

func (r registryReplica) repo(t *testing.T) name.Repository {
	t.Helper()
	repo, err := name.NewRepository(r.host+"/"+registryRepo, name.Insecure)
	require.NoError(t, err)
	return repo
}

func (r registryReplica) request(t *testing.T, method, path string, body []byte, byteRange string, want int) (http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+r.host+path, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Accept", strings.Join([]string{string(types.DockerManifestList), string(types.OCIImageIndex), string(types.DockerManifestSchema2), string(types.OCIManifestSchema1)}, ", "))
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := r.web.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, "%s %s: %.512s", method, req.URL.Path, data)
	return resp.Header, data
}

func (r registryReplica) checkImage(t *testing.T, ref string, expected v1.Image) {
	t.Helper()
	digest, err := expected.Digest()
	require.NoError(t, err)
	_, raw := r.request(t, "GET", registryPath+"manifests/"+ref, nil, "", 200)
	require.Equal(t, digest.String(), contentDigest(raw))
	var manifest v1.Manifest
	require.NoError(t, json.Unmarshal(raw, &manifest))
	for _, blob := range append(manifest.Layers, manifest.Config) {
		_, data := r.request(t, "GET", registryPath+"blobs/"+blob.Digest.String(), nil, "", 200)
		require.Equal(t, blob.Size, int64(len(data)))
		require.Equal(t, blob.Digest.String(), contentDigest(data))
	}
}

func contentDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func registryIndex(t *testing.T) v1.ImageIndex {
	t.Helper()
	// Incompressible data forces the S3 driver's >32 MiB multipart copy path.
	base, err := random.Image(34<<20, 1)
	require.NoError(t, err)
	manifest, err := base.Manifest()
	require.NoError(t, err)
	require.Greater(t, manifest.Layers[0].Size, int64(32<<20))
	var index v1.ImageIndex = empty.Index
	for _, arch := range []string{"amd64", "arm64"} {
		cfg, err := base.ConfigFile()
		require.NoError(t, err)
		cfg.OS, cfg.Architecture = "linux", arch
		img, err := mutate.ConfigFile(base, cfg)
		require.NoError(t, err)
		index = mutate.AppendManifests(index, mutate.IndexAddendum{
			Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
		})
	}
	return index
}

func (r registryReplica) checkIndex(t *testing.T, index v1.ImageIndex) {
	t.Helper()
	digest, err := index.Digest()
	require.NoError(t, err)
	for _, ref := range []string{"multi", digest.String()} {
		_, raw := r.request(t, "GET", registryPath+"manifests/"+ref, nil, "", 200)
		require.Equal(t, digest.String(), contentDigest(raw))
	}
	manifest, err := index.IndexManifest()
	require.NoError(t, err)
	for _, desc := range manifest.Manifests {
		img, err := index.Image(desc.Digest)
		require.NoError(t, err)
		r.checkImage(t, desc.Digest.String(), img)
	}
}
