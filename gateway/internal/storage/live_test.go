package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"agent-platform/gateway/internal/storage"
)

// TestLiveS3 runs the client against a real S3 server (Garage). It is
// skipped unless AP_TEST_S3_ENDPOINT, AP_TEST_S3_ACCESS_KEY,
// AP_TEST_S3_SECRET_KEY and AP_TEST_S3_BUCKET are set; AP_TEST_S3_REGION
// defaults to garage. It writes and deletes keys under "ap-live-test/".
func TestLiveS3(t *testing.T) {
	endpoint := os.Getenv("AP_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("AP_TEST_S3_ENDPOINT not set")
	}
	region := os.Getenv("AP_TEST_S3_REGION")
	if region == "" {
		region = "garage"
	}
	c, err := storage.NewS3(storage.S3Config{
		Endpoint: endpoint, Region: region,
		AccessKey: os.Getenv("AP_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("AP_TEST_S3_SECRET_KEY"),
		PartSize: 5 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := c.Bucket(os.Getenv("AP_TEST_S3_BUCKET"))
	ctx := context.Background()
	const base = "ap-live-test/"
	t.Cleanup(func() { storage.DeletePrefix(context.Background(), b, base) })

	odd := base + "sa:agents:x/a b+c=d&e,f;(g)!*'~ü.bin"
	if err := b.Put(ctx, odd, strings.NewReader("odd"), 3); err != nil {
		t.Fatalf("put odd key: %v", err)
	}
	rc, o, err := b.Get(ctx, odd)
	if err != nil {
		t.Fatalf("get odd key: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "odd" || o.Size != 3 {
		t.Fatalf("got %q size %d", got, o.Size)
	}

	big := make([]byte, 11<<20+7)
	for i := range big {
		big[i] = byte(i * 13)
	}
	if err := b.Put(ctx, base+"big", io.MultiReader(bytes.NewReader(big)), -1); err != nil {
		t.Fatalf("multipart put: %v", err)
	}
	rc, _, err = b.Get(ctx, base+"big")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, big) {
		t.Fatalf("multipart round trip: %d bytes", len(got))
	}
	h, err := b.Head(ctx, base+"big")
	if err != nil || h.Size != int64(len(big)) || h.LastModified.IsZero() {
		t.Fatalf("head: %+v %v", h, err)
	}

	for i := 0; i < 5; i++ {
		b.Put(ctx, base+"many/"+string(rune('a'+i))+"/f", strings.NewReader("x"), 1)
	}
	objs, prefixes, err := b.List(ctx, base+"many/", "/")
	if err != nil || len(objs) != 0 || len(prefixes) != 5 {
		t.Fatalf("list: %v %v %v", objs, prefixes, err)
	}
	if _, err := b.Head(ctx, base+"missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("head missing: %v", err)
	}
	if _, _, err := b.Get(ctx, base+"missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	n, err := storage.DeletePrefix(ctx, b, base)
	if err != nil || n != 7 {
		t.Fatalf("DeletePrefix: %d %v", n, err)
	}
	if objs, _, _ := b.List(ctx, base, ""); len(objs) != 0 {
		t.Fatalf("left %v", objs)
	}
}
