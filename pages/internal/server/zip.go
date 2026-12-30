package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"agent-platform/pages/internal/s3"
)

// zipParam on any path of a tailnet page downloads the whole page. Public
// shares ignore it: a zip would reveal files that nothing links to.
const zipParam = "__zip_download"

// maxZips bounds concurrent downloads: each holds a file listing and a
// compressor in memory, and reads up to 5000 objects.
const maxZips = 4

// errListingMoved means the page kept being republished while it was listed.
var errListingMoved = errors.New("page changed while it was being listed")

func (s *Server) serveZip(w http.ResponseWriter, r *http.Request, name string) {
	select {
	case s.zips <- struct{}{}:
		defer func() { <-s.zips }()
	default:
		w.Header().Set("Retry-After", "10")
		s.plainError(w, http.StatusServiceUnavailable)
		return
	}

	prefix, files, err := s.listPage(r.Context(), name)
	if err != nil {
		s.lookupFailed(w, r, name, err)
		return
	}
	if len(files) == 0 {
		s.plainError(w, http.StatusNotFound)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+name+`.zip"`) // name is [a-z0-9-]
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	cw := &countingWriter{w: w}
	err = s.writeZip(r.Context(), cw, name, prefix, files)
	s.mBytes.Add(float64(cw.n))
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Warn("zip download failed", "page", name, "sent", cw.n, "err", err)
		}
		// Cut the connection, so that the client sees a failed download and
		// not a zip with files missing.
		panic(http.ErrAbortHandler)
	}
}

// listPage lists every file of the page's current generation. No files means
// there is no such page.
//
// The gateway changes current.json before it deletes a generation's files. So
// if current.json, read past the cache, still names the generation after the
// listing, the listing is complete.
func (s *Server) listPage(ctx context.Context, name string) (prefix string, files []s3.ListedObject, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cur, err := s.cache.fetch(ctx, name)
	for range 3 {
		if err != nil || cur == nil || cur.expired(s.now()) {
			return "", nil, err
		}
		prefix, _ = objectKey(name, cur.Generation, "")
		if files, err = (countingStore{s}).List(ctx, prefix); err != nil {
			return "", nil, err
		}
		gen := cur.Generation
		if cur, err = s.cache.fetch(ctx, name); err == nil && cur != nil && cur.Generation == gen {
			return prefix, files, nil
		}
	}
	if err == nil && cur != nil {
		err = errListingMoved
	}
	return "", nil, err
}

// writeZip streams files into a zip, under a folder named after the page.
func (s *Server) writeZip(ctx context.Context, w io.Writer, name, prefix string, files []s3.ListedObject) error {
	zw := zip.NewWriter(w)
	for _, f := range files {
		// The gateway stores only clean paths. Check again, since whoever
		// unpacks the zip writes these paths to disk.
		rel, ok := strings.CutPrefix(f.Key, prefix)
		if !ok || rel == "" || strings.HasSuffix(rel, "/") {
			return fmt.Errorf("unusable key %q", f.Key)
		}
		if _, ok := filePath(rel); !ok {
			return fmt.Errorf("unusable key %q", f.Key)
		}
		if err := s.zipFile(ctx, zw, name+"/"+rel, f); err != nil {
			return fmt.Errorf("%s: %w", f.Key, err)
		}
	}
	return zw.Close()
}

func (s *Server) zipFile(ctx context.Context, zw *zip.Writer, path string, f s3.ListedObject) error {
	obj, err := countingStore{s}.Get(ctx, f.Key, s3.GetOptions{})
	if err != nil {
		return err
	}
	defer obj.Body.Close()
	fw, err := zw.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Deflate, Modified: f.LastModified})
	if err != nil {
		return err
	}
	_, err = io.Copy(fw, obj.Body)
	return err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
