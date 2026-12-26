package registrymigration

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestArchiveReaderRequestsOnlyConsumedBlocks(t *testing.T) {
	for _, tail := range []int{0, 512, archiveBlock - 512} {
		payload := bytes.Repeat([]byte{0xab}, archiveBlock+tail)
		var requests bytes.Buffer
		r := &archiveReader{requests: &requests, data: io.MultiReader(bytes.NewReader(payload), bytes.NewBufferString(archiveEnd))}
		first := make([]byte, archiveBlock)
		_, err := io.ReadFull(r, first)
		require.NoError(t, err)
		require.Equal(t, "next\n", requests.String())
		require.Equal(t, payload[:archiveBlock], first)
		rest, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Len(t, rest, tail)
		require.True(t, bytes.Equal(payload[archiveBlock:], rest))
		require.Equal(t, "next\nnext\n", requests.String())
	}
}

func TestArchiveReaderRejectsIncompleteStream(t *testing.T) {
	for _, s := range []string{"", string(make([]byte, 512)), "x" + archiveEnd} {
		r := &archiveReader{requests: io.Discard, data: bytes.NewBufferString(s)}
		_, err := io.Copy(io.Discard, r)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	}
	failure := errors.New("remote tar failed")
	r := &archiveReader{requests: io.Discard, data: io.MultiReader(bytes.NewBufferString(archiveEnd), iotest.ErrReader(failure))}
	_, err := io.Copy(io.Discard, r)
	require.ErrorIs(t, err, failure)
}
