package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teles3/internal/meta"
	"teles3/internal/s3api"
)

func TestDescribeMessage(t *testing.T) {
	ctx := context.Background()
	store, err := meta.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	obj := meta.Object{Bucket: "media", Size: 2048, ETag: "abc", ModifiedAt: time.Now(),
		Headers: map[string]string{"Content-Type": "video/mp4", "x-amz-meta-caption": "izoh", "x-amz-meta-author": "men"}}
	if _, err := store.ImportObject(ctx, obj, `{"m":7,"in":true}`, func(int) string { return "videos/kino 1.mp4" }); err != nil {
		t.Fatal(err)
	}
	cfg := config{PublicURL: "https://s3.example.uz"}
	describe := describeMessage(cfg, store)

	text, err := describe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"media/videos/kino 1.mp4", "2.0 KiB (2048 bayt)", "video/mp4", "author: men", "Ochiq emas"} {
		if !strings.Contains(text, want) {
			t.Errorf("answer lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "izoh") {
		t.Error("caption must not be repeated")
	}

	if err := store.SetBucketPolicy(ctx, "media", s3api.PublicPolicy("media", []string{"videos/"})); err != nil {
		t.Fatal(err)
	}
	text, _ = describe(ctx, 7)
	if !strings.Contains(text, "https://s3.example.uz/media/videos/kino%201.mp4") {
		t.Errorf("public link missing:\n%s", text)
	}
	if text, _ := describe(ctx, 99); !strings.Contains(text, "tegishli emas") {
		t.Errorf("unknown message: %s", text)
	}
}
