package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The GET Object example from the AWS SigV4 documentation ("Signature
// Calculations for the Authorization Header: Transferring Payload in a
// Single Chunk"), which signs a Range header as well.
func TestAuthorizationAWSExample(t *testing.T) {
	ts := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	got := authorization("AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1",
		"GET", "/test.txt", "", map[string]string{
			"host":                 "examplebucket.s3.amazonaws.com",
			"range":                "bytes=0-9",
			"x-amz-content-sha256": emptySHA256,
			"x-amz-date":           "20130524T000000Z",
		}, emptySHA256, ts)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got != want {
		t.Fatalf("authorization:\n got %s\nwant %s", got, want)
	}
}

func TestURIEncode(t *testing.T) {
	cases := map[string]string{
		"sites/a/g1/index.html": "sites/a/g1/index.html",
		"a b/ü?#%+":             "a%20b/%C3%BC%3F%23%25%2B",
		"x/../y":                "x/../y", // literal key bytes; never resolved by us
	}
	for in, want := range cases {
		if got := uriEncode(in, true); got != want {
			t.Errorf("uriEncode(%q) = %q, want %q", in, got, want)
		}
	}
	if got := uriEncode("a/b", false); got != "a%2Fb" {
		t.Errorf("uriEncode without slash = %q", got)
	}
}

type fakeS3 struct {
	t       *testing.T
	objects map[string]string // "/bucket/key" (decoded) -> body
	paths   []string          // raw request paths seen
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.paths = append(f.paths, r.URL.EscapedPath())
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AK/") ||
		!strings.Contains(auth, "/garage/s3/aws4_request") ||
		!strings.Contains(auth, "SignedHeaders=host;x-amz-content-sha256;x-amz-date,") ||
		r.Header.Get("X-Amz-Date") == "" || r.Header.Get("X-Amz-Content-Sha256") != emptySHA256 {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>bad signature</Message></Error>`)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/pages/boom" {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>disk on fire</Message></Error>`)
		return
	}
	body, ok := f.objects[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
		return
	}
	w.Header().Set("ETag", `"etag-`+body+`"`)
	w.Header().Set("Last-Modified", "Mon, 07 Dec 2026 10:00:00 GMT")
	if r.Header.Get("If-None-Match") == `"etag-`+body+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodGet {
		io.WriteString(w, body)
	}
}

func newTestClient(t *testing.T, f *fakeS3) *Client {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	c, err := New(Config{Endpoint: ts.URL + "/", Region: "garage", AccessKey: "AK", SecretKey: "SK", Bucket: "pages"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientGetHead(t *testing.T) {
	f := &fakeS3{t: t, objects: map[string]string{
		"/pages/sites/a/g1/index.html":  "hello",
		"/pages/sites/a/g1/my file.txt": "spaced",
	}}
	c := newTestClient(t, f)
	ctx := context.Background()

	obj, err := c.Get(ctx, "sites/a/g1/index.html", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	if string(b) != "hello" || obj.Size != 5 || obj.ETag != `"etag-hello"` || obj.LastModified.IsZero() {
		t.Fatalf("got %q size=%d etag=%s lm=%v", b, obj.Size, obj.ETag, obj.LastModified)
	}

	obj, err = c.Get(ctx, "sites/a/g1/my file.txt", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	obj.Body.Close()
	if last := f.paths[len(f.paths)-1]; last != "/pages/sites/a/g1/my%20file.txt" {
		t.Fatalf("path-style request path = %q", last)
	}

	obj, err = c.Get(ctx, "sites/a/g1/index.html", GetOptions{IfNoneMatch: `"etag-hello"`})
	if err != nil || !obj.NotModified || obj.Body != nil {
		t.Fatalf("conditional get: %+v %v", obj, err)
	}

	obj, err = c.Head(ctx, "sites/a/g1/index.html")
	if err != nil || obj.Size != 5 || obj.Body != nil {
		t.Fatalf("head: %+v %v", obj, err)
	}

	if _, err := c.Get(ctx, "sites/a/g1/nope", GetOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing get: %v", err)
	}
	if _, err := c.Head(ctx, "sites/a/g1/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing head: %v", err)
	}
	_, err = c.Get(ctx, "boom", GetOptions{})
	var se *Error
	if !errors.As(err, &se) || se.Status != 500 || se.Code != "InternalError" {
		t.Fatalf("server error: %v", err)
	}
}

// Dot segments in a key are sent percent-encoded-as-is, never resolved:
// the request path the server sees still has them.
func TestClientDoesNotResolveDotSegments(t *testing.T) {
	f := &fakeS3{t: t, objects: map[string]string{"/pages/secret": "x"}}
	c := newTestClient(t, f)
	_, err := c.Get(context.Background(), "sites/a/g1/../../../secret", GetOptions{})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want not found", err)
	}
	if got := f.paths[0]; got != "/pages/sites/a/g1/../../../secret" {
		t.Fatalf("request path = %q", got)
	}
}

func TestNewValidates(t *testing.T) {
	bad := []Config{
		{Endpoint: "garage:3900", Region: "r", AccessKey: "a", SecretKey: "s", Bucket: "b"},
		{Endpoint: "ftp://x", Region: "r", AccessKey: "a", SecretKey: "s", Bucket: "b"},
		{Endpoint: "http://x", Region: "r", AccessKey: "", SecretKey: "s", Bucket: "b"},
		{Endpoint: "http://x", Region: "r", AccessKey: "a", SecretKey: "s", Bucket: "a/b"},
	}
	for _, cfg := range bad {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) succeeded", cfg)
		}
	}
}

func TestClientList(t *testing.T) {
	var queries []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		// The signature must cover the query.
		at, err := time.Parse(amzDateFormat, r.Header.Get("X-Amz-Date"))
		if err != nil {
			t.Error(err)
		}
		want := authorization("AK", "SK", "garage", "GET", "/pages", r.URL.RawQuery, map[string]string{
			"host": r.Host, "x-amz-content-sha256": emptySHA256, "x-amz-date": r.Header.Get("X-Amz-Date"),
		}, emptySHA256, at)
		if r.URL.Path != "/pages" || r.Header.Get("Authorization") != want {
			t.Errorf("path %q, authorization %q, want %q", r.URL.Path, r.Header.Get("Authorization"), want)
		}
		if r.URL.Query().Get("prefix") == "sites/broken/" {
			io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>`)
			return
		}
		if r.URL.Query().Get("continuation-token") == "" {
			io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>a/b+c=</NextContinuationToken>`+
				`<Contents><Key>sites/a/g1/a &amp; b.txt</Key><Size>3</Size><LastModified>2026-12-07T10:00:00.000Z</LastModified></Contents></ListBucketResult>`)
			return
		}
		io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>sites/a/g1/z</Key></Contents></ListBucketResult>`)
	}))
	defer ts.Close()
	c, err := New(Config{Endpoint: ts.URL, Region: "garage", AccessKey: "AK", SecretKey: "SK", Bucket: "pages"})
	if err != nil {
		t.Fatal(err)
	}
	objs, err := c.List(context.Background(), "sites/a/g1/")
	if err != nil || len(objs) != 2 || objs[0].Key != "sites/a/g1/a & b.txt" || objs[0].Size != 3 ||
		objs[0].LastModified.IsZero() || objs[1].Key != "sites/a/g1/z" {
		t.Fatalf("List = %+v, %v", objs, err)
	}
	if want := "continuation-token=a%2Fb%2Bc%3D&list-type=2&max-keys=1000&prefix=sites%2Fa%2Fg1%2F"; queries[1] != want {
		t.Fatalf("second query = %q, want %q", queries[1], want)
	}
	if _, err := c.List(context.Background(), "sites/broken/"); err == nil {
		t.Fatal("a truncated listing without a token succeeded")
	}
}
