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

	"teles3/internal/s3api"
	"teles3/internal/telegram"
)

type config struct {
	APIID           int
	APIHash         string
	DataDir         string
	Listen          string
	AccessKey       string
	SecretKey       string
	Region          string
	Domain          string
	ChunkSize       int64
	ChannelTitle    string
	Backend         string
	BackupInterval  time.Duration
	DownloadWindows int
	MaxUploads      int
	UploadThreads   int
	LogLevel        slog.Level
	TLSCert         string
	TLSKey          string
	PublicURL       string
	PrimaryAccount  string
	HelperAccounts  []string
	BackupAccounts  []string
	BackupTitle     string
	CORSOrigins     []string
	InboxBucket     string
	BackupReads     bool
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
		return 0, fmt.Errorf("%s: %q is not a number", name, v)
	}
	return n, nil
}

func envBool(name string) (bool, error) {
	v := env(name, "false")
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not true or false", name, v)
	}
	return b, nil
}

func defaultDataDir() string {
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return filepath.Join(v, "teles3")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "teles3-data"
	}
	return filepath.Join(home, ".local", "share", "teles3")
}

// loadConfig reads TELES3_* settings from the environment and the settings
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
	c.APIID, err = envInt("TELES3_API_ID", 0)
	add(err)
	c.APIHash = env("TELES3_API_HASH", "")
	c.DataDir = env("TELES3_DATA_DIR", defaultDataDir())
	c.Listen = env("TELES3_LISTEN", "127.0.0.1:9000")
	c.AccessKey = env("TELES3_ACCESS_KEY", "")
	c.SecretKey = env("TELES3_SECRET_KEY", "")
	c.Region = env("TELES3_REGION", "us-east-1")
	c.Domain = env("TELES3_DOMAIN", "")
	c.ChannelTitle = env("TELES3_CHANNEL_TITLE", "TeleS3 Storage")
	c.Backend = env("TELES3_BACKEND", "telegram")
	c.TLSCert = env("TELES3_TLS_CERT", "")
	c.TLSKey = env("TELES3_TLS_KEY", "")
	c.PublicURL = env("TELES3_PUBLIC_URL", "")
	c.PrimaryAccount = env("TELES3_PRIMARY_ACCOUNT", "main")
	c.HelperAccounts = envList("TELES3_HELPER_ACCOUNTS")
	c.BackupAccounts = envList("TELES3_BACKUP_ACCOUNTS")
	c.BackupTitle = env("TELES3_BACKUP_CHANNEL_TITLE", "TeleS3 Backup")
	c.CORSOrigins = envList("TELES3_CORS_ORIGINS")
	c.BackupReads, err = envBool("TELES3_BACKUP_READS")
	add(err)
	// Set but empty turns the channel inbox off.
	c.InboxBucket = "inbox"
	if v, ok := os.LookupEnv("TELES3_INBOX_BUCKET"); ok {
		c.InboxBucket = strings.TrimSpace(v)
	}
	if c.InboxBucket != "" && !s3api.ValidBucketName(c.InboxBucket) {
		add(fmt.Errorf("TELES3_INBOX_BUCKET: %q is not a valid bucket name", c.InboxBucket))
	}

	chunkMB, err := envInt("TELES3_CHUNK_SIZE_MB", 512)
	add(err)
	if chunkMB < 1 || chunkMB > 2000 {
		add(errors.New("TELES3_CHUNK_SIZE_MB must be between 1 and 2000"))
	}
	c.ChunkSize = int64(chunkMB) << 20

	c.BackupInterval, err = time.ParseDuration(env("TELES3_BACKUP_INTERVAL", "10m"))
	if err != nil {
		add(fmt.Errorf("TELES3_BACKUP_INTERVAL: %w", err))
	}
	c.DownloadWindows, err = envInt("TELES3_DOWNLOAD_WINDOWS", 0)
	add(err)
	c.MaxUploads, err = envInt("TELES3_MAX_UPLOADS", 4)
	add(err)
	c.UploadThreads, err = envInt("TELES3_UPLOAD_THREADS", 0)
	add(err)
	if err := c.LogLevel.UnmarshalText([]byte(env("TELES3_LOG_LEVEL", "info"))); err != nil {
		add(fmt.Errorf("TELES3_LOG_LEVEL: %w", err))
	}
	switch c.Backend {
	case "telegram", "disk":
	default:
		add(fmt.Errorf("TELES3_BACKEND must be telegram or disk, not %q", c.Backend))
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		add(errors.New("set both TELES3_TLS_CERT and TELES3_TLS_KEY, or neither"))
	}
	return c, errors.Join(errs...)
}

func (c config) checkServe() error {
	var errs []error
	if c.AccessKey == "" || c.SecretKey == "" {
		errs = append(errs, errors.New("TELES3_ACCESS_KEY and TELES3_SECRET_KEY are required"))
	}
	if c.SecretKey != "" && len(c.SecretKey) < 16 {
		errs = append(errs, errors.New("TELES3_SECRET_KEY must be at least 16 characters"))
	}
	// Checked before anything is written: a failed first start must not leave
	// an empty database behind, which would block `teles3 restore`.
	if c.Backend == "telegram" && (c.APIID == 0 || c.APIHash == "") {
		errs = append(errs, errors.New("TELES3_API_ID and TELES3_API_HASH are required (get them at https://my.telegram.org)"))
	}
	if strings.ContainsAny(c.AccessKey, "/ ") {
		errs = append(errs, errors.New("TELES3_ACCESS_KEY must not contain '/' or spaces"))
	}
	return errors.Join(errs...)
}

func (c config) roles() telegram.Roles {
	return telegram.Roles{Primary: c.PrimaryAccount, Helpers: c.HelperAccounts, Backups: c.BackupAccounts,
		StorageTitle: c.ChannelTitle, BackupTitle: c.BackupTitle}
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
