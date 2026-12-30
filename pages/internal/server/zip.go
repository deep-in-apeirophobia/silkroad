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

// zipParam on any path of a page downloads the whole page. A public share
// ignores it unless the owner allowed downloads (current.Download), since a
// zip reveals files that nothing links to.
const zipParam = "__zip_download"

// maxZips bounds concurrent downloads. Each holds every file name of the page
// twice (the listing and the zip's directory), which for 5000 files with the
// longest allowed paths comes to about 20 MiB of the pod's 64 MiB.
const maxZips = 2

// errListingMoved means the page kept being republished while it was listed.
var errListingMoved = errors.New("page changed while it was being listed")

// serveZip sends page name as a zip. share is nil on the tailnet.
func (s *Server) serveZip(w http.ResponseWriter, r *http.Request, name string, share *current) {
	w.Header().Set("Cache-Control", "no-store")
	if share != nil {
		w.Header().Set("X-Robots-Tag", "noindex") // a slug request dropped it
	}
	select {
	case s.zips <- struct{}{}:
		defer func() { <-s.zips }()
	default:
		w.Header().Set("Retry-After", "10")
		// Not plainError, whose 404 on public links would say the link is dead.
		http.Error(w, "503 too many downloads in progress, try again shortly", http.StatusServiceUnavailable)
		return
	}

	prefix, files, err := s.listPage(r.Context(), name, share)
	if err != nil {
		s.lookupFailed(w, r, name, err)
		return
	}
	if len(files) == 0 {
		s.plainError(w, http.StatusNotFound)
		return
	}

	label := zipLabel(name, share)
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+label+`.zip"`) // label is [a-z0-9-]
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	cw := &countingWriter{w: w}
	err = s.writeZip(r.Context(), cw, label, prefix, files)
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

// zipLabel names the zip and the folder in it. A token link does not tell its
// visitors the page's name, so neither does its zip.
func zipLabel(name string, share *current) string {
	if share == nil {
		return name
	}
	if slug, ok := shareSlug(share); ok {
		return slug
	}
	return "page"
}

// shareSlug returns the slug of a slug share.
func shareSlug(share *current) (string, bool) {
	slug, ok := strings.CutPrefix(share.key, "slugs/")
	return strings.TrimSuffix(slug, ".json"), ok
}

// generationNow returns the generation to download, read past the cache, or
// "" if the page or the share is gone.
func (s *Server) generationNow(ctx context.Context, name string, share *current) (string, error) {
	want := ""
	if share != nil {
		v, err := s.shares.fetch(ctx, share.key)
		if err != nil || v == nil || !v.Download || v.Page != name || v.Subdomain != share.Subdomain || v.expired(s.now()) {
			return "", err
		}
		if _, isSlug := shareSlug(v); isSlug && v.HoldsGeneration {
			return v.Generation, nil
		}
		want = v.Generation
	}
	cur, err := s.cache.fetch(ctx, name)
	if err != nil || cur == nil || cur.expired(s.now()) || (share != nil && cur.Generation != want) {
		return "", err
	}
	return cur.Generation, nil
}

// listPage lists every file of the generation to download. No files means
// there is no such page or share.
//
// The gateway changes current.json, and removes or expires the record of a
// share that holds a generation, before it deletes the generation's files. So
// if the generation is still the one to download after the listing, the
// listing is complete.
func (s *Server) listPage(ctx context.Context, name string, share *current) (prefix string, files []s3.ListedObject, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	gen, err := s.generationNow(ctx, name, share)
	for range 3 {
		if err != nil || gen == "" {
			return "", nil, err
		}
		prefix, _ = objectKey(name, gen, "")
		if files, err = (countingStore{s}).List(ctx, prefix); err != nil {
			return "", nil, err
		}
		listed := gen
		if gen, err = s.generationNow(ctx, name, share); err == nil && gen == listed {
			return prefix, files, nil
		}
	}
	if err == nil && gen != "" {
		err = errListingMoved
	}
	return "", nil, err
}

// writeZip streams files into a zip, all under folder.
func (s *Server) writeZip(ctx context.Context, w io.Writer, folder, prefix string, files []s3.ListedObject) error {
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
		if err := s.zipFile(ctx, zw, folder+"/"+rel, f); err != nil {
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
