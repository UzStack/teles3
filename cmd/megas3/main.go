// Command megas3 is an S3-compatible gateway that keeps object data in
// one or more MEGA (mega.nz) accounts.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"

	"teles3/internal/blob"
	"teles3/internal/mega"
	"teles3/internal/meta"
	"teles3/internal/s3api"

	ui "teles3/internal/termui"
)

const usage = `megas3 - MEGA ustidagi S3 server

Boshlash:
  megas3 init [-listen 0.0.0.0:9000] [-public-url https://s3.example.uz]
                                  Sozlamalar faylini kalitlari bilan yaratish
  megas3 account add nom          MEGA akkaunt qo'shish (email va parol so'raladi)
  megas3 serve                    S3 serverni ishga tushirish
  megas3 connect                  Ulanish ma'lumotlari (mc, aws, boto3)

Akkauntlar:
  megas3 account [ls]             Akkauntlar va ulardagi bo'sh joy
  megas3 account login nom        Akkauntga qayta kirish (sessiya tugagan bo'lsa)
  megas3 account rm nom           Bo'sh akkauntni olib tashlash
  megas3 account import < f.json  Ro'yxatdan ko'p akkaunt: [{"mail":"…","password":"…"}]

Boshqaruv:
  megas3 status                   Server, akkauntlar, bucketlar va zaxira holati
  megas3 public [ls]              Ochiq (havolasiz o'qiladigan) joylar
  megas3 public add bucket[/yo'l] Bucket, papka (oxiri /) yoki faylni ochiq qilish
  megas3 public rm bucket[/yo'l]  Ochiqlikni olib tashlash
  megas3 presign [-expires 1h] [-method GET] bucket/kalit
                                  Vaqtinchalik havola (masalan video uchun)
  megas3 restore [-force]         Metadata bazasini MEGA'dagi zaxiradan tiklash

Fayllar bo'laklarga bo'linib, bo'sh joyi eng ko'p akkauntning "MegaS3"
papkasiga yuklanadi. Parol saqlanmaydi: faqat MEGA sessiyasi.

Sozlamalar: /etc/megas3/megas3.env bo'lsa o'sha, aks holda
~/.config/megas3/megas3.env. MEGAS3_* muhit o'zgaruvchilari ustun turadi.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		return
	}
	ui.SetAccent(lipgloss.Color("#D9272E")) // MEGA red
	command, args := os.Args[1], os.Args[2:]
	if command == "help" || command == "-h" || command == "--help" {
		fmt.Print(usage)
		return
	}
	// init works before there is any valid configuration: it writes one.
	if command == "init" {
		if err := runInit(args); err != nil {
			ui.Fail("init: %v", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := loadConfig()
	if err != nil {
		ui.Fail("config: %v", err)
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch command {
	case "account":
		err = runAccount(ctx, cfg, args)
	case "serve":
		err = runServe(ctx, cfg, log)
	case "connect":
		err = runConnect(cfg)
	case "presign":
		err = runPresign(cfg, args)
	case "restore":
		err = runRestore(ctx, cfg, args)
	case "status":
		err = runStatus(ctx, cfg)
	case "public":
		err = runPublic(ctx, cfg, args)
	default:
		ui.Fail("unknown command %q", command)
		fmt.Fprint(os.Stderr, "\n"+usage)
		os.Exit(2)
	}
	if err != nil {
		// serve logs for journald; commands talk to a person.
		if command == "serve" {
			log.Error(command+" failed", "err", err)
		} else {
			ui.Fail("%s: %v", command, err)
		}
		os.Exit(1)
	}
}

func runPresign(cfg config, args []string) error {
	fs := flag.NewFlagSet("presign", flag.ContinueOnError)
	expires := fs.Duration("expires", time.Hour, "how long the link works (max 168h)")
	method := fs.String("method", http.MethodGet, "HTTP method the link allows")
	if err := fs.Parse(args); err != nil {
		return err
	}
	bucket, key, ok := strings.Cut(fs.Arg(0), "/")
	if fs.NArg() != 1 || !ok || bucket == "" || key == "" {
		return errors.New("foydalanish: megas3 presign [-expires 1h] [-method GET] bucket/kalit")
	}
	if err := cfg.checkServe(); err != nil {
		return err
	}
	link, err := s3api.Presign(s3api.Credentials{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey}, cfg.Region, cfg.endpoint(),
		strings.ToUpper(*method), bucket, key, *expires, time.Now())
	if err != nil {
		return err
	}
	fmt.Println(link)
	return nil
}

func runRestore(ctx context.Context, cfg config, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	force := fs.Bool("force", false, "replace the existing local metadata database (it is kept as meta.db.bak-<time>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := cfg.metaPath()
	if _, err := os.Stat(path); err == nil && !*force {
		return fmt.Errorf("%s allaqachon bor; almashtirish uchun: megas3 restore -force", path)
	}
	names, err := mega.Accounts(cfg.DataDir)
	if err != nil {
		return err
	}
	store, failed, err := mega.Open(ctx, cfg.DataDir, names, mega.Options{Workers: cfg.Workers})
	if err != nil {
		return err
	}
	for name, ferr := range failed {
		ui.Warn("%s: %v", name, ferr)
	}
	tmp := path + ".restore"
	ui.Step("Eng yangi zaxira qidirilmoqda va yuklab olinmoqda")
	at, from, err := store.DownloadLatestBackup(ctx, tmp)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		backup := path + ".bak-" + time.Now().Format("20060102-150405")
		if err := os.Rename(path, backup); err != nil {
			return err
		}
		fmt.Println("Eski baza saqlandi:", backup)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ui.OK("Metadata tiklandi (%s holati, %q akkauntidan): %s", at.Local().Format(time.DateTime), from, path)
	return nil
}

func runServe(ctx context.Context, cfg config, log *slog.Logger) error {
	if err := cfg.checkServe(); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	if cfg.Backend == "disk" {
		store, err := meta.Open(cfg.metaPath())
		if err != nil {
			return err
		}
		defer store.Close()
		disk, err := blob.NewDisk(filepath.Join(cfg.DataDir, "blobs"))
		if err != nil {
			return err
		}
		log.Warn("disk backend: data is stored locally, not in MEGA", "dir", disk.Dir)
		go runGC(ctx, store, disk, log)
		return serveHTTP(ctx, cfg, log, s3api.New(serverConfig(cfg, log), store, disk))
	}

	// Accounts sign in before the database is created: a first start that
	// fails must not leave an empty database behind, which would block
	// `megas3 restore`.
	names, err := mega.Accounts(cfg.DataDir)
	if err != nil {
		return err
	}
	megaStore, failed, err := mega.Open(ctx, cfg.DataDir, names, mega.Options{Workers: cfg.Workers, MaxUploads: cfg.MaxUploads, Logger: log})
	if err != nil {
		return err
	}
	for name, ferr := range failed {
		log.Error("MEGA account left out: its files cannot be read until it signs in again", "account", name, "err", ferr)
	}
	store, err := meta.Open(cfg.metaPath())
	if err != nil {
		return err
	}
	defer store.Close()
	for _, u := range megaStore.Usage() {
		log.Info("MEGA account ready", "account", u.Name, "used", ui.Bytes(u.Used), "total", ui.Bytes(u.Total))
	}
	if err := recordAccounts(ctx, cfg, store, megaStore.Usage(), failed); err != nil {
		log.Warn("record accounts", "err", err)
	}
	go watchQuotas(ctx, cfg, store, megaStore, failed, log)

	bk := &backuper{store: store, mega: megaStore, dir: cfg.DataDir, log: log}
	go runGC(ctx, store, megaStore, log)
	go replicate(ctx, store, megaStore, cfg.Copies, log)
	if cfg.BackupInterval > 0 {
		go bk.loop(ctx, cfg.BackupInterval)
	}
	err = serveHTTP(ctx, cfg, log, s3api.New(serverConfig(cfg, log), store, megaStore))

	// The database stays on disk, so a slow MEGA must not hold a restart.
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if berr := bk.backupIfChanged(finalCtx); berr != nil {
		log.Error("final metadata backup failed", "err", berr)
	}
	return err
}

// watchQuotas reads the accounts' quotas again now and then: space used or
// freed in MEGA directly, and the numbers `megas3 status` shows.
func watchQuotas(ctx context.Context, cfg config, store *meta.Store, megaStore *mega.Store, failed map[string]error, log *slog.Logger) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := megaStore.RefreshQuotas(); err != nil {
			log.Warn("refresh MEGA quotas", "err", err)
		}
		if err := recordAccounts(ctx, cfg, store, megaStore.Usage(), failed); err != nil && ctx.Err() == nil {
			log.Warn("record accounts", "err", err)
		}
	}
}

func serverConfig(cfg config, log *slog.Logger) s3api.Config {
	return s3api.Config{
		Credentials: s3api.Credentials{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey},
		Region:      cfg.Region,
		ChunkSize:   cfg.ChunkSize,
		Domain:      cfg.Domain,
		CORSOrigins: cfg.CORSOrigins,
		ServerName:  "MegaS3",
		Logger:      log,
	}
}

func serveHTTP(ctx context.Context, cfg config, log *slog.Logger, handler http.Handler) error {
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		if cfg.TLSCert != "" {
			errc <- srv.ServeTLS(ln, cfg.TLSCert, cfg.TLSKey)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	log.Info("S3 server listening", "addr", ln.Addr().String(), "tls", cfg.TLSCert != "", "region", cfg.Region)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("forcing close of open connections", "err", err)
		return srv.Close()
	}
	return nil
}

// runGC deletes blobs nothing refers to any more.
func runGC(ctx context.Context, store *meta.Store, blobs blob.Store, log *slog.Logger) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		for {
			garbage, err := store.GarbageBlobs(ctx, 100)
			if err != nil || len(garbage) == 0 {
				if err != nil && ctx.Err() == nil {
					log.Error("gc: list garbage", "err", err)
				}
				break
			}
			refs := make([]string, len(garbage))
			for i, b := range garbage {
				refs[i] = b.Ref
			}
			if err := blobs.Delete(ctx, refs); err != nil {
				log.Error("gc: delete blobs", "err", err)
				break
			}
			if err := store.ForgetBlobs(ctx, garbage); err != nil {
				log.Error("gc: forget blobs", "err", err)
				break
			}
			log.Debug("gc: deleted blobs", "count", len(garbage))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
