package registrymigration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/Hinkolas/skali/internal/kube"
)

// A slow S3 operation must not block client-go's WebSocket reader. It
// processes heartbeats on the same goroutine that delivers stdout. Pull
// one block at a time and always drain the whole block before handing
// any of it to the migration. Never spool layers to a controller disk.
const archiveBlock = 4 << 20

// tar output is a multiple of 512 bytes. A short trailer fits in the
// final partial block, or in a new block for an exact multiple. Never
// accept a lost stream at a tar entry boundary as a complete inventory.
const archiveEnd = "SKALI-ARCHIVE-END"

// The pinned registry image uses BusyBox. fd 3 receives requests, fd 4
// sends binary data. Only dd's record counts go into the shell variable.
// fullblock coalesces short pipe reads. A partial or empty block is EOF.
// pipefail preserves tar errors even after dd sees a clean end of input.
const archiveScript = `
set -eo pipefail
exec 3<&0 4>&1
tar -C /var/lib/registry -cf - . </dev/null | (
    if [ "$3" -gt 0 ]; then
        prefix=$(dd bs="$1" count="$3" iflag=fullblock status=none | sha256sum)
        printf '%.64s' "$prefix"
    fi
    while read -r -t 600 request <&3; do
        [ "$request" = next ] || exit 1
        stats=$(dd bs="$1" count=1 iflag=fullblock status=noxfer 2>&1 >&4)
        case "$stats" in
            "1+0 records in"*) ;;
            "0+1 records in"*|"0+0 records in"*) exit 0 ;;
            *) echo "Unexpected registry block status" >&2; exit 1 ;;
        esac
    done
    exit 1
)
printf %s "$2"
`

// On reconnect, hash the exact prefix of this same tar pipeline inside
// the read-only pod. Only its digest crosses the API before the next block.
func openArchive(ctx context.Context, client *kube.Client, namespace, pod string, blocks int64) *archiveReader {
	ctx, cancel := context.WithCancel(ctx)
	stdin, requests := io.Pipe()
	stdout, data := io.Pipe()
	go func() {
		cmd := []string{"sh", "-c", archiveScript, "registry-archive", strconv.Itoa(archiveBlock), archiveEnd, strconv.FormatInt(blocks, 10)}
		err := client.ExecStream(ctx, namespace, pod, "registry", cmd, kube.ExecStreamOptions{
			Stdin: stdin, Stdout: data, Stderr: io.Discard,
		})
		if err != nil {
			stdin.CloseWithError(err)
		} else {
			// Give client-go's stdin copier a clean EOF on normal exit.
			requests.Close()
		}
		data.CloseWithError(err)
	}()
	return &archiveReader{requests: requests, data: stdout, close: func() {
		cancel()
		requests.Close()
		stdout.Close()
	}}
}

type archiveReader struct {
	close    func()
	requests io.Writer
	data     io.Reader
	block    bytes.Buffer
	done     bool
}

func (r *archiveReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.block.Len() == 0 && !r.done {
		if _, err := io.WriteString(r.requests, "next\n"); err != nil {
			return 0, fmt.Errorf("request registry block: %w", err)
		}
		r.block.Reset()
		r.block.Grow(archiveBlock + bytes.MinRead)
		_, err := io.CopyN(&r.block, r.data, archiveBlock)
		if err == io.EOF {
			n := r.block.Len() - len(archiveEnd)
			if n < 0 || n%512 != 0 || !bytes.HasSuffix(r.block.Bytes(), []byte(archiveEnd)) {
				return 0, fmt.Errorf("incomplete registry archive: %w", io.ErrUnexpectedEOF)
			}
			r.block.Truncate(n)
			r.done = true
		} else if err != nil {
			return 0, fmt.Errorf("read registry block: %w", err)
		}
	}
	return r.block.Read(p)
}
