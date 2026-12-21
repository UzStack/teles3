package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"teles3/internal/s3api"
	ui "teles3/internal/termui"
)

var apiHashPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// runInit writes a settings file with fresh S3 keys, so nothing has to be
// typed into it by hand. It never overwrites one.
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	apiID := fs.String("api-id", "", "Telegram API ID from my.telegram.org (asked if not given)")
	apiHash := fs.String("api-hash", "", "Telegram API hash from my.telegram.org (asked if not given)")
	listen := fs.String("listen", "127.0.0.1:9000", "address the S3 server listens on (0.0.0.0:9000 for everyone)")
	publicURL := fs.String("public-url", "", "URL clients reach the server at, e.g. https://s3.example.uz")
	dataDir := fs.String("data-dir", "", "where metadata and sessions are kept (default ~/.local/share/teles3)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(*listen); err != nil {
		return errors.New("-listen: host:port ko'rinishida yozing, masalan 0.0.0.0:9000")
	}
	if err := s3api.ValidEndpoint(*publicURL); err != nil {
		return fmt.Errorf("-public-url: %w", err)
	}
	path := configPath()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s allaqachon bor: uni tahrirlang yoki boshidan boshlash uchun o'chiring", path)
	}
	p := ui.NewPrompter()
	if *apiID == "" || *apiHash == "" {
		ui.Print(ui.Muted.Render("Telegram API kaliti: my.telegram.org → API development tools"))
	}
	if *apiID == "" {
		v, err := p.Ask("API ID:", false)
		if err != nil {
			return err
		}
		*apiID = v
	}
	if n, err := strconv.Atoi(*apiID); err != nil || n <= 0 {
		return errors.New("API ID raqam bo'ladi")
	}
	if *apiHash == "" {
		v, err := p.Ask("API hash:", false)
		if err != nil {
			return err
		}
		*apiHash = v
	}
	if !apiHashPattern.MatchString(*apiHash) {
		return errors.New("API hash 32 ta belgi: 0-9 va a-f")
	}

	keys := s3api.NewCredentials()
	f := &envFile{lines: []string{"# TeleS3 settings, written by `teles3 init`. TELES3_* environment variables override them."}}
	f.Set("TELES3_API_ID", *apiID)
	f.Set("TELES3_API_HASH", *apiHash)
	f.Set("TELES3_LISTEN", *listen)
	f.Set("TELES3_PUBLIC_URL", strings.TrimRight(*publicURL, "/"))
	f.Set("TELES3_ACCESS_KEY", keys.AccessKey)
	f.Set("TELES3_SECRET_KEY", keys.SecretKey)
	f.Set("TELES3_DATA_DIR", *dataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := f.Write(path, 0o600); err != nil {
		return err
	}
	ui.OK("Sozlamalar yozildi: %s", ui.Value.Render(path))
	ui.Section("Keyingi qadamlar")
	ui.Hint("1. Telegram akkauntga kiring", "teles3 login")
	ui.Hint("2. Serverni ishga tushiring", "teles3 serve")
	ui.Hint("3. Ulanish ma'lumotlari", "teles3 connect")
	return nil
}

// runConnect shows how S3 clients connect.
func runConnect(cfg config) error {
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return errors.New("S3 kalitlari yo'q: avval teles3 init")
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
	fmt.Printf("mc alias set teles3 %s %s %s\n", cfg.endpoint(), cfg.AccessKey, cfg.SecretKey)
	ui.Print(ui.Muted.Render("# aws cli"))
	fmt.Printf("AWS_ACCESS_KEY_ID=%s AWS_SECRET_ACCESS_KEY=%s aws --endpoint-url %s s3 ls\n", cfg.AccessKey, cfg.SecretKey, cfg.endpoint())
	ui.Print(ui.Muted.Render("# boto3"))
	fmt.Printf("boto3.client(\"s3\", endpoint_url=%q, aws_access_key_id=%q, aws_secret_access_key=%q, region_name=%q)\n",
		cfg.endpoint(), cfg.AccessKey, cfg.SecretKey, cfg.Region)
	return nil
}
