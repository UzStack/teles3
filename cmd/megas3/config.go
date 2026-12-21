package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type config struct {
	DataDir        string
	Listen         string
	AccessKey      string
	SecretKey      string
	Region         string
	Domain         string
	ChunkSize      int64
	Backend        string
	BackupInterval time.Duration
	MaxUploads     int
	Workers        int
	Copies         int // copies of each blob kept in different accounts
	LogLevel       slog.Level
	TLSCert        string
	TLSKey         string
	PublicURL      string
	CORSOrigins    []string
}

func envList(name string) []string {
	var out []string
	for _, v := range strings.Split(env(name, ""), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok && v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) (int, error) {
	v := env(name, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q raqam emas", name, v)
	}
	return n, nil
}

func envBool(name string) (bool, error) {
	v := env(name, "false")
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %q true yoki false bo'lishi kerak", name, v)
	}
	return b, nil
}

func defaultDataDir() string {
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return filepath.Join(v, "megas3")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "megas3-data"
	}
	return filepath.Join(home, ".local", "share", "megas3")
}

// loadConfig reads MEGAS3_* settings from the environment and the settings
// file (see configPath), the environment winning.
func loadConfig() (config, error) {
	var c config
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	add(applyConfigFile(configPath()))
	// The local zone may have been read before TZ came from the file.
	if tz := os.Getenv("TZ"); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			time.Local = loc
		}
	}
	var err error
	c.DataDir = env("MEGAS3_DATA_DIR", defaultDataDir())
	c.Listen = env("MEGAS3_LISTEN", "127.0.0.1:9000")
	c.AccessKey = env("MEGAS3_ACCESS_KEY", "")
	c.SecretKey = env("MEGAS3_SECRET_KEY", "")
	c.Region = env("MEGAS3_REGION", "us-east-1")
	c.Domain = env("MEGAS3_DOMAIN", "")
	c.Backend = env("MEGAS3_BACKEND", "mega")
	c.TLSCert = env("MEGAS3_TLS_CERT", "")
	c.TLSKey = env("MEGAS3_TLS_KEY", "")
	c.PublicURL = env("MEGAS3_PUBLIC_URL", "")
	c.CORSOrigins = envList("MEGAS3_CORS_ORIGINS")

	// A blob is one file in MEGA. Big files mean few files and API calls;
	// a free account still has room for many.
	chunkMB, err := envInt("MEGAS3_CHUNK_SIZE_MB", 1024)
	add(err)
	if chunkMB < 1 || chunkMB > 16384 {
		add(errors.New("MEGAS3_CHUNK_SIZE_MB 1 dan 16384 gacha bo'ladi"))
	}
	c.ChunkSize = int64(chunkMB) << 20

	c.BackupInterval, err = time.ParseDuration(env("MEGAS3_BACKUP_INTERVAL", "10m"))
	if err != nil {
		add(fmt.Errorf("MEGAS3_BACKUP_INTERVAL: %w", err))
	}
	c.MaxUploads, err = envInt("MEGAS3_MAX_UPLOADS", 4)
	add(err)
	c.Copies, err = envInt("MEGAS3_COPIES", 3)
	add(err)
	if c.Copies < 1 || c.Copies > 10 {
		add(errors.New("MEGAS3_COPIES 1 dan 10 gacha bo'ladi"))
	}
	c.Workers, err = envInt("MEGAS3_WORKERS", 6)
	add(err)
	if c.Workers < 1 || c.Workers > 32 {
		add(errors.New("MEGAS3_WORKERS 1 dan 32 gacha bo'ladi"))
	}
	if err := c.LogLevel.UnmarshalText([]byte(env("MEGAS3_LOG_LEVEL", "info"))); err != nil {
		add(fmt.Errorf("MEGAS3_LOG_LEVEL: %w", err))
	}
	switch c.Backend {
	case "mega", "disk":
	default:
		add(fmt.Errorf("MEGAS3_BACKEND mega yoki disk bo'ladi, %q emas", c.Backend))
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		add(errors.New("MEGAS3_TLS_CERT va MEGAS3_TLS_KEY ikkalasi birga yoziladi yoki ikkalasi ham bo'sh qoladi"))
	}
	return c, errors.Join(errs...)
}

func (c config) checkServe() error {
	var errs []error
	if c.AccessKey == "" || c.SecretKey == "" {
		errs = append(errs, errors.New("MEGAS3_ACCESS_KEY va MEGAS3_SECRET_KEY kerak (yaratish: megas3 init)"))
	}
	if c.SecretKey != "" && len(c.SecretKey) < 16 {
		errs = append(errs, errors.New("MEGAS3_SECRET_KEY kamida 16 belgi bo'ladi"))
	}
	if strings.ContainsAny(c.AccessKey, "/ ") {
		errs = append(errs, errors.New("MEGAS3_ACCESS_KEY da '/' va bo'shliq bo'lmaydi"))
	}
	return errors.Join(errs...)
}

// endpoint is the base URL clients reach the server at.
func (c config) endpoint() string {
	if c.PublicURL != "" {
		return strings.TrimRight(c.PublicURL, "/")
	}
	scheme := "http"
	if c.TLSCert != "" {
		scheme = "https"
	}
	return scheme + "://" + c.Listen
}

func (c config) metaPath() string { return filepath.Join(c.DataDir, "meta.db") }
