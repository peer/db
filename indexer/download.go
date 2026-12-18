// Package indexer provides utilities for downloading and indexing web content.
package indexer

import (
	"context"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/field-eng-powertools/notify"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/rs/zerolog"
	"gitlab.com/tozd/go/errors"
	"gitlab.com/tozd/go/x"
	"golang.org/x/sync/errgroup"
)

type downloadingReader struct {
	Path      string
	URL       string
	Header    http.Header
	WriteFile *os.File
	ReadFile  *os.File

	read       int64
	size       int64
	downloaded *notify.Var[int64]
	ctx        context.Context //nolint:containedctx
	g          *errgroup.Group
	cancel     context.CancelFunc
	ticker     *x.Ticker
}

func (r *downloadingReader) Read(p []byte) (int, error) {
	downloaded, updated := r.downloaded.Get()
	for {
		if r.size == downloaded {
			// Once the file is fully downloaded, we can just call Read on the underlying file.
			return r.ReadFile.Read(p) //nolint:wrapcheck
		}

		if r.read < downloaded {
			// There should be something to read.
			nr, err := r.ReadFile.Read(p)
			r.read += int64(nr)
			if err == io.EOF {
				if nr > 0 {
					return nr, nil
				}
				// See: https://github.com/golang/go/issues/39155
				return nr, err //nolint:wrapcheck
			}
			return nr, errors.WithStack(err)
		}

		// We wait for more data to be downloaded.
		select {
		case <-updated:
			downloaded, updated = r.downloaded.Get()
		case <-r.ctx.Done():
			err := r.ctx.Err()
			if err == io.EOF { //nolint:errorlint
				// See: https://github.com/golang/go/issues/39155
				return 0, err //nolint:wrapcheck
			}
			return 0, errors.WithStack(err)
		}
	}
}

func (r *downloadingReader) Close() error {
	defer func() {
		if r.WriteFile != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
		}
		if r.ReadFile != nil {
			r.ReadFile.Close() //nolint:errcheck,gosec
		}
		if r.ticker != nil {
			r.ticker.Stop()
		}
	}()
	if r.g != nil {
		r.cancel()
		return r.g.Wait() //nolint:wrapcheck
	}
	return nil
}

func (r *downloadingReader) Start(ctx context.Context, httpClient *http.Client, logger zerolog.Logger) (int64, errors.E) {
	ctx, r.cancel = context.WithCancel(ctx)
	r.g, r.ctx = errgroup.WithContext(ctx)

	var httpResponseReader io.ReadCloser

	retryableClient := x.RetryableClient(httpClient)
	if retryableClient != nil {
		req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
		if err != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errors.WithStack(err)
		}

		// We have to disable compression so that we can obtain Content-Length header which Go otherwise removes on compressed responses.
		req.Header.Set("Accept-Encoding", "identity")

		maps.Copy(req.Header, r.Header)

		resp, errE := x.NewRetryableResponse(retryableClient, req)
		if errE != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errE
		}

		r.size = resp.Size()

		httpResponseReader = resp
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
		if err != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errors.WithStack(err)
		}

		// We have to disable compression so that we can obtain Content-Length header which Go otherwise removes on compressed responses.
		req.Header.Set("Accept-Encoding", "identity")

		maps.Copy(req.Header, r.Header)

		resp, err := httpClient.Do(req)
		if err != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errors.WithStack(err)
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()   //nolint:errcheck,gosec
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errors.WithDetails(
				x.ErrResponseBadStatus,
				"status", resp.Status,
				"body", strings.TrimSpace(string(body)),
			)
		}

		var errE errors.E
		r.size, errE = x.ResponseSize(resp)
		if errE != nil {
			r.WriteFile.Close() //nolint:errcheck,gosec
			r.ReadFile.Close()  //nolint:errcheck,gosec
			_ = os.Remove(r.Path)
			return 0, errE
		}

		httpResponseReader = resp.Body
	}

	countingReader := &x.CountingReader{Reader: httpResponseReader}
	r.ticker = x.NewTicker(ctx, countingReader, x.NewCounter(r.size), ProgressPrintRate)
	go func() {
		for p := range r.ticker.C {
			logger.Info().
				Int64("count", p.Count).
				Int64("total", r.size).
				// We format it ourselves. See: https://github.com/rs/zerolog/issues/709
				Str("eta", p.Remaining().Truncate(time.Second).String()).
				Float64("%", p.Percent()).
				Str("url", r.URL).
				Msg("downloading")
		}
	}()

	r.g.Go(func() error {
		defer func() {
			info, err := os.Stat(r.Path)
			if err != nil || r.size != info.Size() {
				// Incomplete file. Delete.
				_ = os.Remove(r.Path)
			}
		}()
		defer r.WriteFile.Close() //nolint:errcheck
		defer r.ticker.Stop()
		defer httpResponseReader.Close() //nolint:errcheck

		var written int64
		var errE errors.E
		buf := make([]byte, 32*1024) //nolint:mnd

		// We do not wait for the end of the response body once all r.size bytes are written. The reader returns
		// all content at that point and can be closed before the end arrives (with HTTP/2, the end of the response
		// can arrive separately from the content), which cancels ctx.
		for written != r.size {
			if ctx.Err() != nil {
				errE = errors.WithStack(ctx.Err())
				break
			}

			nr, er := countingReader.Read(buf)
			if nr > 0 {
				nw, ew := r.WriteFile.Write(buf[0:nr])
				if nw < 0 || nr < nw {
					nw = 0
					if ew == nil {
						ew = errors.New("invalid write result")
					}
				}
				written += int64(nw)
				r.downloaded.Set(written)
				if ew != nil {
					errE = errors.WithStack(ew)
					break
				}
				if nr != nw {
					errE = errors.New("short write")
					break
				}
			}
			if er != nil {
				if !errors.Is(er, io.EOF) {
					errE = errors.WithStack(er)
				}
				break
			}
		}

		if errE != nil {
			logger.Error().Str("url", r.URL).
				Err(errE).
				Msg("error downloading")
			return errE
		}

		logger.Info().Str("url", r.URL).
			Int64("count", written).
			Int64("total", r.size).
			Msg("downloading done")

		return nil
	})

	return r.size, nil
}

// cachePath returns the path of the file in cacheDir under which the download from URL u is cached.
// When u is a path to an existing local file, it returns u itself and local set to true.
// It returns an error when u is neither a path to an existing local file nor an absolute URL.
func cachePath(cacheDir, u string) (string, bool, errors.E) {
	if cacheDir == "" {
		return "", false, errors.New("cache directory not provided")
	}
	_, statErr := os.Stat(u)
	if statErr == nil {
		return u, true, nil
	}
	parsedURL, err := url.Parse(u)
	if err != nil {
		errE := errors.WithStack(err)
		errors.Details(errE)["url"] = u
		return "", false, errE
	}
	if parsedURL.Scheme == "" || parsedURL.Host == "" {
		errE := errors.Wrap(statErr, "neither a local file nor a URL")
		errors.Details(errE)["url"] = u
		return "", false, errE
	}
	p := path.Join(parsedURL.Host, parsedURL.Path, parsedURL.RawQuery)
	return filepath.Join(cacheDir, x.SafeFilename(p)), false, nil
}

// CachedDownload downloads the file from the URL to the cache directory and returns a reader for
// the cached file. When url is a path to an existing local file, it returns a reader for that file.
// It returns an error when url is neither a path to an existing local file nor an absolute URL.
//
// The returned reader can be read from while download is in progress and the file is being written.
//
// It should be used only once at a time for a given URL, otherwise the file might be incomplete.
func CachedDownload(ctx context.Context, httpClient *http.Client, logger zerolog.Logger, cacheDir, url string, header http.Header) (io.ReadCloser, int64, errors.E) {
	// If url points to a local file, cachedPath is set to url.
	cachedPath, local, errE := cachePath(cacheDir, url)
	if errE != nil {
		return nil, 0, errE
	}
	if !local {
		_ = os.MkdirAll(cacheDir, 0o755) //nolint:mnd,gosec
	}

	// Then try to create the cached file.
	cachedWriteFile, err := os.OpenFile(cachedPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:mnd,gosec
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// The simple code path: the cached file already exists.
			// We open it for reading and return it. We do not attempt to resume downloading
			// because we assume that the file has already been fully downloaded. We are using
			// x.NewRetryableResponse to make sure that downloading is transparently retried and we
			// attempt to delete the file if it has not been downloaded fully for any reason.
			// TODO: But it might be that the file exists because it is being downloaded in parallel so this would return incomplete file.
			cachedReadFile, err := os.Open(cachedPath) //nolint:gosec
			if err != nil {
				return nil, 0, errors.WithStack(err)
			}

			// Determining the size of the cached file.
			cachedSize, err := cachedReadFile.Seek(0, io.SeekEnd)
			if err != nil {
				return nil, 0, errors.WithStack(err)
			}
			_, err = cachedReadFile.Seek(0, io.SeekStart)
			if err != nil {
				return nil, 0, errors.WithStack(err)
			}

			logger.Info().Str("url", url).
				Int64("total", cachedSize).
				Msg("using cached file")

			return cachedReadFile, cachedSize, nil
		}

		return nil, 0, errors.WithStack(err)
	}

	cachedReadFile, err := os.Open(cachedPath) //nolint:gosec
	if err != nil {
		cachedWriteFile.Close() //nolint:errcheck,gosec
		_ = os.Remove(cachedPath)
		return nil, 0, errors.WithStack(err)
	}

	reader := &downloadingReader{
		Path:       cachedPath,
		URL:        url,
		Header:     header,
		WriteFile:  cachedWriteFile,
		ReadFile:   cachedReadFile,
		read:       0,
		size:       0,
		downloaded: notify.VarOf[int64](0),
		ctx:        nil,
		g:          nil,
		cancel:     nil,
		ticker:     nil,
	}

	size, errE := reader.Start(ctx, httpClient, logger)
	if errE != nil {
		return nil, 0, errE
	}

	return reader, size, nil
}

// RemoveCachedDownload removes the file CachedDownload cached for the URL, so that the next CachedDownload
// for the URL downloads it again. Use it when the cached content is invalid.
//
// It does nothing when there is no cached file for the URL, or when url is a path to an existing local file,
// which CachedDownload reads directly. All readers CachedDownload returned for the URL must be closed before
// calling it.
func RemoveCachedDownload(cacheDir, url string) errors.E {
	cachedPath, local, errE := cachePath(cacheDir, url)
	if errE != nil {
		return errE
	}
	if local {
		return nil
	}

	err := os.Remove(cachedPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errE := errors.WithStack(err)
		errors.Details(errE)["path"] = cachedPath
		return errE
	}

	return nil
}
