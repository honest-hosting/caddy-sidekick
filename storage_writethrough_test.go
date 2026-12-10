package sidekick

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func htmlMeta(path string) *Metadata {
	return &Metadata{
		StateCode: 200,
		Header:    [][]string{{"Content-Type", "text/html; charset=UTF-8"}},
		Path:      path,
	}
}

func newWriteThroughStorage(t *testing.T, dir string, memCount int) *Storage {
	t.Helper()
	s := NewStorage(dir, 3600, 4*1024*1024, 64*1024*1024, memCount, 100*1024*1024, 1024*1024*1024, 100000, zap.NewNop())
	s.SetWriteThrough(true, 4)
	s.WaitForAsyncOps()
	return s
}

// An entry evicted from memory must still be served from disk, then promoted.
func TestConcurrentWriteThrough_SurvivesMemoryEviction(t *testing.T) {
	dir := t.TempDir()
	s := newWriteThroughStorage(t, dir, 10)

	body := []byte("<html>" + strings.Repeat("page ", 400) + "</html>")
	for i := 0; i < 100; i++ {
		require.NoError(t, s.SetWithKey(fmt.Sprintf("key%03d", i), htmlMeta(fmt.Sprintf("/p/%d/", i)), body))
	}
	s.WaitForAsyncOps()

	assert.LessOrEqual(t, s.GetMemCache().Size(), 10, "memory tier is bounded")
	for i := 0; i < 100; i++ {
		data, md, err := s.Get(fmt.Sprintf("key%03d", i))
		require.NoError(t, err, "key %d must survive memory eviction", i)
		assert.Equal(t, body, data)
		assert.Empty(t, md.HeaderValue("X-Compression-Type"), "storage marker must not reach callers after promotion")
	}

	// The last read was promoted back into memory.
	_, ok := s.GetMemCache().Peek("key099")
	assert.True(t, ok, "a disk hit is promoted into memory")
}

// Entries persist across a new Storage on the same directory (a reload/restart).
func TestWriteThrough_SurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s := newWriteThroughStorage(t, dir, 1000)
	body := []byte("<html>restart</html>")
	require.NoError(t, s.SetWithKey("restartkey", htmlMeta("/r/"), body))
	s.WaitForAsyncOps()

	s2 := newWriteThroughStorage(t, dir, 1000)
	data, _, err := s2.Get("restartkey")
	require.NoError(t, err)
	assert.Equal(t, body, data)
}

// A purge between the store and the background persist must win.
func TestConcurrentWriteThrough_PurgeIsNotResurrected(t *testing.T) {
	dir := t.TempDir()
	s := newWriteThroughStorage(t, dir, 1000)

	// Hold the persist slots so the background write cannot run yet.
	for i := 0; i < cap(s.persistSem); i++ {
		s.persistSem <- struct{}{}
	}
	require.NoError(t, s.SetWithKey("purged", htmlMeta("/gone/"), []byte("<html>old</html>")))
	require.NoError(t, s.Purge("purged"))
	for i := 0; i < cap(s.persistSem); i++ {
		<-s.persistSem
	}
	s.WaitForAsyncOps()

	_, _, err := s.Get("purged")
	assert.ErrorIs(t, err, ErrCacheNotFound)
	_, statErr := os.Stat(filepath.Join(dir, "purged"))
	assert.True(t, os.IsNotExist(statErr), "purged entry must not be written to disk afterwards")
}

// Flush empties both tiers, invalidates pending persists, and removes the old tree.
func TestConcurrentWriteThrough_FlushIsCompleteAndFast(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	s := newWriteThroughStorage(t, dir, 1000)
	for i := 0; i < 500; i++ {
		require.NoError(t, s.SetWithKey(fmt.Sprintf("f%03d", i), htmlMeta("/f/"), []byte("<html>f</html>")))
	}
	s.WaitForAsyncOps()

	// One more store whose persist is pending when the flush happens.
	for i := 0; i < cap(s.persistSem); i++ {
		s.persistSem <- struct{}{}
	}
	require.NoError(t, s.SetWithKey("late", htmlMeta("/late/"), []byte("<html>late</html>")))

	start := time.Now()
	require.NoError(t, s.Flush())
	assert.Less(t, time.Since(start), 100*time.Millisecond, "flush must not delete entries inline")
	for i := 0; i < cap(s.persistSem); i++ {
		<-s.persistSem
	}
	s.WaitForAsyncOps()

	for _, k := range []string{"f000", "f499", "late"} {
		_, _, err := s.Get(k)
		assert.ErrorIs(t, err, ErrCacheNotFound, k)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "cache directory is empty after flush")
	trash, _ := filepath.Glob(dir + flushTrashSuffix + "*")
	assert.Empty(t, trash, "flushed tree is removed in the background")
}

// Legacy mode (write-through off) keeps small entries memory-only.
func TestWriteThrough_DisabledKeepsLegacyLayout(t *testing.T) {
	dir := t.TempDir()
	s := NewStorage(dir, 3600, 4*1024*1024, 64*1024*1024, 1000, 100*1024*1024, 1024*1024*1024, 100000, zap.NewNop())
	s.WaitForAsyncOps()
	require.NoError(t, s.SetWithKey("legacy", htmlMeta("/l/"), []byte("<html>l</html>")))
	s.WaitForAsyncOps()
	_, statErr := os.Stat(filepath.Join(dir, "legacy"))
	assert.True(t, os.IsNotExist(statErr))
}
