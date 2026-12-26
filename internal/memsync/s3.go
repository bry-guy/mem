package memsync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/bry-guy/mem/internal/config"
)

// Bucket is the small part of S3 that sync needs.
type Bucket interface {
	Put(ctx context.Context, bucket, key string, body []byte) error
	Get(ctx context.Context, bucket, key string) ([]byte, error)
	// List returns keys under prefix that sort after startAfter, in order.
	List(ctx context.Context, bucket, prefix, startAfter string) ([]string, error)
	// Dirs returns the names directly under prefix that end in "/", without the slash.
	Dirs(ctx context.Context, bucket, prefix string) ([]string, error)
}

const maxObjectBytes = 64 << 20

type s3 struct{ c *minio.Client }

func NewS3(cfg config.SyncConfig) (Bucket, error) {
	id, secret, err := cfg.Credentials()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("sync: endpoint %q is not an http(s) URL", cfg.Endpoint)
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(id, secret, ""),
		Secure:       u.Scheme == "https",
		Region:       cfg.Region,
		BucketLookup: minio.BucketLookupPath,
		MaxRetries:   2,
	})
	if err != nil {
		return nil, err
	}
	return &s3{c}, nil
}

func (s *s3) Put(ctx context.Context, bucket, key string, body []byte) error {
	_, err := s.c.PutObject(ctx, bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{ContentType: "application/gzip"})
	return err
}

func (s *s3) Get(ctx context.Context, bucket, key string) ([]byte, error) {
	o, err := s.c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	b, err := io.ReadAll(io.LimitReader(o, maxObjectBytes+1))
	if err == nil && len(b) > maxObjectBytes {
		return nil, fmt.Errorf("object %s is larger than %d bytes", key, maxObjectBytes)
	}
	return b, err
}

func (s *s3) List(ctx context.Context, bucket, prefix, startAfter string) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out []string
	for o := range s.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, StartAfter: startAfter, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out = append(out, o.Key)
	}
	return out, ctx.Err()
}

func (s *s3) Dirs(ctx context.Context, bucket, prefix string) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out []string
	for o := range s.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if name, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, prefix), "/"); ok && name != "" {
			out = append(out, name)
		}
	}
	return out, ctx.Err()
}
