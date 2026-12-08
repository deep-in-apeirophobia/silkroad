package server

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Uploaded page archives are untrusted: the agent sending one may have
// been steered by a hostile web page. readSite never touches the local
// filesystem; every file goes straight to object storage under a key built
// from a cleaned, validated path, and every size is bounded before the
// bytes are read.

type siteLimits struct {
	maxBytes   int64 // total size of regular files (contract: 100 MiB)
	maxFiles   int   // number of regular files (contract: 5000)
	maxArchive int64 // compressed request body
	maxTar     int64 // decompressed tar stream, headers included (gzip bomb guard)
}

var defaultSiteLimits = siteLimits{
	maxBytes:   100 << 20,
	maxFiles:   5000,
	maxArchive: 128 << 20,
	maxTar:     128 << 20,
}

const maxSitePathBytes = 512

// errTooLarge marks a body over a size limit (413 too_large).
var errTooLarge = errors.New("too large")

// archiveError is a malformed or disallowed archive (400 invalid_request).
type archiveError struct{ msg string }

func (e *archiveError) Error() string { return e.msg }

func badArchive(format string, args ...any) error {
	return &archiveError{msg: fmt.Sprintf(format, args...)}
}

// capReader fails with errTooLarge once more than n bytes have been read.
type capReader struct {
	r io.Reader
	n int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n < 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > c.n+1 {
		p = p[:c.n+1]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	if c.n < 0 {
		return n, errTooLarge
	}
	return n, err
}

// stickyReader remembers the first read error that is not io.EOF, so a
// failed upload can be blamed on the archive rather than on storage.
type stickyReader struct {
	r   io.Reader
	err error
}

func (s *stickyReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF && s.err == nil {
		s.err = err
	}
	return n, err
}

// classifyBodyErr maps a failure to read the request body or archive to
// errTooLarge or an archiveError.
func classifyBodyErr(err error) error {
	var mbe *http.MaxBytesError
	var ae *archiveError
	switch {
	case errors.Is(err, errTooLarge), errors.As(err, &mbe):
		return errTooLarge
	case errors.As(err, &ae):
		return err
	case errors.Is(err, gzip.ErrChecksum), errors.Is(err, gzip.ErrHeader), errors.Is(err, io.ErrUnexpectedEOF):
		return badArchive("archive is truncated or corrupt: %v", err)
	default:
		return badArchive("cannot read archive: %v", err)
	}
}

// cleanSitePath validates a tar entry name and returns it as a storage
// key suffix: no leading "./", no empty or "." segments. The root
// directory cleans to "".
func cleanSitePath(name string) (string, error) {
	switch {
	case !utf8.ValidString(name):
		return "", badArchive("entry name is not valid UTF-8")
	case strings.HasPrefix(name, "/"):
		return "", badArchive("entry %q: absolute paths are not allowed", name)
	case strings.Contains(name, `\`):
		return "", badArchive("entry %q: backslashes are not allowed", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", badArchive("entry %q: control characters are not allowed", name)
		}
	}
	var segs []string
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			// Only a whole ".." segment escapes; "app..min.js" is a fine name.
			return "", badArchive("entry %q: paths with a '..' segment are not allowed", name)
		}
		if seg != "" && seg != "." {
			segs = append(segs, seg)
		}
	}
	p := strings.Join(segs, "/")
	if len(p) > maxSitePathBytes {
		return "", badArchive("entry %q: path longer than %d bytes", name, maxSitePathBytes)
	}
	return p, nil
}

// readSite reads a gzipped tar from body and calls put for each regular
// file, with a reader for exactly size bytes. It returns the number of
// files and their total size. Errors are errTooLarge, *archiveError, or
// whatever put returned for a reason other than reading the archive.
func readSite(body io.Reader, lim siteLimits, put func(path string, r io.Reader, size int64) error) (int, int64, error) {
	zr, err := gzip.NewReader(body)
	if err != nil {
		if errors.Is(err, gzip.ErrHeader) || err == io.EOF {
			return 0, 0, badArchive("body is not gzip data; send a gzipped tar")
		}
		return 0, 0, classifyBodyErr(err)
	}
	expanded := &capReader{r: zr, n: lim.maxTar}
	tr := tar.NewReader(expanded)
	files := 0
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if errors.Is(err, tar.ErrInsecurePath) && hdr != nil {
			return 0, 0, badArchive("entry %q: insecure path", hdr.Name)
		}
		if err != nil {
			return 0, 0, classifyBodyErr(err)
		}
		p, err := cleanSitePath(hdr.Name)
		if err != nil {
			return 0, 0, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, '\x00': // '\x00' is the pre-POSIX regular file flag
		case tar.TypeSymlink:
			return 0, 0, badArchive("entry %q: symlinks are not allowed", hdr.Name)
		case tar.TypeLink:
			return 0, 0, badArchive("entry %q: hard links are not allowed", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return 0, 0, badArchive("entry %q: device and FIFO entries are not allowed", hdr.Name)
		default:
			return 0, 0, badArchive("entry %q: type %q is not allowed; only regular files and directories", hdr.Name, hdr.Typeflag)
		}
		if p == "" {
			return 0, 0, badArchive("entry %q: a file needs a name", hdr.Name)
		}
		files++
		total += hdr.Size
		if files > lim.maxFiles {
			return 0, 0, errTooLarge
		}
		if hdr.Size < 0 || total > lim.maxBytes {
			return 0, 0, errTooLarge
		}
		sr := &stickyReader{r: tr}
		if err := put(p, sr, hdr.Size); err != nil {
			if sr.err != nil {
				return 0, 0, classifyBodyErr(sr.err)
			}
			return 0, 0, err
		}
		if sr.err != nil { // put swallowed a read error
			return 0, 0, classifyBodyErr(sr.err)
		}
	}
	// Drain the gzip stream so a truncated or corrupt trailer is noticed,
	// within the same decompression cap.
	if _, err := io.Copy(io.Discard, expanded); err != nil {
		return 0, 0, classifyBodyErr(err)
	}
	if files == 0 {
		return 0, 0, badArchive("archive contains no files")
	}
	return files, total, nil
}
