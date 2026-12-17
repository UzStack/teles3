// Command teles3 is an S3-compatible gateway that keeps object data in
// private channels of your own Telegram accounts.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"golang.org/x/term"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"teles3/internal/blob"
	"teles3/internal/meta"
	"teles3/internal/s3api"
	"teles3/internal/telegram"
)

const usage = `teles3 - Telegram ustidagi S3 server

Buyruqlar:
  teles3 [setup]                  O'rnatish ustasi va boshqaruv paneli (terminalda)
  teles3 login [nom]              Telegram akkauntga kirish (nom sukut bo'yicha: main)
  teles3 logout [nom]             Akkaunt sessiyasini yopish
  teles3 serve                    S3 serverni ishga tushirish
  teles3 presign [-expires 1h] [-method GET] bucket/kalit
                                  Vaqtinchalik havola (masalan video uchun)
  teles3 restore [-from nom] [-force]
                                  Metadata bazasini Telegram'dagi zaxiradan tiklash
  teles3 promote nom              Asosiy akkaunt yo'qolganda zaxira akkauntni asosiy qilish
  teles3 status                   Server, akkauntlar, bucketlar va zaxira holati
  teles3 public [ls]              Ochiq (havolasiz o'qiladigan) joylar
  teles3 public add bucket[/yo'l] Bucket, papka (oxiri /) yoki faylni ochiq qilish
  teles3 public rm bucket[/yo'l]  Ochiqlikni olib tashlash
  teles3 helper [ls]              Yordamchi akkauntlar
  teles3 helper add nom           Yordamchi akkaunt qo'shish (kerak bo'lsa login qiladi)
  teles3 helper rm nom            Yordamchi akkauntni olib tashlash
  teles3 backup [ls]              Faqat zaxira saqlovchi akkauntlar
  teles3 backup add nom           Zaxira akkaunt qo'shish (kerak bo'lsa login qiladi)
  teles3 backup rm nom            Zaxira akkauntni olib tashlash

Har bir akkaunt (asosiy, yordamchi, zaxira) o'zining "TeleS3 Backup" kanalida
har bir faylning nusxasini saqlaydi: Telegram forward qiladi, qayta yuklanmaydi.

Sozlamalar faylda (teles3 setup yozadi): serverda /etc/teles3/teles3.env,
aks holda ~/.config/teles3/teles3.env. TELES3_* muhit o'zgaruvchilari ustun turadi.
`

// exitCancelled tells the setup panel that the person left a form in a
// child command: not a failure to report.
const exitCancelled = 3

func main() {
	command := "setup"
	if len(os.Args) >= 2 {
		command = os.Args[1]
	} else if !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	// setup works before there is any valid configuration: it writes one.
	if command == "setup" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := runSetup(ctx)
		stop()
		if err != nil && !errors.Is(err, errCancelled) {
			failLine("%v", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	args := os.Args[2:]
	switch command {
	case "login":
		err = runLogin(ctx, cfg, accountArg(args, cfg.PrimaryAccount))
	case "logout":
		err = runLogout(ctx, cfg, accountArg(args, cfg.PrimaryAccount))
	case "serve":
		err = runServe(ctx, cfg, log)
	case "presign":
		err = runPresign(cfg, args)
	case "restore":
		err = runRestore(ctx, cfg, args)
	case "promote":
		err = runPromote(ctx, cfg, args)
	case "status":
		err = runStatus(ctx, cfg)
	case "public":
		err = runPublic(ctx, cfg, args)
	case "helper":
		err = helperRole.run(ctx, cfg, args)
	case "backup":
		err = backupRole.run(ctx, cfg, args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if errors.Is(err, errCancelled) {
		os.Exit(exitCancelled)
	}
	if err != nil {
		// serve logs for journald; commands talk to a person (or the panel).
		if command != "serve" {
			failLine("%s: %v", command, err)
		} else {
			log.Error(command+" failed", "err", err)
		}
		os.Exit(1)
	}
}

func accountArg(args []string, def string) string {
	if len(args) > 0 {
		return args[0]
	}
	return def
}

func tgConfig(cfg config) telegram.Config {
	return telegram.Config{APIID: cfg.APIID, APIHash: cfg.APIHash, DataDir: cfg.DataDir}
}

func runLogout(ctx context.Context, cfg config, name string) error {
	client, err := telegram.NewClient(tgConfig(cfg), name)
	if err != nil {
		return err
	}
	err = client.Run(ctx, func(ctx context.Context) error {
		if _, err := telegram.RequireAuth(ctx, client, name); err != nil {
			return err
		}
		_, err := client.API().AuthLogOut(ctx)
		return err
	})
	if err != nil {
		return err
	}
	if err := os.Remove(telegram.SessionPath(cfg.DataDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Printf("%q sessiyasi yopildi.\n", name)
	return nil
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
		return errors.New("usage: teles3 presign [-expires 1h] [-method GET] bucket/key")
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
	from := fs.String("from", "", "restore from this backup account's channel instead of the primary's")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := cfg.metaPath()
	if _, err := os.Stat(path); err == nil {
		if !*force {
			return fmt.Errorf("%s already exists; use `teles3 restore -force` to replace it", path)
		}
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
	name, title := cfg.PrimaryAccount, cfg.ChannelTitle
	if *from != "" {
		name, title = *from, cfg.BackupTitle
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	accounts, wait, err := telegram.StartAccounts(runCtx, tgConfig(cfg), []string{name}, slog.Default())
	defer wait()
	defer cancel()
	if err != nil {
		return err
	}
	acc := accounts[name]
	ch, ok, err := telegram.FindChannel(ctx, acc.API, title)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("account %s has no channel named %q that it created", name, title)
	}
	at, err := telegram.DownloadBackup(ctx, acc, ch, path)
	if err != nil {
		return err
	}
	fmt.Printf("Metadata tiklandi (%s holati): %s\n", at.Local().Format(time.DateTime), path)
	if *from != "" {
		fmt.Printf("Endi `teles3 promote %s` bilan bu akkauntni asosiy qiling.\n", *from)
	}
	return nil
}

// runPromote turns a backup account into the primary one after the primary
// account was lost. It only rewrites local metadata.
func runPromote(ctx context.Context, cfg config, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: teles3 promote <backup-account>")
	}
	name := args[0]
	store, err := meta.Open(cfg.metaPath())
	if err != nil {
		return err
	}
	defer store.Close()
	replica, err := store.Setting(ctx, "acct:"+name+":replica")
	if err != nil {
		return fmt.Errorf("account %s has no backup channel in the metadata: %w", name, err)
	}
	missing, err := store.Promote(ctx, name)
	if err != nil {
		return err
	}
	if err := store.SetSetting(ctx, "tg_channel", replica); err != nil {
		return err
	}
	if msg, err := store.Setting(ctx, "acct:"+name+":backup_msg"); err == nil {
		if err := store.SetSetting(ctx, "tg_backup_msg", msg); err != nil {
			return err
		}
	}
	// The channel inbox follows the old channel's position.
	if err := store.DeleteSetting(ctx, telegram.InboxPtsKey); err != nil {
		return err
	}
	for _, key := range []string{"replica", "storage", "backup_msg"} {
		if err := store.DeleteSetting(ctx, "acct:"+name+":"+key); err != nil {
			return err
		}
	}
	fmt.Printf("%q endi asosiy akkaunt. TELES3_PRIMARY_ACCOUNT=%s qiling va uni yordamchi/zaxira ro'yxatidan olib tashlang (teles3 helper rm / teles3 backup rm %s, yoki env).\n", name, name, name)
	if missing > 0 {
		fmt.Printf("Diqqat: %d ta blobning bu akkauntda nusxasi yo'q edi, ular o'qilmaydi.\n", missing)
	}
	return nil
}

func runServe(ctx context.Context, cfg config, log *slog.Logger) error {
	if err := cfg.checkServe(); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	store, err := meta.Open(cfg.metaPath())
	if err != nil {
		return err
	}
	defer store.Close()

	if cfg.Backend == "disk" {
		disk, err := blob.NewDisk(filepath.Join(cfg.DataDir, "blobs"))
		if err != nil {
			return err
		}
		log.Warn("disk backend: data is stored locally, not in Telegram", "dir", disk.Dir)
		go runGC(ctx, store, disk, log)
		return serveHTTP(ctx, cfg, log, s3api.New(serverConfig(cfg, log), store, disk))
	}
	if cfg.ChunkSize > telegram.MaxBlobSize {
		return fmt.Errorf("TELES3_CHUNK_SIZE_MB is larger than a Telegram document can be")
	}
	roles := cfg.roles()
	if roles.Helpers, err = helperRole.all(ctx, cfg, store); err != nil {
		return err
	}
	if roles.Backups, err = backupRole.all(ctx, cfg, store); err != nil {
		return err
	}
	if err := roles.Validate(); err != nil {
		return err
	}

	// The clients outlive the signal context so the final backup can still run.
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	accounts, wait, err := telegram.StartAccounts(runCtx, tgConfig(cfg), roles.All(), log)
	defer wait()
	defer cancelRun()
	if err != nil {
		return err
	}
	tgStore, err := telegram.Setup(runCtx, accounts, roles, store, telegram.StoreOptions{
		UploadThreads: cfg.UploadThreads, DownloadWindows: cfg.DownloadWindows, MaxUploads: cfg.MaxUploads,
		BackupReads: cfg.BackupReads, Logger: log,
	}, log)
	if err != nil {
		return err
	}
	log.Info("telegram ready", "primary", roles.Primary, "helpers", roles.Helpers, "backups", roles.Backups)
	if err := recordAccounts(ctx, store, accounts); err != nil {
		log.Warn("record account names", "err", err)
	}

	bk := &backuper{store: store, tg: tgStore, dir: cfg.DataDir, log: log}
	go runGC(ctx, store, tgStore, log)
	tgStore.RunReplicators(ctx)
	tgStore.RunInbox(ctx, telegram.InboxOptions{Bucket: cfg.InboxBucket, Command: (&channelCommands{cfg: cfg, store: store}).run})
	if cfg.InboxBucket != "" {
		log.Info("files posted to the storage channel go to a bucket", "bucket", cfg.InboxBucket)
	}
	if cfg.BackupInterval > 0 {
		go bk.loop(ctx, cfg.BackupInterval)
	}
	err = serveHTTP(ctx, cfg, log, s3api.New(serverConfig(cfg, log), store, tgStore))

	// The database stays on disk, so a slow Telegram (a flood wait on a pin)
	// must not hold a restart for minutes.
	finalCtx, cancel := context.WithTimeout(runCtx, time.Minute)
	defer cancel()
	if berr := bk.backupIfChanged(finalCtx); berr != nil {
		log.Error("final metadata backup failed", "err", berr)
	}
	return err
}

func serverConfig(cfg config, log *slog.Logger) s3api.Config {
	return s3api.Config{
		Credentials: s3api.Credentials{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey},
		Region:      cfg.Region,
		ChunkSize:   cfg.ChunkSize,
		Domain:      cfg.Domain,
		CORSOrigins: cfg.CORSOrigins,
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
