// Package s3 is a minimal, read-only S3 client: GetObject, HeadObject and
// ListObjectsV2 with path-style addressing and AWS Signature Version 4. It is all the pages
// server needs, in a few hundred lines of standard library instead of an SDK.
package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNotFound is returned when the object (or the bucket) does not exist.
var ErrNotFound = errors.New("s3: not found")

// Object is the result of a Get or Head.
type Object struct {
	// Body is the object's content, streamed from S3. It is nil for Head and
	// when NotModified is set. The caller must close it.
	Body io.ReadCloser
	// Size is the content length in bytes, or -1 if S3 did not say.
	Size int64
	// ETag is the entity tag exactly as S3 sent it, quotes included.
	ETag         string
	LastModified time.Time
	// NotModified is set when GetOptions.IfNoneMatch matched (S3 said 304).
	NotModified bool
}

// GetOptions are optional conditions for Get.
type GetOptions struct {
	// IfNoneMatch is passed through as the If-None-Match header.
	IfNoneMatch string
}

// Config describes one bucket on one S3 endpoint.
type Config struct {
	// Endpoint is the base URL, e.g. http://garage.garage.svc:3900.
	Endpoint  string
	Region    string
	AccessKey string
	SecretKey string
	Bucket    string
	// HTTPClient is optional; the default has connect and header timeouts
	// but no overall timeout, so large objects can stream.
	HTTPClient *http.Client
	// Now is optional, for tests.
	Now func() time.Time
}

// Client reads objects from one bucket.
type Client struct {
	base   *url.URL
	region string
	access string
	secret string
	bucket string
	http   *http.Client
	now    func() time.Time
}

// New validates cfg and returns a client. It does not contact S3.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("s3: endpoint %q must be an http or https URL", cfg.Endpoint)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("s3: endpoint %q must not have a query, fragment or user info", cfg.Endpoint)
	}
	if cfg.Region == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("s3: region, access key and secret key are required")
	}
	if cfg.Bucket == "" || strings.ContainsAny(cfg.Bucket, "/?#") {
		return nil, fmt.Errorf("s3: invalid bucket name %q", cfg.Bucket)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		}}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Client{base: u, region: cfg.Region, access: cfg.AccessKey, secret: cfg.SecretKey,
		bucket: cfg.Bucket, http: hc, now: now}, nil
}

// Get fetches an object. A missing object is ErrNotFound. The returned body
// streams from S3 and must be closed.
func (c *Client) Get(ctx context.Context, key string, opt GetOptions) (*Object, error) {
	hdr := http.Header{}
	if opt.IfNoneMatch != "" {
		hdr.Set("If-None-Match", opt.IfNoneMatch)
	}
	resp, err := c.do(ctx, http.MethodGet, key, "", hdr)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		obj := objectFrom(resp)
		obj.Body = resp.Body
		return obj, nil
	case http.StatusNotModified:
		resp.Body.Close()
		obj := objectFrom(resp)
		obj.NotModified = true
		return obj, nil
	default:
		return nil, responseError(resp)
	}
}

// Head fetches an object's metadata. A missing object is ErrNotFound.
func (c *Client) Head(ctx context.Context, key string) (*Object, error) {
	resp, err := c.do(ctx, http.MethodHead, key, "", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	resp.Body.Close()
	return objectFrom(resp), nil
}

// ListedObject is one entry of a List.
type ListedObject struct {
	Key          string    `xml:"Key"`
	Size         int64     `xml:"Size"`
	LastModified time.Time `xml:"LastModified"`
}

// List returns every object whose key starts with prefix, in key order.
func (c *Client) List(ctx context.Context, prefix string) ([]ListedObject, error) {
	var objs []ListedObject
	token := ""
	for {
		// SigV4 wants the query sorted by name and encoded with uriEncode.
		query := "list-type=2&max-keys=1000&prefix=" + uriEncode(prefix, false)
		if token != "" {
			query = "continuation-token=" + uriEncode(token, false) + "&" + query
		}
		resp, err := c.do(ctx, http.MethodGet, "", query, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, responseError(resp)
		}
		var page struct {
			IsTruncated           bool           `xml:"IsTruncated"`
			Contents              []ListedObject `xml:"Contents"`
			NextContinuationToken string         `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("s3: list %s: %w", prefix, err)
		}
		objs = append(objs, page.Contents...)
		if !page.IsTruncated {
			return objs, nil
		}
		if page.NextContinuationToken == "" || page.NextContinuationToken == token {
			return nil, fmt.Errorf("s3: list %s: truncated without a new continuation token", prefix)
		}
		token = page.NextContinuationToken
	}
}

// do sends a signed request for key or, with an empty key, for the bucket.
// query must already be in SigV4 canonical form.
func (c *Client) do(ctx context.Context, method, key, query string, hdr http.Header) (*http.Response, error) {
	if (key == "") == (query == "") {
		return nil, errors.New("s3: need a key or a query")
	}
	// Path-style: <endpoint>/<bucket>/<key>. The key is sent with every byte
	// outside the unreserved set percent-encoded, so ".." or "//" in a key
	// stay literal key bytes; we never ask the server to resolve a path.
	rawPath := c.base.EscapedPath() + "/" + uriEncode(c.bucket, false)
	if key != "" {
		rawPath += "/" + uriEncode(key, true)
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		return nil, fmt.Errorf("s3: build URL: %w", err)
	}
	u := &url.URL{Scheme: c.base.Scheme, Host: c.base.Host, Path: path, RawPath: rawPath, RawQuery: query}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	c.sign(req, rawPath)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("s3: %s %s: %w", method, key, err)
	}
	return resp, nil
}

// sign adds SigV4 headers for a request with an empty payload.
func (c *Client) sign(req *http.Request, canonicalURI string) {
	t := c.now().UTC()
	req.Header.Set("X-Amz-Date", t.Format(amzDateFormat))
	req.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	signed := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": emptySHA256,
		"x-amz-date":           t.Format(amzDateFormat),
	}
	req.Header.Set("Authorization", authorization(c.access, c.secret, c.region, req.Method,
		canonicalURI, req.URL.RawQuery, signed, emptySHA256, t))
}

func objectFrom(resp *http.Response) *Object {
	obj := &Object{Size: resp.ContentLength, ETag: resp.Header.Get("ETag")}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			obj.LastModified = t
		}
	}
	return obj
}

// Error is a non-404 failure response from S3.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("s3: HTTP %d", e.Status)
	}
	return fmt.Sprintf("s3: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

func responseError(resp *http.Response) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return ErrNotFound
	}
	e := &Error{Status: resp.StatusCode}
	var body struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&body); err == nil {
		e.Code, e.Message = body.Code, body.Message
	}
	return e
}
