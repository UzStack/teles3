package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"teles3/internal/meta"
	"teles3/internal/s3api"
)

// captionMeta is left out of stat answers: the caption is right above them.
const captionMeta = "x-amz-meta-caption"

// describeMessage answers a "stat" reply in the storage channel: where the
// file of a message is in S3 and what is known about it.
func describeMessage(cfg config, store *meta.Store) func(context.Context, int) (string, error) {
	return func(ctx context.Context, msgID int) (string, error) {
		objects, err := store.ObjectsByMessage(ctx, msgID)
		if err != nil {
			return "", err
		}
		if len(objects) == 0 {
			return "Bu xabar S3'dagi hech qaysi faylga tegishli emas.", nil
		}
		parts := make([]string, 0, len(objects))
		for _, obj := range objects {
			text, err := describeObject(ctx, cfg, store, obj)
			if err != nil {
				return "", err
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, "\n\n"), nil
	}
}

func describeObject(ctx context.Context, cfg config, store *meta.Store, obj meta.Object) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "📄 %s/%s\n", obj.Bucket, obj.Key)
	fmt.Fprintf(&b, "Hajmi: %s (%d bayt)\n", humanBytes(obj.Size), obj.Size)
	contentType := obj.Headers["Content-Type"]
	if contentType == "" {
		contentType = "binary/octet-stream"
	}
	fmt.Fprintf(&b, "Turi: %s\n", contentType)
	fmt.Fprintf(&b, "Sana: %s\n", obj.ModifiedAt.Format("2006-01-02 15:04 MST"))
	fmt.Fprintf(&b, "ETag: %s\n", obj.ETag)
	if len(obj.Blobs) > 1 {
		fmt.Fprintf(&b, "Bo'laklar: %d ta (bu xabar ulardan biri)\n", len(obj.Blobs))
	}

	var extra []string
	for name, v := range obj.Headers {
		switch {
		case name == captionMeta, name == "Content-Type", strings.HasPrefix(name, "teles3-"):
		case strings.HasPrefix(name, "x-amz-meta-"):
			extra = append(extra, strings.TrimPrefix(name, "x-amz-meta-")+": "+v)
		default:
			extra = append(extra, name+": "+v)
		}
	}
	for k, v := range obj.Tags {
		extra = append(extra, "teg "+k+": "+v)
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		b.WriteString("Metadata:\n  " + strings.Join(extra, "\n  ") + "\n")
	}

	public, err := isPublic(ctx, store, obj.Bucket, obj.Key)
	if err != nil {
		return "", err
	}
	if public {
		b.WriteString("🌐 Ochiq havola: " + objectURL(cfg, obj.Bucket, obj.Key))
	} else {
		fmt.Fprintf(&b, "🔒 Ochiq emas. Vaqtinchalik havola: teles3 presign %s/%s", obj.Bucket, obj.Key)
	}
	return b.String(), nil
}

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

func objectURL(cfg config, bucket, key string) string {
	return cfg.endpoint() + (&url.URL{Path: "/" + bucket + "/" + key}).EscapedPath()
}
