package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"teles3/internal/s3api"
	ui "teles3/internal/termui"
)

// runInit writes a settings file with fresh S3 keys, so nothing has to be
// typed by hand. It never overwrites one.
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:9000", "address the S3 server listens on (0.0.0.0:9000 for everyone)")
	publicURL := fs.String("public-url", "", "URL clients reach the server at, e.g. https://s3.example.uz")
	dataDir := fs.String("data-dir", "", "where metadata and sessions are kept (default ~/.local/share/megas3)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(*listen); err != nil {
		return fmt.Errorf("-listen: host:port ko'rinishida yozing, masalan 0.0.0.0:9000")
	}
	if err := s3api.ValidEndpoint(*publicURL); err != nil {
		return fmt.Errorf("-public-url: %w", err)
	}
	path := configPath()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s allaqachon bor: uni tahrirlang yoki boshidan boshlash uchun o'chiring", path)
	}
	keys := s3api.NewCredentials()
	f := &envFile{lines: []string{"# MegaS3 settings, written by `megas3 init`. MEGAS3_* environment variables override them."}}
	f.Set("MEGAS3_LISTEN", *listen)
	f.Set("MEGAS3_PUBLIC_URL", strings.TrimRight(*publicURL, "/"))
	f.Set("MEGAS3_ACCESS_KEY", keys.AccessKey)
	f.Set("MEGAS3_SECRET_KEY", keys.SecretKey)
	f.Set("MEGAS3_DATA_DIR", *dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := f.Write(path, 0o600); err != nil {
		return err
	}
	ui.OK("Sozlamalar yozildi: %s", ui.Value.Render(path))
	ui.Section("Keyingi qadamlar")
	ui.Hint("1. MEGA akkaunt qo'shing", "megas3 account add main")
	ui.Hint("2. Serverni ishga tushiring", "megas3 serve")
	ui.Hint("3. Ulanish ma'lumotlari", "megas3 connect")
	return nil
}

// runConnect shows how S3 clients connect.
func runConnect(cfg config) error {
	if err := cfg.checkServe(); err != nil {
		return fmt.Errorf("%w", err)
	}
	ui.Print(ui.Panel("Ulanish ma'lumotlari",
		[2]string{"Endpoint", cfg.endpoint()},
		[2]string{"Access key", cfg.AccessKey},
		[2]string{"Secret key", cfg.SecretKey},
		[2]string{"Region", cfg.Region},
	))
	// Commands stay outside the box: long lines would break its border, and
	// they copy cleanly this way.
	ui.Print("\n" + ui.Muted.Render("# mc"))
	fmt.Printf("mc alias set megas3 %s %s %s\n", cfg.endpoint(), cfg.AccessKey, cfg.SecretKey)
	ui.Print(ui.Muted.Render("# aws cli"))
	fmt.Printf("AWS_ACCESS_KEY_ID=%s AWS_SECRET_ACCESS_KEY=%s aws --endpoint-url %s s3 ls\n", cfg.AccessKey, cfg.SecretKey, cfg.endpoint())
	ui.Print(ui.Muted.Render("# boto3"))
	fmt.Printf("boto3.client(\"s3\", endpoint_url=%q, aws_access_key_id=%q, aws_secret_access_key=%q, region_name=%q)\n",
		cfg.endpoint(), cfg.AccessKey, cfg.SecretKey, cfg.Region)
	return nil
}
