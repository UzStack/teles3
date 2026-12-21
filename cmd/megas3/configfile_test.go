package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teles3/internal/mega"
)

func TestEnvFileKeepsCommentsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "megas3.env")
	in := "# my notes\nMEGAS3_WORKERS=1\n\n#MEGAS3_LISTEN=0.0.0.0:9000\nMEGAS3_PUBLIC_URL=\"https://a.uz\"\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := readEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.Get("MEGAS3_PUBLIC_URL") != "https://a.uz" || f.Get("MEGAS3_LISTEN") != "" {
		t.Fatalf("get: %q %q", f.Get("MEGAS3_PUBLIC_URL"), f.Get("MEGAS3_LISTEN"))
	}
	f.Set("MEGAS3_WORKERS", "2")
	f.Set("MEGAS3_PUBLIC_URL", "")
	f.Set("MEGAS3_ACCESS_KEY", "has space")
	if err := f.Write(path, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	want := "# my notes\nMEGAS3_WORKERS=2\n\n#MEGAS3_LISTEN=0.0.0.0:9000\nMEGAS3_ACCESS_KEY=\"has space\"\n"
	if string(got) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", got, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestApplyConfigFileEnvironmentWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "megas3.env")
	os.WriteFile(path, []byte("MEGAS3_REGION=from-file\nMEGAS3_DOMAIN=file.uz\nOTHER=x\n"), 0o600)
	t.Setenv("MEGAS3_REGION", "from-env")
	t.Setenv("MEGAS3_DOMAIN", "")
	os.Unsetenv("MEGAS3_DOMAIN")
	if err := applyConfigFile(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MEGAS3_REGION") != "from-env" || os.Getenv("MEGAS3_DOMAIN") != "file.uz" || os.Getenv("OTHER") != "" {
		t.Fatalf("region=%q domain=%q other=%q", os.Getenv("MEGAS3_REGION"), os.Getenv("MEGAS3_DOMAIN"), os.Getenv("OTHER"))
	}
	if err := applyConfigFile(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatal("a missing file is no error")
	}
}

func TestValidPublicURL(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "https://s3.a.uz": true, "http://1.2.3.4:9000/": true,
		"s3.a.uz": false, "ftp://a.uz": false, "https://a.uz/bucket": false} {
		if (validPublicURL(v) == nil) != ok {
			t.Errorf("%q: ok=%v", v, !ok)
		}
	}
}

func TestImportSkipsKnownAndBadEntries(t *testing.T) {
	dir := t.TempDir()
	if err := mega.SaveSession(dir, "m1", mega.Session{Email: "a@x.uz", SID: "s", Key: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	in := strings.NewReader(`[{"mail": "A@x.uz", "password": "p"}, {"mail": "bad", "password": "p"}]`)
	err := runImport(context.Background(), config{DataDir: dir}, in)
	if err == nil || !strings.Contains(err.Error(), "1 ta") {
		t.Fatalf("one bad entry must be reported: %v", err)
	}
	if names, _ := mega.Accounts(dir); len(names) != 1 {
		t.Fatalf("known email must not be added again: %v", names)
	}
	if err := runImport(context.Background(), config{DataDir: dir}, strings.NewReader("{")); err == nil {
		t.Fatal("broken JSON must fail")
	}
}
