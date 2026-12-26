package registrymigration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func testStream(data io.Reader) *archiveReader {
	return &archiveReader{requests: io.Discard, data: data, close: func() {}}
}

func TestResumeDuringScanAndCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		payload := strings.Repeat("abcdefgh", archiveBlock/3)
		sum, err := digest(strings.NewReader(payload))
		require.NoError(t, err)
		key := tree + "blobs/sha256/" + sum[7:9] + "/" + sum[7:] + "/data"
		raw := archive(t, map[string]string{key: payload}).Bytes()
		dst := &memoryBucket{data: map[string][]byte{}}
		run := func(consume func(io.Reader) error) {
			var offsets []int64
			closed := 0
			err := streamArchive(ctx, func(blocks int64) (*archiveReader, error) {
				require.Equal(t, len(offsets), closed)
				offsets = append(offsets, blocks)
				pos := blocks * archiveBlock
				proof := fmt.Sprintf("%x", sha256.Sum256(raw[:pos]))
				var data io.Reader
				switch len(offsets) {
				case 1:
					data = io.MultiReader(bytes.NewReader(raw[:archiveBlock+12345]), iotest.ErrReader(fmt.Errorf("error reading from error stream: next reader: %w", os.ErrDeadlineExceeded)))
				case 2:
					data = io.MultiReader(strings.NewReader(proof[:20]), iotest.ErrReader(syscall.ECONNRESET))
				case 3:
					data = io.MultiReader(strings.NewReader(proof), bytes.NewReader(raw[pos:pos+archiveBlock+51]), iotest.ErrReader(io.ErrUnexpectedEOF))
				default:
					data = io.MultiReader(strings.NewReader(proof), bytes.NewReader(raw[pos:]), strings.NewReader(archiveEnd))
				}
				src := testStream(data)
				src.close = func() { closed++ }
				return src, nil
			}, func(string) error { return nil }, consume)
			require.NoError(t, err)
			require.Equal(t, []int64{0, 1, 1, 2}, offsets)
			require.Equal(t, len(offsets), closed)
		}
		run(func(r io.Reader) error {
			inv, err := copyTree(ctx, r, dst, nil, nil)
			require.NoError(t, err)
			require.EqualValues(t, len(payload), inv.bytes)
			require.Equal(t, sum, inv.hashes[key])
			return nil
		})
		require.Equal(t, 1, dst.puts)
		run(func(r io.Reader) error {
			plan, err := planRetry(ctx, r, dst, map[string]int64{key: int64(len(payload))}, nil)
			require.NoError(t, err)
			require.EqualValues(t, len(payload), plan.reuse[key])
			require.Zero(t, plan.remaining)
			return nil
		})
	})
}

func TestResumeRejectsChangedSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prefix := make([]byte, archiveBlock)
		opened := 0
		err := streamArchive(t.Context(), func(blocks int64) (*archiveReader, error) {
			opened++
			if blocks == 0 {
				return testStream(io.MultiReader(bytes.NewReader(prefix), iotest.ErrReader(os.ErrDeadlineExceeded))), nil
			}
			prefix[0]++
			return testStream(strings.NewReader(fmt.Sprintf("%x", sha256.Sum256(prefix)) + archiveEnd)), nil
		}, func(string) error { return nil }, func(r io.Reader) error {
			n, err := io.Copy(io.Discard, r)
			require.ErrorContains(t, err, "archive changed")
			require.EqualValues(t, archiveBlock, n)
			_, again := r.Read(make([]byte, 1))
			require.ErrorIs(t, again, err)
			return err
		})
		require.ErrorContains(t, err, "archive changed")
		require.Equal(t, 2, opened)
	})
}

func TestResumeStopsAtSafetyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   error
		stopAt int
		opens  int
		want   error
	}{
		{"remote tar error", errors.New("tar failed"), 0, 1, nil},
		{"lost claim", os.ErrDeadlineExceeded, 1, 1, context.Canceled},
		{"lost claim after reconnect", os.ErrDeadlineExceeded, 2, 2, context.Canceled},
		{"exhausted", os.ErrDeadlineExceeded, 0, 6, os.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opens, reports := 0, 0
				err := streamArchive(t.Context(), func(int64) (*archiveReader, error) {
					opens++
					return testStream(iotest.ErrReader(tc.fail)), nil
				}, func(string) error {
					reports++
					if reports == tc.stopAt {
						return context.Canceled
					}
					return nil
				}, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
				if tc.want == nil {
					require.ErrorIs(t, err, tc.fail)
				} else {
					require.ErrorIs(t, err, tc.want)
				}
				require.Equal(t, tc.opens, opens)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		calls := 0
		err := streamArchive(ctx, func(int64) (*archiveReader, error) {
			calls++
			return testStream(iotest.ErrReader(io.ErrClosedPipe)), nil
		}, func(string) error { return nil }, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, calls)
	})
}

func TestResumeRechecksSourceAfterAPIOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opens, reports := 0, 0
		replaced := errors.New("source claim was replaced")
		err := streamArchive(t.Context(), func(int64) (*archiveReader, error) {
			opens++
			switch opens {
			case 1:
				return testStream(iotest.ErrReader(os.ErrDeadlineExceeded)), nil
			case 2:
				return nil, apierrors.NewServiceUnavailable("apiserver not ready")
			default:
				return nil, replaced
			}
		}, func(string) error {
			reports++
			if reports == 1 {
				return os.ErrDeadlineExceeded
			}
			return nil
		}, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		require.ErrorIs(t, err, replaced)
		require.Equal(t, 3, opens)
		require.Equal(t, 3, reports)
	})
}
