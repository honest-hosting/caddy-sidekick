package sidekick

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// holdPersists blocks every background write until the returned func is called.
func holdPersists(s *Storage) func() {
	for i := 0; i < cap(s.persistSem); i++ {
		s.persistSem <- struct{}{}
	}
	return func() {
		for i := 0; i < cap(s.persistSem); i++ {
			<-s.persistSem
		}
	}
}

// A queued newer store must win over an older copy already on disk.
func TestConcurrentWriteThrough_PendingShadowsOlderDisk(t *testing.T) {
	s := newWriteThroughStorage(t, t.TempDir(), 2)

	require.NoError(t, s.SetWithKey("k", htmlMeta("/k/"), []byte("<html>A</html>")))
	s.WaitForAsyncOps() // A is on disk

	release := holdPersists(s)
	require.NoError(t, s.SetWithKey("k", htmlMeta("/k/"), []byte("<html>B</html>")))
	// Evict B from memory while its persist is still queued.
	for i := 0; i < 5; i++ {
		require.NoError(t, s.SetWithKey(fmt.Sprintf("other%d", i), htmlMeta("/o/"), []byte("<html>o</html>")))
	}
	_, inMem := s.GetMemCache().Peek("k")
	require.False(t, inMem, "test setup: B must have left memory")

	data, _, err := s.Get("k")
	require.NoError(t, err)
	assert.Equal(t, "<html>B</html>", string(data), "the queued newer store must shadow the older disk copy")
	r, _, _, err := s.GetReader("k")
	require.NoError(t, err)
	streamed := new(bytes.Buffer)
	_, _ = streamed.ReadFrom(r)
	_ = r.Close()
	assert.Equal(t, "<html>B</html>", streamed.String())

	release()
	s.WaitForAsyncOps()
	data, _, err = s.Get("k")
	require.NoError(t, err)
	assert.Equal(t, "<html>B</html>", string(data))
}

// A disk-only replacement (too large for memory) must cancel the queued persist of
// the older, smaller version, which would otherwise overwrite it.
func TestConcurrentWriteThrough_DiskOnlyReplacementCancelsPending(t *testing.T) {
	dir := t.TempDir()
	s := NewStorage(dir, 3600, 64, 1024*1024, 1000, 10*1024*1024, 100*1024*1024, 1000, zap.NewNop())
	s.SetWriteThrough(true, 1)
	s.WaitForAsyncOps()

	release := holdPersists(s)
	require.NoError(t, s.SetWithKey("k", htmlMeta("/k/"), []byte("small")))
	large := bytes.Repeat([]byte("L"), 4096) // > memItemMaxSize (64): disk only
	require.NoError(t, s.SetWithKey("k", htmlMeta("/k/"), large))
	release()
	s.WaitForAsyncOps()

	data, _, err := s.Get("k")
	require.NoError(t, err)
	assert.Equal(t, large, data, "the older queued persist must not overwrite the newer disk entry")
}

// Path purges enumerate entries that left memory and are not on disk yet.
func TestConcurrentWriteThrough_PendingEntriesAreListedForPurge(t *testing.T) {
	s := newWriteThroughStorage(t, t.TempDir(), 1)
	release := holdPersists(s)
	require.NoError(t, s.SetWithKey("gone", htmlMeta("/purge-me/"), []byte("<html>x</html>")))
	require.NoError(t, s.SetWithKey("other", htmlMeta("/o/"), []byte("<html>o</html>"))) // evicts "gone"

	assert.Contains(t, s.List()["pending"], "gone")
	md := s.PendingMetadata("gone")
	require.NotNil(t, md)
	assert.Equal(t, "/purge-me/", md.Path)

	require.NoError(t, s.Purge("gone"))
	release()
	s.WaitForAsyncOps()
	_, _, err := s.Get("gone")
	assert.ErrorIs(t, err, ErrCacheNotFound, "purge must cancel the queued write")
}

// Admission is bounded by queued bytes; beyond it, stores stay memory-only.
func TestConcurrentWriteThrough_QueueIsBoundedByBytes(t *testing.T) {
	s := newWriteThroughStorage(t, t.TempDir(), 1000)
	s.maxPendingBytes = 10 * 1024
	release := holdPersists(s)

	body := bytes.Repeat([]byte("x"), 1024)
	for i := 0; i < 50; i++ {
		require.NoError(t, s.SetWithKey(fmt.Sprintf("q%d", i), htmlMeta("/q/"), body))
	}
	assert.LessOrEqual(t, s.pendingBytes.Load(), s.maxPendingBytes, "queued payload stays within the bound")
	assert.LessOrEqual(t, len(s.List()["pending"]), 10)

	release()
	s.WaitForAsyncOps()
	assert.Equal(t, int64(0), s.pendingBytes.Load(), "every admitted persist releases its bytes")
	for i := 0; i < 50; i++ {
		_, _, err := s.Get(fmt.Sprintf("q%d", i))
		assert.NoError(t, err, "dropped persists still serve from memory")
	}
}
