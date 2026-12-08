// Package storage is the gateway's object storage: a small Bucket interface
// and an S3 implementation (Garage in production, path-style addressing).
package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound means the object does not exist.
var ErrNotFound = errors.New("object not found")

// Object describes a stored object.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// Bucket is one bucket of an object store.
type Bucket interface {
	// Put stores body under key, replacing any existing object only once
	// the whole body has been written. size is the exact body length, or -1
	// when unknown; either way the body is streamed, not held in memory
	// whole.
	Put(ctx context.Context, key string, body io.Reader, size int64) error
	// Get opens the object for reading. The caller closes the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, Object, error)
	// Head returns the object's metadata.
	Head(ctx context.Context, key string) (Object, error)
	// Delete removes the object. A missing object is not an error.
	Delete(ctx context.Context, key string) error
	// DeleteMany removes up to 1000 objects. Missing objects are not errors.
	DeleteMany(ctx context.Context, keys []string) error
	// List returns every object whose key starts with prefix. With a
	// non-empty delimiter, keys containing the delimiter after the prefix
	// are rolled up into common prefixes (each ending in the delimiter)
	// instead.
	List(ctx context.Context, prefix, delimiter string) ([]Object, []string, error)
}

// DeletePrefix removes every object under prefix and reports how many it
// removed.
func DeletePrefix(ctx context.Context, b Bucket, prefix string) (int, error) {
	objs, _, err := b.List(ctx, prefix, "")
	if err != nil {
		return 0, err
	}
	n := 0
	for len(objs) > 0 {
		batch := objs[:min(len(objs), 1000)]
		objs = objs[len(batch):]
		keys := make([]string, len(batch))
		for i, o := range batch {
			keys[i] = o.Key
		}
		if err := b.DeleteMany(ctx, keys); err != nil {
			return n, err
		}
		n += len(keys)
	}
	return n, nil
}
