package registrymigration

import (
	"context"
	"io"
	"os"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/kubetest"
)

func TestLiveArchiveSurvivesSlowConsumer(t *testing.T) {
	client, err := kube.NewFromConfig(kubetest.Config(t))
	require.NoError(t, err)
	namespace := kubetest.Namespace(t, client.Clientset)
	pods := client.Clientset.CoreV1().Pods(namespace)
	pod, err := pods.Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "source"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "registry", Image: bundle.RegistryImage,
			Command: []string{"sh", "-ec", `
cd /var/lib/registry
mkdir -p docker/registry/v2
dd if=/dev/urandom bs=1048576 count=32 of=docker/registry/v2/test
sha256sum docker/registry/v2/test | cut -d' ' -f1 >/tmp/checksum
sleep 240`},
		}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	var want string
	require.Eventually(t, func() bool {
		var err error
		want, err = client.ExecInPod(t.Context(), namespace, "", "registry", []string{"cat", "/tmp/checksum"})
		return err == nil && len(want) == 65
	}, time.Minute, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 130*time.Second)
	defer cancel()
	var files int
	var starts []int64
	err = streamArchive(ctx, func(blocks int64) (*archiveReader, error) {
		starts = append(starts, blocks)
		src := openArchive(ctx, client, namespace, pod.Name, blocks)
		if len(starts) == 1 {
			// Lose the API stream halfway through the third block.
			src.data = io.MultiReader(io.LimitReader(src.data, 2*archiveBlock+archiveBlock/2), iotest.ErrReader(os.ErrDeadlineExceeded))
		}
		return src, nil
	}, func(message string) error { t.Log(message); return nil }, func(archive io.Reader) error {
		return walkTree(archive, func(key string, r io.Reader, size int64) error {
			files++
			require.Equal(t, tree+"test", key)
			require.EqualValues(t, 32<<20, size)
			// Block longer than the WebSocket reader's 61-second pong deadline.
			t.Log("Pausing while the source has data to send")
			time.Sleep(70 * time.Second)
			got, err := digest(r)
			require.NoError(t, err)
			require.Equal(t, "sha256:"+want[:64], got)
			return nil
		})
	})
	require.NoError(t, err)
	require.Equal(t, 1, files)
	require.Equal(t, []int64{0, 2}, starts)
}
