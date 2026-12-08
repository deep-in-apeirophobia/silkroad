// Package s3test is an in-memory fake of the S3 subset the gateway uses,
// served over httptest. It checks SigV4 signatures with its own
// canonicalisation, so URL-encoding mistakes in the client show up as 403s.
package s3test

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-platform/gateway/internal/storage"
)

const (
	AccessKey = "GKtestaccesskey"
	SecretKey = "testsecretkey"
	Region    = "garage"
)

type object struct {
	data     []byte
	modified time.Time
}

type upload struct {
	bucket, key string
	parts       map[int][]byte
}

// Server is a fake S3 endpoint.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	buckets  map[string]map[string]object
	uploads  map[string]*upload
	nextID   int
	requests int

	// MaxKeys caps list pages, to exercise pagination. Default 1000.
	MaxKeys int
	// Fail, when set, makes a request fail with 500 InternalError if it
	// returns true. It is called with the method and the object key.
	Fail func(method, key string) bool
	// Now stamps LastModified.
	Now func() time.Time
}

// New starts a fake with the given buckets. Call Close when done.
func New(buckets ...string) *Server {
	s := &Server{
		buckets: map[string]map[string]object{},
		uploads: map[string]*upload{},
		MaxKeys: 1000,
		Now:     time.Now,
	}
	for _, b := range buckets {
		s.buckets[b] = map[string]object{}
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Client returns a storage client pointed at the fake.
func (s *Server) Client(partSize int) *storage.S3 {
	c, err := storage.NewS3(storage.S3Config{
		Endpoint: s.URL, Region: Region, AccessKey: AccessKey, SecretKey: SecretKey, PartSize: partSize,
	})
	if err != nil {
		panic(err)
	}
	return c
}

// Object returns a stored object's bytes.
func (s *Server) Object(bucket, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.buckets[bucket][key]
	return o.data, ok
}

// PutObject stores an object directly, bypassing the API.
func (s *Server) PutObject(bucket, key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets[bucket][key] = object{data: data, modified: s.Now()}
}

// Keys lists a bucket's keys with the given prefix, sorted.
func (s *Server) Keys(bucket, prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.buckets[bucket] {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// OpenUploads is the number of multipart uploads neither completed nor
// aborted.
func (s *Server) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// Requests is the number of requests served.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func writeXML(w http.ResponseWriter, v any) {
	b, _ := xml.Marshal(v)
	w.Header().Set("Content-Type", "application/xml")
	w.Write([]byte(xml.Header))
	w.Write(b)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()

	rawPath, rawQuery, _ := strings.Cut(r.RequestURI, "?")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, 400, "IncompleteBody", err.Error())
		return
	}
	if msg := verify(r, rawPath, rawQuery, body); msg != "" {
		writeErr(w, 403, "SignatureDoesNotMatch", msg)
		return
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		writeErr(w, 400, "InvalidURI", err.Error())
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	q, _ := url.ParseQuery(rawQuery)

	if s.Fail != nil && s.Fail(r.Method, key) {
		writeErr(w, 500, "InternalError", "injected failure")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	objs, ok := s.buckets[bucket]
	if !ok {
		writeErr(w, 404, "NoSuchBucket", "no such bucket")
		return
	}

	switch {
	case key == "" && r.Method == http.MethodGet && q.Get("list-type") == "2":
		s.list(w, objs, q)
	case key == "" && r.Method == http.MethodPost && q.Has("delete"):
		sum := md5.Sum(body)
		if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
			writeErr(w, 400, "InvalidDigest", "Content-MD5 missing or wrong")
			return
		}
		var req struct {
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.Unmarshal(body, &req); err != nil {
			writeErr(w, 400, "MalformedXML", err.Error())
			return
		}
		for _, o := range req.Objects {
			delete(objs, o.Key)
		}
		writeXML(w, struct {
			XMLName xml.Name `xml:"DeleteResult"`
		}{})
	case key == "":
		writeErr(w, 400, "NotImplemented", "unsupported bucket operation")
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.nextID++
		id := strconv.Itoa(s.nextID)
		s.uploads[id] = &upload{bucket: bucket, key: key, parts: map[int][]byte{}}
		writeXML(w, struct {
			XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
			UploadID string   `xml:"UploadId"`
		}{UploadID: id})
	case r.Method == http.MethodPut && q.Has("uploadId"):
		u, ok := s.uploads[q.Get("uploadId")]
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if !ok || u.key != key || n < 1 {
			writeErr(w, 404, "NoSuchUpload", "no such upload")
			return
		}
		u.parts[n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body)))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		id := q.Get("uploadId")
		u, ok := s.uploads[id]
		if !ok || u.key != key {
			writeErr(w, 404, "NoSuchUpload", "no such upload")
			return
		}
		var req struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
			writeErr(w, 400, "MalformedXML", "bad part list")
			return
		}
		var all bytes.Buffer
		for i, p := range req.Parts {
			data, ok := u.parts[p.PartNumber]
			if !ok || p.PartNumber != i+1 || p.ETag != fmt.Sprintf(`"%x"`, md5.Sum(data)) {
				writeErr(w, 400, "InvalidPart", "bad part")
				return
			}
			if i < len(req.Parts)-1 && len(data) < 5<<20 {
				writeErr(w, 400, "EntityTooSmall", "part too small")
				return
			}
			all.Write(data)
		}
		delete(s.uploads, id)
		objs[key] = object{data: all.Bytes(), modified: s.Now()}
		writeXML(w, struct {
			XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
			Key     string   `xml:"Key"`
		}{Key: key})
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(s.uploads, q.Get("uploadId"))
		w.WriteHeader(204)
	case r.Method == http.MethodPut:
		if r.Header.Get("Content-Length") == "" && len(body) > 0 {
			writeErr(w, 411, "MissingContentLength", "need Content-Length")
			return
		}
		objs[key] = object{data: body, modified: s.Now()}
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body)))
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		o, ok := objs[key]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(404)
				return
			}
			writeErr(w, 404, "NoSuchKey", "no such key")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.Header().Set("Last-Modified", o.modified.UTC().Format(http.TimeFormat))
		if r.Method == http.MethodGet {
			w.Write(o.data)
		}
	case r.Method == http.MethodDelete:
		delete(objs, key)
		w.WriteHeader(204)
	default:
		writeErr(w, 400, "NotImplemented", "unsupported operation")
	}
}

func (s *Server) list(w http.ResponseWriter, objs map[string]object, q url.Values) {
	prefix, delim, token := q.Get("prefix"), q.Get("delimiter"), q.Get("continuation-token")
	max := s.MaxKeys
	if v, err := strconv.Atoi(q.Get("max-keys")); err == nil && v < max {
		max = v
	}
	var keys []string
	for k := range objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	type content struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int    `xml:"Size"`
	}
	type cp struct {
		Prefix string `xml:"Prefix"`
	}
	var res struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		IsTruncated           bool      `xml:"IsTruncated"`
		Contents              []content `xml:"Contents"`
		CommonPrefixes        []cp      `xml:"CommonPrefixes"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
	}
	seen := map[string]bool{}
	n := 0
	last := ""
	for _, k := range keys {
		if token != "" && k <= token {
			continue
		}
		entry := k
		isPrefix := false
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				entry = k[:len(prefix)+i+len(delim)]
				isPrefix = true
			}
		}
		if isPrefix && seen[entry] {
			last = k
			continue
		}
		if n == max {
			res.IsTruncated = true
			res.NextContinuationToken = last
			break
		}
		n++
		last = k
		if isPrefix {
			seen[entry] = true
			res.CommonPrefixes = append(res.CommonPrefixes, cp{Prefix: entry})
		} else {
			res.Contents = append(res.Contents, content{
				Key: k, Size: len(objs[k].data),
				LastModified: objs[k].modified.UTC().Format("2006-01-02T15:04:05.000Z"),
			})
		}
	}
	writeXML(w, res)
}

// verify checks the request's SigV4 signature using the SignedHeaders it
// declares. It returns "" when valid.
func verify(r *http.Request, rawPath, rawQuery string, body []byte) string {
	authz := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(authz, "AWS4-HMAC-SHA256 ")
	if !ok {
		return "missing or unsupported Authorization"
	}
	fields := map[string]string{}
	for _, f := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(f), "=")
		fields[k] = v
	}
	ak, scope, _ := strings.Cut(fields["Credential"], "/")
	if ak != AccessKey {
		return "unknown access key"
	}
	if !strings.HasSuffix(scope, "/"+Region+"/s3/aws4_request") {
		return "wrong scope " + scope
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		return "missing x-amz-content-sha256"
	}
	if payload != storage.UnsignedPayload {
		sum := sha256.Sum256(body)
		if payload != hex.EncodeToString(sum[:]) {
			return "payload hash mismatch"
		}
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	hasHost := false
	var ch strings.Builder
	for _, h := range signed {
		v := r.Header.Get(h)
		if h == "host" {
			v, hasHost = r.Host, true
		}
		ch.WriteString(h + ":" + strings.TrimSpace(v) + "\n")
	}
	if !hasHost {
		return "host not signed"
	}
	// Canonical query: decode, re-encode strictly, sort.
	var pairs []string
	for _, p := range strings.Split(rawQuery, "&") {
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		dk, _ := url.QueryUnescape(k)
		dv, _ := url.QueryUnescape(v)
		pairs = append(pairs, strictEncode(dk)+"="+strictEncode(dv))
	}
	sort.Strings(pairs)
	canonical := strings.Join([]string{
		r.Method, rawPath, strings.Join(pairs, "&"), ch.String(), fields["SignedHeaders"], payload,
	}, "\n")
	want := storage.Signature(storage.Credentials{AccessKey: AccessKey, SecretKey: SecretKey, Region: Region},
		scope, r.Header.Get("X-Amz-Date"), canonical)
	if want != fields["Signature"] {
		return "signature mismatch"
	}
	// The path must be in S3's strict encoding: anything else would have
	// been signed differently by a real server.
	if dec, err := url.PathUnescape(rawPath); err != nil || strictEncodePath(dec) != rawPath {
		return "path not in canonical encoding: " + rawPath
	}
	return ""
}

func strictEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func strictEncodePath(s string) string {
	segs := strings.Split(s, "/")
	for i, seg := range segs {
		segs[i] = strictEncode(seg)
	}
	return strings.Join(segs, "/")
}
