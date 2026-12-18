package indexer_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/peerdb/peerdb/indexer"
)

const downloadBody = "downloaded content"

// newDownloadServer returns a server which responds with downloadBody and counts the requests it receives.
func newDownloadServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(downloadBody)))
		_, _ = w.Write([]byte(downloadBody))
	}))
	t.Cleanup(ts.Close)

	return ts, &requests
}

func download(t *testing.T, cacheDir, url string) string {
	t.Helper()

	logger := zerolog.New(zerolog.NewTestWriter(t))

	reader, _, errE := indexer.CachedDownload(t.Context(), cleanhttp.DefaultPooledClient(), logger, cacheDir, url, nil)
	require.NoError(t, errE, "% -+#.1v", errE)

	data, err := io.ReadAll(reader)
	require.NoError(t, err)

	// Close can return context.Canceled when it is called after all content has been read, but before
	// the download goroutine has observed the end of the response body.
	_ = reader.Close()

	return string(data)
}

func TestRemoveCachedDownload(t *testing.T) {
	t.Parallel()

	ts, requests := newDownloadServer(t)
	cacheDir := t.TempDir()
	url := ts.URL + "/file"

	assert.Equal(t, downloadBody, download(t, cacheDir, url))
	assert.Equal(t, int32(1), requests.Load())

	assert.Equal(t, downloadBody, download(t, cacheDir, url))
	assert.Equal(t, int32(1), requests.Load(), "second download must be served from the cache")

	errE := indexer.RemoveCachedDownload(cacheDir, url)
	require.NoError(t, errE, "% -+#.1v", errE)

	assert.Equal(t, downloadBody, download(t, cacheDir, url))
	assert.Equal(t, int32(2), requests.Load(), "download after removal must not be served from the cache")
}

func TestRemoveCachedDownloadNotCached(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")

	errE := indexer.RemoveCachedDownload(cacheDir, "https://example.com/file")
	require.NoError(t, errE, "% -+#.1v", errE)

	_, err := os.Stat(cacheDir)
	assert.ErrorIs(t, err, os.ErrNotExist, "cache directory must not be created")
}

func TestRemoveCachedDownloadLocalFile(t *testing.T) {
	t.Parallel()

	localPath := filepath.Join(t.TempDir(), "local")
	require.NoError(t, os.WriteFile(localPath, []byte(downloadBody), 0o600))

	errE := indexer.RemoveCachedDownload(t.TempDir(), localPath)
	require.NoError(t, errE, "% -+#.1v", errE)

	assert.FileExists(t, localPath)
}

func TestRemoveCachedDownloadWithoutCacheDir(t *testing.T) {
	t.Parallel()

	errE := indexer.RemoveCachedDownload("", "https://example.com/file")
	assert.EqualError(t, errE, "cache directory not provided")
}
