package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// S3Config configures an S3 client.
type S3Config struct {
	// Endpoint is the base URL, e.g. http://garage.garage.svc:3900.
	Endpoint  string
	Region    string
	AccessKey string
	SecretKey string
	// PartSize is the multipart part size for uploads of unknown length,
	// and so the most an upload buffers in memory. Default 8 MiB; S3
	// requires at least 5 MiB for every part but the last.
	PartSize int
	// HTTPClient defaults to a client with sane dial and header timeouts.
	HTTPClient *http.Client
	// Now is overridable for tests.
	Now func() time.Time
}

// S3 is a minimal path-style S3 client: just what the gateway needs.
type S3 struct {
	endpoint *url.URL
	creds    Credentials
	partSize int
	hc       *http.Client
	now      func() time.Time
}

const DefaultPartSize = 8 << 20

func NewS3(cfg S3Config) (*S3, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("S3 endpoint %q must be an http(s) URL", cfg.Endpoint)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("S3 endpoint %q must not have credentials, a query or a fragment", cfg.Endpoint)
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3 access key and secret key are required")
	}
	if cfg.Region == "" {
		return nil, errors.New("S3 region is required")
	}
	if cfg.PartSize == 0 {
		cfg.PartSize = DefaultPartSize
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			// Keep Content-Length on downloads; Garage does not compress.
			DisableCompression: true,
		}}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &S3{
		endpoint: u,
		creds:    Credentials{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey, Region: cfg.Region},
		partSize: cfg.PartSize,
		hc:       cfg.HTTPClient,
		now:      cfg.Now,
	}, nil
}

// Bucket returns a handle on one bucket.
func (c *S3) Bucket(name string) Bucket { return &s3Bucket{c: c, name: name} }

// S3Error is a non-success response from the S3 server.
type S3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *S3Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("s3: HTTP %d", e.Status)
	}
	return fmt.Sprintf("s3: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

type s3Bucket struct {
	c    *S3
	name string
}

type request struct {
	method      string
	key         string
	query       url.Values
	body        io.Reader
	size        int64 // -1: no body
	payloadHash string
	header      http.Header
}

func (b *s3Bucket) url(key string, q url.Values) *url.URL {
	u := *b.c.endpoint
	u.Path = b.c.endpoint.Path + "/" + b.name
	u.RawPath = uriEncode(b.c.endpoint.Path, false) + "/" + uriEncode(b.name, false)
	if key != "" {
		u.Path += "/" + key
		u.RawPath += "/" + uriEncode(key, false)
	}
	u.RawQuery = encodeQuery(q)
	return &u
}

// do sends a signed request. On a 2xx it returns the response for the
// caller to read and close; otherwise an *S3Error (or ErrNotFound).
func (b *s3Bucket) do(ctx context.Context, r request) (*http.Response, error) {
	if r.payloadHash == "" {
		r.payloadHash = emptySHA256
	}
	req, err := http.NewRequestWithContext(ctx, r.method, "", nil)
	if err != nil {
		return nil, err
	}
	req.URL = b.url(r.key, r.query)
	req.Host = req.URL.Host
	if r.size >= 0 && r.body != nil {
		req.ContentLength = r.size
		req.Body = io.NopCloser(r.body)
		if r.size == 0 {
			req.Body = http.NoBody
		}
	}
	for k, vs := range r.header {
		req.Header[k] = vs
	}
	Sign(req, b.c.creds, r.payloadHash, b.c.now())
	resp, err := b.c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	e := &S3Error{Status: resp.StatusCode}
	var body struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10)); len(raw) > 0 && xml.Unmarshal(raw, &body) == nil {
		e.Code, e.Message = body.Code, body.Message
	}
	if resp.StatusCode == http.StatusNotFound && (e.Code == "" || e.Code == "NoSuchKey") {
		return nil, ErrNotFound
	}
	return nil, e
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

func (b *s3Bucket) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	if size >= 0 {
		return b.putOnce(ctx, key, body, size, UnsignedPayload)
	}
	// Unknown length: S3 wants a Content-Length per request, so read one
	// part at a time. A body shorter than one part goes up in a single PUT.
	buf := make([]byte, b.c.partSize)
	n, err := io.ReadFull(body, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return b.putOnce(ctx, key, bytes.NewReader(buf[:n]), int64(n), hashHex(buf[:n]))
	}
	if err != nil {
		return err
	}
	return b.multipart(ctx, key, body, buf)
}

func hashHex(p []byte) string {
	sum := sha256.Sum256(p)
	return hex.EncodeToString(sum[:])
}

func (b *s3Bucket) putOnce(ctx context.Context, key string, body io.Reader, size int64, payloadHash string) error {
	resp, err := b.do(ctx, request{method: http.MethodPut, key: key, body: body, size: size, payloadHash: payloadHash})
	if err != nil {
		return err
	}
	drain(resp)
	return nil
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// multipart uploads body in parts. buf already holds the first full part.
// On any failure it aborts the upload, so a partial upload never replaces
// the existing object.
func (b *s3Bucket) multipart(ctx context.Context, key string, body io.Reader, buf []byte) (err error) {
	resp, err := b.do(ctx, request{method: http.MethodPost, key: key, query: url.Values{"uploads": {""}}})
	if err != nil {
		return err
	}
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&init)
	drain(resp)
	if err != nil || init.UploadID == "" {
		return fmt.Errorf("s3: bad CreateMultipartUpload response: %v", err)
	}
	uploadID := init.UploadID
	defer func() {
		if err != nil {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if r, aerr := b.do(actx, request{method: http.MethodDelete, key: key, query: url.Values{"uploadId": {uploadID}}}); aerr == nil {
				drain(r)
			}
		}
	}()

	var parts []completePart
	n := len(buf)
	for num := 1; ; num++ {
		if num > 10000 {
			return errors.New("s3: upload needs more than 10000 parts")
		}
		part := buf[:n]
		resp, err := b.do(ctx, request{
			method: http.MethodPut, key: key,
			query: url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {uploadID}},
			body:  bytes.NewReader(part), size: int64(len(part)), payloadHash: hashHex(part),
		})
		if err != nil {
			return err
		}
		etag := resp.Header.Get("ETag")
		drain(resp)
		parts = append(parts, completePart{PartNumber: num, ETag: etag})

		n, err = io.ReadFull(body, buf)
		if err == io.EOF {
			break
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return err
		}
		// io.ErrUnexpectedEOF: a short final part; upload it and stop on
		// the next read's io.EOF.
	}

	payload, _ := xml.Marshal(struct {
		XMLName xml.Name       `xml:"CompleteMultipartUpload"`
		Parts   []completePart `xml:"Part"`
	}{Parts: parts})
	resp, err = b.do(ctx, request{
		method: http.MethodPost, key: key, query: url.Values{"uploadId": {uploadID}},
		body: bytes.NewReader(payload), size: int64(len(payload)), payloadHash: hashHex(payload),
	})
	if err != nil {
		return err
	}
	defer drain(resp)
	// CompleteMultipartUpload can fail with a 200 and an <Error> body.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var root struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(raw, &root) == nil && root.XMLName.Local == "Error" {
		return &S3Error{Status: resp.StatusCode, Code: root.Code, Message: root.Message}
	}
	return nil
}

func objectFromHeader(key string, h http.Header) Object {
	o := Object{Key: key, Size: -1}
	if v, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil {
		o.Size = v
	}
	if t, err := http.ParseTime(h.Get("Last-Modified")); err == nil {
		o.LastModified = t.UTC()
	}
	return o
}

func (b *s3Bucket) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	resp, err := b.do(ctx, request{method: http.MethodGet, key: key, size: -1})
	if err != nil {
		return nil, Object{}, err
	}
	o := objectFromHeader(key, resp.Header)
	if resp.ContentLength >= 0 {
		o.Size = resp.ContentLength
	}
	return resp.Body, o, nil
}

func (b *s3Bucket) Head(ctx context.Context, key string) (Object, error) {
	resp, err := b.do(ctx, request{method: http.MethodHead, key: key, size: -1})
	if err != nil {
		return Object{}, err
	}
	drain(resp)
	return objectFromHeader(key, resp.Header), nil
}

func (b *s3Bucket) Delete(ctx context.Context, key string) error {
	resp, err := b.do(ctx, request{method: http.MethodDelete, key: key, size: -1})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	drain(resp)
	return nil
}

func (b *s3Bucket) DeleteMany(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) > 1000 {
		return errors.New("s3: DeleteMany takes at most 1000 keys")
	}
	type obj struct {
		Key string `xml:"Key"`
	}
	objs := make([]obj, len(keys))
	for i, k := range keys {
		objs[i] = obj{Key: k}
	}
	payload, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool     `xml:"Quiet"`
		Objects []obj    `xml:"Object"`
	}{Quiet: true, Objects: objs})
	sum := md5.Sum(payload)
	resp, err := b.do(ctx, request{
		method: http.MethodPost, query: url.Values{"delete": {""}},
		body: bytes.NewReader(payload), size: int64(len(payload)), payloadHash: hashHex(payload),
		header: http.Header{
			"Content-Md5":  {base64.StdEncoding.EncodeToString(sum[:])},
			"Content-Type": {"application/xml"},
		},
	})
	if err != nil {
		return err
	}
	defer drain(resp)
	var result struct {
		Errors []struct {
			Key     string `xml:"Key"`
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result); err != nil && err != io.EOF {
		return fmt.Errorf("s3: bad DeleteObjects response: %w", err)
	}
	for _, e := range result.Errors {
		if e.Code != "NoSuchKey" {
			return fmt.Errorf("s3: delete %s: %s: %s", e.Key, e.Code, e.Message)
		}
	}
	return nil
}

func (b *s3Bucket) List(ctx context.Context, prefix, delimiter string) ([]Object, []string, error) {
	var objs []Object
	var prefixes []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "max-keys": {"1000"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if delimiter != "" {
			q.Set("delimiter", delimiter)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := b.do(ctx, request{method: http.MethodGet, query: q, size: -1})
		if err != nil {
			return nil, nil, err
		}
		var res struct {
			IsTruncated bool `xml:"IsTruncated"`
			Contents    []struct {
				Key          string    `xml:"Key"`
				LastModified time.Time `xml:"LastModified"`
				Size         int64     `xml:"Size"`
			} `xml:"Contents"`
			CommonPrefixes []struct {
				Prefix string `xml:"Prefix"`
			} `xml:"CommonPrefixes"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&res)
		drain(resp)
		if err != nil {
			return nil, nil, fmt.Errorf("s3: bad ListObjectsV2 response: %w", err)
		}
		for _, c := range res.Contents {
			objs = append(objs, Object{Key: c.Key, Size: c.Size, LastModified: c.LastModified.UTC()})
		}
		for _, p := range res.CommonPrefixes {
			prefixes = append(prefixes, p.Prefix)
		}
		if !res.IsTruncated {
			return objs, prefixes, nil
		}
		if res.NextContinuationToken == "" || res.NextContinuationToken == token {
			return nil, nil, errors.New("s3: truncated listing without a continuation token")
		}
		token = res.NextContinuationToken
	}
}
