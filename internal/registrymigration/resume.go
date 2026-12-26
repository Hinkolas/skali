package registrymigration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

type openSource func(blocks int64) (*archiveReader, error)

// Reconnect below the tar reader so that the current file, multipart
// upload, source hash and capacity accounting all keep their positions.
type resumableArchive struct {
	ctx        context.Context
	open       openSource
	report     func(string) error
	source     *archiveReader
	prefix     hash.Hash
	offset     int64
	reconnects int
	failure    error
}

func streamArchive(ctx context.Context, open openSource, report func(string) error, consume func(io.Reader) error) error {
	src, err := open(0)
	if err != nil {
		return err
	}
	r := &resumableArchive{ctx: ctx, open: open, report: report, source: src, prefix: sha256.New()}
	defer r.close()
	if err := consume(r); err != nil {
		return err
	}
	return r.failure
}

func (r *resumableArchive) close() {
	if r.source != nil {
		r.source.close()
		r.source = nil
	}
}

func (r *resumableArchive) Read(p []byte) (int, error) {
	// Never expose a failed block on a subsequent read by an upload SDK.
	if r.failure != nil {
		return 0, r.failure
	}
	n, err := r.read(p)
	if err != nil && err != io.EOF {
		r.failure = err
	}
	return n, err
}

func (r *resumableArchive) read(p []byte) (int, error) {
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := r.source.Read(p)
		if n > 0 {
			r.prefix.Write(p[:n])
			r.offset += int64(n)
		}
		if n > 0 || err == nil || err == io.EOF || !sourceInterrupted(err) {
			return n, err
		}
		if err := r.reconnect(err); err != nil {
			return 0, err
		}
	}
}

func sourceInterrupted(err error) bool {
	var ne net.Error
	var ws *websocket.CloseError
	return errors.As(err, &ne) && ne.Timeout() ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.As(err, &ws) && (ws.Code == websocket.CloseAbnormalClosure || ws.Code == websocket.CloseGoingAway)
}

func (r *resumableArchive) reconnect(cause error) error {
	// A failed block was never exposed by archiveReader. Discard its
	// partial buffer and request it again only after proving the prefix.
	r.close()
	if r.offset%archiveBlock != 0 {
		return fmt.Errorf("registry stream interrupted between checkpoints: %w", cause)
	}
	const limit = 5
	for r.reconnects < limit {
		r.reconnects++
		select {
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-time.After(time.Second << (r.reconnects - 1)):
		}
		cause = r.tryReconnect(limit)
		if cause == nil {
			return nil
		}
		r.close()
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if !sourceInterrupted(cause) {
			return cause
		}
	}
	return fmt.Errorf("registry source reconnect limit reached: %w", cause)
}

func (r *resumableArchive) tryReconnect(limit int) error {
	if err := r.report(fmt.Sprintf("Registry source interrupted. Reconnecting and checking %d MiB of the archive (attempt %d of %d). Writes remain paused.", r.offset>>20, r.reconnects, limit)); err != nil {
		return err
	}
	src, err := r.open(r.offset / archiveBlock)
	if err != nil {
		return err
	}
	r.source = src
	if r.offset > 0 {
		var proof [sha256.Size * 2]byte
		if _, err := io.ReadFull(src.data, proof[:]); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("verify registry archive prefix: %w", err)
		}
		if string(proof[:]) != hex.EncodeToString(r.prefix.Sum(nil)) {
			return errors.New("registry source archive changed while reconnecting")
		}
	}
	// Recheck the release claim after the potentially long prefix read.
	return r.report(fmt.Sprintf("Registry source reconnected. Resuming at %d MiB of the archive. Writes remain paused.", r.offset>>20))
}
