package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnvFileKeepsCommentsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "teles3.env")
	in := "# my notes\nTELES3_API_ID=1\n\n#TELES3_LISTEN=0.0.0.0:9000\nTELES3_PUBLIC_URL=\"https://a.uz\"\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := readEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.Get("TELES3_PUBLIC_URL") != "https://a.uz" || f.Get("TELES3_LISTEN") != "" {
		t.Fatalf("get: %q %q", f.Get("TELES3_PUBLIC_URL"), f.Get("TELES3_LISTEN"))
	}
	f.Set("TELES3_API_ID", "2")
	f.Set("TELES3_PUBLIC_URL", "")
	f.Set("TELES3_ACCESS_KEY", "has space")
	f.setKept("TELES3_INBOX_BUCKET", "", "inbox")
	if err := f.Write(path, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	want := "# my notes\nTELES3_API_ID=2\n\n#TELES3_LISTEN=0.0.0.0:9000\nTELES3_ACCESS_KEY=\"has space\"\nTELES3_INBOX_BUCKET=\n"
	if string(got) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", got, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	f.setKept("TELES3_INBOX_BUCKET", "inbox", "inbox")
	if _, ok := f.lookup("TELES3_INBOX_BUCKET"); ok {
		t.Fatal("default value written")
	}
}

func TestApplyConfigFileEnvironmentWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "teles3.env")
	os.WriteFile(path, []byte("TELES3_REGION=from-file\nTELES3_DOMAIN=file.uz\nOTHER=x\n"), 0o600)
	t.Setenv("TELES3_REGION", "from-env")
	t.Setenv("TELES3_DOMAIN", "")
	os.Unsetenv("TELES3_DOMAIN")
	if err := applyConfigFile(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("TELES3_REGION") != "from-env" || os.Getenv("TELES3_DOMAIN") != "file.uz" || os.Getenv("OTHER") != "" {
		t.Fatalf("region=%q domain=%q other=%q", os.Getenv("TELES3_REGION"), os.Getenv("TELES3_DOMAIN"), os.Getenv("OTHER"))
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
