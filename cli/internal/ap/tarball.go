package ap

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Page limits from docs/pages-api.md, checked before uploading.
const (
	maxPageBytes = 100 << 20 // unpacked
	maxPageFiles = 5000
)

// siteFile is one regular file to publish.
type siteFile struct {
	src  string // path on disk
	name string // slash-separated path inside the site
	size int64
	mode fs.FileMode
}

// site is the validated content of a publish.
type site struct {
	files []siteFile
	bytes int64
	// single is set when a lone file was published; entry is its name in
	// the site (index.html for HTML).
	single string
}

var htmlExt = map[string]bool{".html": true, ".htm": true}

// collectSite walks root (a directory or a single file) and checks it against
// the contract: regular files and directories only, and the size and count
// limits. Problems are usage errors, so the agent gets them before any upload.
func collectSite(root string) (*site, error) {
	st, err := os.Stat(root) // follow a symlink given as the argument itself
	if err != nil {
		return nil, usagef("cannot publish %s: %v", root, err)
	}
	s := &site{}
	if st.Mode().IsRegular() {
		name := filepath.Base(root)
		if htmlExt[strings.ToLower(filepath.Ext(name))] {
			name = "index.html"
		}
		if err := checkEntryName(name); err != nil {
			return nil, err
		}
		s.files = []siteFile{{src: root, name: name, size: st.Size(), mode: st.Mode()}}
		s.bytes, s.single = st.Size(), name
		return s, s.checkLimits(root)
	}
	if !st.IsDir() {
		return nil, usagef("cannot publish %s: not a regular file or directory", root)
	}

	var bad []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		switch t := d.Type(); {
		case t.IsDir():
			return nil
		case t.IsRegular():
		case t&fs.ModeSymlink != 0:
			bad = append(bad, name+" (symlink)")
			return nil
		default:
			bad = append(bad, name+" (not a regular file)")
			return nil
		}
		if err := checkEntryName(name); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		s.files = append(s.files, siteFile{src: p, name: name, size: info.Size(), mode: info.Mode()})
		s.bytes += info.Size()
		// Stop early on a huge tree; the exact totals do not matter past the limit.
		if len(s.files) > maxPageFiles {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		if _, ok := err.(*usageError); ok {
			return nil, err
		}
		return nil, fmt.Errorf("reading %s: %w", root, err)
	}
	if len(bad) > 0 {
		more := ""
		if len(bad) > 10 {
			more = fmt.Sprintf("\n  ... and %d more", len(bad)-10)
			bad = bad[:10]
		}
		return nil, usagef("cannot publish %s: pages may contain only regular files and directories, found:\n  %s%s\n"+
			"Copy the site with links resolved (cp -rL %s <new dir>) or remove these, then publish again.",
			root, strings.Join(bad, "\n  "), more, root)
	}
	if len(s.files) == 0 {
		return nil, usagef("cannot publish %s: it contains no files", root)
	}
	return s, s.checkLimits(root)
}

func (s *site) checkLimits(root string) error {
	if len(s.files) > maxPageFiles {
		return usagef("cannot publish %s: more than %d files (the page limit); publish a smaller directory", root, maxPageFiles)
	}
	if s.bytes > maxPageBytes {
		return usagef("cannot publish %s: %s of files is over the %s page limit; store large files with 'ap artifact put' instead",
			root, humanBytes(s.bytes), humanBytes(maxPageBytes))
	}
	return nil
}

// checkEntryName applies the contract's path rules to a name we are about to
// send, so the gateway's 400 is never the first the agent hears of it.
func checkEntryName(name string) error {
	if path.IsAbs(name) || strings.Contains(name, "\\") {
		return usagef("cannot publish file %q: unsupported path", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return usagef("cannot publish file %q: unsupported path", name)
		}
	}
	return nil
}

// writeTarGz writes the site as a gzipped tar of regular files to w. Directory
// entries are implied by the file paths and not written.
func (s *site) writeTarGz(w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range s.files {
		if err := addFile(tw, f); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func addFile(tw *tar.Writer, f siteFile) error {
	fh, err := os.Open(f.src)
	if err != nil {
		return err
	}
	defer fh.Close()
	mode := int64(0o644)
	if f.mode&0o111 != 0 {
		mode = 0o755
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     f.name,
		Size:     f.size,
		Mode:     mode,
		ModTime:  time.Now().Truncate(time.Second),
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(fh, f.size))
	if err != nil {
		return fmt.Errorf("%s: %w", f.src, err)
	}
	if n != f.size {
		return fmt.Errorf("%s changed size while publishing; try again", f.src)
	}
	return nil
}

var (
	pageNameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	reservedPage = map[string]bool{"healthz": true, "metrics": true}
)

func checkPageName(name string) error {
	if !pageNameRE.MatchString(name) {
		return usagef("invalid page name %q: use 1-63 characters of a-z, 0-9 and -, starting with a letter or digit", name)
	}
	if reservedPage[name] {
		return usagef("invalid page name %q: reserved by the pages server; pick another --name", name)
	}
	return nil
}

// defaultPageName derives a page name from the published path's base name:
// lowercased, the extension dropped for a file, and every run of other
// characters turned into one '-'.
func defaultPageName(root string, isFile bool) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	base := filepath.Base(abs)
	if isFile {
		base = strings.TrimSuffix(base, filepath.Ext(base))
	}
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	name := b.String()
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.TrimRight(name, "-")
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
