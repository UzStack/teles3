package main

import (
	"context"
	"errors"
	"net/url"

	"teles3/internal/meta"
	"teles3/internal/s3api"
)

// isPublic tells whether the bucket policy lets anyone read the key.
func isPublic(ctx context.Context, store *meta.Store, bucket, key string) (bool, error) {
	raw, err := store.BucketPolicy(ctx, bucket)
	if errors.Is(err, meta.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s3api.PublicRead(bucket, key, raw), nil
}

// objectURL is the plain (unsigned) URL of an object.
func objectURL(cfg config, bucket, key string) string {
	return cfg.endpoint() + (&url.URL{Path: "/" + bucket + "/" + key}).EscapedPath()
}
