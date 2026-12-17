package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teles3/internal/meta"
)

func newChannelTest(t *testing.T) (*channelCommands, func(text string, replyTo int) string) {
	t.Helper()
	ctx := context.Background()
	store, err := meta.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	obj := meta.Object{Bucket: "inbox", Size: 2048, ETag: "abc", ModifiedAt: time.Now(),
		Headers: map[string]string{"Content-Type": "video/mp4", "x-amz-meta-caption": "izoh", "x-amz-meta-author": "men"}}
	if _, err := store.ImportObject(ctx, obj, `{"m":7,"in":true}`, func(int) string { return "kino 1.mp4" }); err != nil {
		t.Fatal(err)
	}
	c := &channelCommands{cfg: config{PublicURL: "https://s3.example.uz", AccessKey: "ak", SecretKey: "secretsecret1234", Region: "us-east-1"}, store: store}
	run := func(text string, replyTo int) string {
		t.Helper()
		answer, ok := c.run(ctx, text, replyTo)
		if !ok {
			t.Fatalf("%q not taken as a command", text)
		}
		return answer
	}
	return c, run
}

func mustContain(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("answer lacks %q:\n%s", w, text)
		}
	}
}

func TestChannelCommands(t *testing.T) {
	c, run := newChannelTest(t)
	ctx := context.Background()

	if _, ok := c.run(ctx, "salom hammaga", 0); ok {
		t.Fatal("chat text taken as a command")
	}
	stat := run("stat", 7)
	mustContain(t, stat, "kino 1.mp4", "2.0 KiB", "2 048 bayt", "video/mp4", "author", "Yopiq")
	if strings.Contains(stat, "izoh") {
		t.Error("caption repeated")
	}
	mustContain(t, run("stat", 99), "❌")

	mustContain(t, run("share download 24h", 7), "Muddati", "inbox/kino 1.mp4</code>", "X-Amz-Signature")
	mustContain(t, run("share upload inbox/new.bin", 0), "curl -T", "X-Amz-Expires=604800")
	mustContain(t, run("share download 30d", 7), "❌", "7 kun")

	mustContain(t, run("mb media", 0), "yaratildi")
	mustContain(t, run("cp media/videos/", 7), "Nusxalandi", "media/videos/kino 1.mp4", "alohida nusxa")
	mustContain(t, run(`mv "media/videos/kino 1.mp4" media/arxiv/`, 0), "Ko'chirildi")
	mustContain(t, run("ls media/", 0), "arxiv/", "1 ta")
	mustContain(t, run("ls", 0), "inbox/", "media/")
	mustContain(t, run("du media/", 0), "1 ta fayl")

	mustContain(t, run("public", 7), "Ochiq qilindi", "https://s3.example.uz/inbox/kino%201.mp4")
	mustContain(t, run("stat", 7), "Ochiq havola")
	mustContain(t, run("anonymous set download media/arxiv/", 0), "media/arxiv/*")
	mustContain(t, run("anonymous list", 0), "inbox/kino 1.mp4", "media/arxiv/*")
	// A reply means the message's own object, not the copy sharing it.
	mustContain(t, run("private", 7), "Yopildi", "inbox/kino 1.mp4")
	mustContain(t, run(`private "media/arxiv/kino 1.mp4"`, 0), "ochiq qoladi", "private media/arxiv/")
	mustContain(t, run(`cp "inbox/kino 1.mp4" "media/arxiv/kino 1.mp4" media/z/`, 0), "❌", "bitta joyga")
	mustContain(t, run("stat inbox/kino 1.mp4", 0), "❌") // unquoted space: two words
	mustContain(t, run(`stat "inbox/kino 1.mp4"`, 0), "Yopiq")
	mustContain(t, run("anonymous set upload media", 0), "❌")

	mustContain(t, run("rm media/arxiv/", 0), "❌", "rm -r --force")
	mustContain(t, run("rm -r --force media/arxiv/", 0), "O'chirildi")
	mustContain(t, run("rb media", 0), "Bucket o'chirildi")
	mustContain(t, run("rm", 7), "O'chirildi")
	mustContain(t, run("stat", 7), "❌")
	mustContain(t, run("/help", 0), "buyruqlari")
}

func TestSplitArgs(t *testing.T) {
	got, err := splitArgs(`cp "a b/c d.mp4"  x/ 'y z'`)
	if err != nil || len(got) != 4 || got[1] != "a b/c d.mp4" || got[3] != "y z" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := splitArgs(`cp "open`); err == nil {
		t.Fatal("unclosed quote accepted")
	}
}
