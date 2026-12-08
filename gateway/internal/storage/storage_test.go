package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"agent-platform/gateway/internal/storage"
	"agent-platform/gateway/internal/storage/s3test"
)

// The GET Object example from the AWS SigV4 documentation ("Signature
// Calculations for the Authorization Header: Transferring Payload in a
// Single Chunk").
func TestSignMatchesAWSExample(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	creds := storage.Credentials{
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Region:    "us-east-1",
	}
	storage.Sign(req, creds, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func newBucket(t *testing.T, partSize int) (*s3test.Server, storage.Bucket) {
	t.Helper()
	fake := s3test.New("b")
	t.Cleanup(fake.Close)
	return fake, fake.Client(partSize).Bucket("b")
}

func TestPutGetHeadDelete(t *testing.T) {
	fake, b := newBucket(t, 5<<20)
	ctx := context.Background()
	// Keys with characters that S3 encodes differently from Go's default.
	keys := []string{"plain.txt", "sa:agents:builder/a b+c=d&e,f;(g)!*'.bin", "dir/sub/üñí.html", "~tilde/x"}
	for i, k := range keys {
		data := bytes.Repeat([]byte{byte('a' + i)}, 100+i)
		if err := b.Put(ctx, k, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatalf("put %q: %v", k, err)
		}
		if got, _ := fake.Object("b", k); !bytes.Equal(got, data) {
			t.Fatalf("stored %q differs", k)
		}
		rc, o, err := b.Get(ctx, k)
		if err != nil {
			t.Fatalf("get %q: %v", k, err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, data) || o.Size != int64(len(data)) {
			t.Fatalf("get %q: %d bytes, size %d", k, len(got), o.Size)
		}
		h, err := b.Head(ctx, k)
		if err != nil || h.Size != int64(len(data)) || h.LastModified.IsZero() {
			t.Fatalf("head %q: %+v %v", k, h, err)
		}
	}
	if _, err := b.Head(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("head missing: %v", err)
	}
	if _, _, err := b.Get(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if err := b.Delete(ctx, keys[1]); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, keys[1]); err != nil {
		t.Fatalf("deleting a missing key: %v", err)
	}
	if _, ok := fake.Object("b", keys[1]); ok {
		t.Fatal("not deleted")
	}
	// Empty object.
	if err := b.Put(ctx, "empty", strings.NewReader(""), 0); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "empty2", strings.NewReader(""), -1); err != nil {
		t.Fatal(err)
	}
	if got, ok := fake.Object("b", "empty2"); !ok || len(got) != 0 {
		t.Fatal("empty unknown-length put")
	}
}

func TestPutUnknownLengthUsesMultipart(t *testing.T) {
	const part = 5 << 20
	fake, b := newBucket(t, part)
	ctx := context.Background()
	for _, size := range []int{10, part, part + 1, 2*part + 123} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i * 7)
		}
		// io.MultiReader hides the length, as a chunked request body would.
		if err := b.Put(ctx, "k", io.MultiReader(bytes.NewReader(data)), -1); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if got, _ := fake.Object("b", "k"); !bytes.Equal(got, data) {
			t.Fatalf("size %d: stored %d bytes", size, len(got))
		}
	}
	if fake.OpenUploads() != 0 {
		t.Fatal("uploads left open")
	}
}

type failingReader struct {
	r   io.Reader
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, f.err
	}
	return n, err
}

func TestFailedMultipartKeepsOldObjectAndAborts(t *testing.T) {
	const part = 5 << 20
	fake, b := newBucket(t, part)
	ctx := context.Background()
	if err := b.Put(ctx, "k", strings.NewReader("old"), 3); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("client went away")
	body := &failingReader{r: bytes.NewReader(make([]byte, 2*part+5)), err: boom}
	if err := b.Put(ctx, "k", body, -1); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if got, _ := fake.Object("b", "k"); string(got) != "old" {
		t.Fatalf("object replaced by a failed upload: %d bytes", len(got))
	}
	if fake.OpenUploads() != 0 {
		t.Fatal("failed upload not aborted")
	}
}

func TestListPaginatesAndRollsUp(t *testing.T) {
	fake, b := newBucket(t, 5<<20)
	fake.MaxKeys = 3
	ctx := context.Background()
	for _, k := range []string{"sites/a/current.json", "sites/a/g1/x", "sites/a/g1/y", "sites/a/g2/x",
		"sites/b/current.json", "sites/c/g/x", "other/z"} {
		fake.PutObject("b", k, []byte(k))
	}
	objs, prefixes, err := b.List(ctx, "sites/", "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 0 || strings.Join(prefixes, ",") != "sites/a/,sites/b/,sites/c/" {
		t.Fatalf("objs %v prefixes %v", objs, prefixes)
	}
	objs, prefixes, _ = b.List(ctx, "sites/a/", "/")
	if len(objs) != 1 || objs[0].Key != "sites/a/current.json" || strings.Join(prefixes, ",") != "sites/a/g1/,sites/a/g2/" {
		t.Fatalf("objs %v prefixes %v", objs, prefixes)
	}
	objs, _, _ = b.List(ctx, "sites/", "")
	if len(objs) != 6 {
		t.Fatalf("got %d objects", len(objs))
	}
	n, err := storage.DeletePrefix(ctx, b, "sites/a/")
	if err != nil || n != 4 {
		t.Fatalf("DeletePrefix = %d, %v", n, err)
	}
	if got := fake.Keys("b", ""); strings.Join(got, ",") != "other/z,sites/b/current.json,sites/c/g/x" {
		t.Fatalf("left %v", got)
	}
}

func TestBackendErrors(t *testing.T) {
	fake, b := newBucket(t, 5<<20)
	fake.Fail = func(method, key string) bool { return true }
	ctx := context.Background()
	err := b.Put(ctx, "k", strings.NewReader("x"), 1)
	var se *storage.S3Error
	if !errors.As(err, &se) || se.Status != 500 || se.Code != "InternalError" {
		t.Fatalf("err = %v", err)
	}
	if _, err := b.Head(ctx, "k"); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("head err = %v", err)
	}

	bad, err := storage.NewS3(storage.S3Config{Endpoint: fake.URL, Region: s3test.Region, AccessKey: s3test.AccessKey, SecretKey: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Fail = nil
	err = bad.Bucket("b").Put(ctx, "k", strings.NewReader("x"), 1)
	if !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("wrong secret: %v", err)
	}
}

func TestNewS3Validates(t *testing.T) {
	for _, ep := range []string{"", "garage:3900", "ftp://x", "http://u:p@x", "http://x/?a=b"} {
		if _, err := storage.NewS3(storage.S3Config{Endpoint: ep, Region: "garage", AccessKey: "a", SecretKey: "b"}); err == nil {
			t.Errorf("endpoint %q accepted", ep)
		}
	}
	if _, err := storage.NewS3(storage.S3Config{Endpoint: "http://x:3900", Region: "garage"}); err == nil {
		t.Error("missing keys accepted")
	}
}
