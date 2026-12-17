package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"teles3/deploy"
	"teles3/internal/s3api"
)

const (
	serviceUser      = "teles3"
	serviceName      = "teles3"
	serviceDataDir   = "/var/lib/teles3"
	installedBinary  = "/usr/local/bin/teles3"
	adminWrapperPath = "/usr/local/sbin/teles3"
	unitPath         = "/etc/systemd/system/teles3.service"
)

var apiHashPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// setup is the interactive installer and control panel. As root on a
// systemd host it manages a service install; otherwise the user's own
// settings. Anything touching the data runs as a child `teles3` command,
// as the service user on a server, so files keep their owner.
type setup struct {
	ctx    context.Context
	system bool
	path   string
	file   *envFile
}

func runSetup(ctx context.Context) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("setup needs a terminal: run it in an interactive shell (ssh -t ...)")
	}
	s := &setup{ctx: ctx, path: configPath()}
	if os.Geteuid() == 0 && runtime.GOOS == "linux" && hasSystemd() {
		s.system, s.path = true, systemConfigPath
	}
	f, err := readEnvFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		f = &envFile{lines: []string{"# TeleS3 settings, written by `teles3 setup`."}}
	case err != nil:
		return err
	}
	s.file = f
	if !s.configured() {
		screen("")
		if err := s.install(); err != nil {
			return err
		}
	}
	return s.panel()
}

func hasSystemd() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

func (s *setup) configured() bool {
	for _, k := range []string{"TELES3_API_ID", "TELES3_API_HASH", "TELES3_ACCESS_KEY", "TELES3_SECRET_KEY"} {
		if s.file.Get(k) == "" {
			return false
		}
	}
	return true
}

// config is the configuration the settings file describes now.
func (s *setup) config() (config, error) {
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "TELES3_") {
			os.Unsetenv(k)
		}
	}
	os.Setenv("TELES3_CONFIG", s.path)
	return loadConfig()
}

func (s *setup) save() error {
	perm := os.FileMode(0o600)
	if s.system {
		perm = 0o640
	}
	if err := s.file.Write(s.path, perm); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	if !s.system {
		return nil
	}
	// The service reads the file as its own group; only root may change it.
	gid, err := serviceGID()
	if err != nil {
		return err
	}
	if err := os.Chown(filepath.Dir(s.path), 0, gid); err != nil {
		return err
	}
	return os.Chown(s.path, 0, gid)
}

func serviceGID() (int, error) {
	u, err := user.Lookup(serviceUser)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Gid)
}

// teles3 prepares a child teles3 command with these settings.
func (s *setup) teles3(args ...string) *exec.Cmd {
	if s.system {
		cmd := exec.CommandContext(s.ctx, "runuser", append([]string{"-u", serviceUser, "--", installedBinary}, args...)...)
		cmd.Env = append(os.Environ(), "TELES3_CONFIG="+s.path)
		return cmd
	}
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	cmd := exec.CommandContext(s.ctx, self, args...)
	cmd.Env = append(os.Environ(), "TELES3_CONFIG="+s.path)
	return cmd
}

func (s *setup) run(args ...string) error {
	cmd := s.teles3(args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == exitCancelled {
		return errCancelled
	}
	if err != nil {
		return fmt.Errorf("teles3 %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func (s *setup) lines(args ...string) ([]string, error) {
	var stderr bytes.Buffer
	cmd := s.teles3(args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stderr.String()), "✗")); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("teles3 %s: %w", strings.Join(args, " "), err)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, sc.Err()
}

// --- first install ---

func (s *setup) install() error {
	where := "Sozlamalar sizning foydalanuvchingizda saqlanadi: " + s.path
	if s.system {
		where = "Server sifatida o'rnatiladi: systemd xizmati, " + serviceDataDir + ", " + systemConfigPath
	}
	if err := runFormEsc("chiqish", huh.NewGroup(huh.NewNote().
		Title("Xush kelibsiz! TeleS3 ni sozlaymiz").
		Description(where+"\n\nKerak bo'ladi:\n• my.telegram.org dan API ID va API hash\n• Telegram akkaunt (telefon raqam va kod)\n\nIstalgan paytda Esc bilan chiqish mumkin.").
		Next(true).NextLabel("Boshlash"))); err != nil {
		return err
	}
	screen("")
	if err := s.askSettings(true); err != nil {
		return err
	}
	if s.system {
		if err := s.installService(); err != nil {
			return err
		}
	} else if err := s.save(); err != nil {
		return err
	}
	okLine("Sozlamalar saqlandi: %s", s.path)

	restore := false
	if err := runFormEsc("bekor qilish", huh.NewGroup(huh.NewSelect[bool]().
		Title("Ombor").
		Options(
			huh.NewOption("Yangi ombor ochish", false),
			huh.NewOption("Telegram'dagi zaxiradan tiklash (oldin o'rnatilgan bo'lsa)", true),
		).Value(&restore))); err != nil {
		return err
	}
	primary := s.file.Get("TELES3_PRIMARY_ACCOUNT")
	if primary == "" {
		primary = "main"
	}
	lipgloss.Println(styleTitle.Render("\nTelegram akkauntga kirish (" + primary + ")"))
	if err := s.run("login", primary); err != nil {
		return err
	}
	if restore {
		if err := s.run("restore"); err != nil {
			return err
		}
	}
	if s.system {
		if err := s.startService(true); err != nil {
			return err
		}
	} else {
		warnLine("Serverni ishga tushirish: %s", styleValue.Render("teles3 serve"))
	}
	return s.showConnection()
}

// askSettings edits the main settings; first also picks the S3 keys.
func (s *setup) askSettings(first bool) error {
	f := s.file
	apiID, apiHash := f.Get("TELES3_API_ID"), f.Get("TELES3_API_HASH")
	publicURL, listen := f.Get("TELES3_PUBLIC_URL"), f.Get("TELES3_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:9000"
	}
	inbox := "inbox"
	if k, ok := f.lookup("TELES3_INBOX_BUCKET"); ok {
		inbox = k
	}
	backupReads, _ := strconv.ParseBool(f.Get("TELES3_BACKUP_READS"))
	autoKeys := true
	accessKey, secretKey := f.Get("TELES3_ACCESS_KEY"), f.Get("TELES3_SECRET_KEY")

	groups := []*huh.Group{
		huh.NewGroup(
			huh.NewInput().Title("Telegram API ID").
				Description("my.telegram.org → API development tools").
				Value(&apiID).Validate(func(v string) error {
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err != nil || n <= 0 {
					return errors.New("API ID raqam bo'ladi")
				}
				return nil
			}),
			huh.NewInput().Title("Telegram API hash").
				Description("Shu sahifadagi 32 belgili kod").
				Value(&apiHash).Validate(func(v string) error {
				if !apiHashPattern.MatchString(strings.TrimSpace(v)) {
					return errors.New("API hash 32 ta belgi: 0-9 va a-f")
				}
				return nil
			}),
		).Title("1. Telegram API"),
		huh.NewGroup(
			huh.NewInput().Title("Ochiq manzil (ixtiyoriy)").
				Description("Mijozlar ulanadigan URL, masalan https://s3.example.uz. Bo'sh: tinglash manzili").
				Placeholder("https://s3.example.uz").
				Value(&publicURL).Validate(validPublicURL),
			huh.NewInput().Title("Tinglash manzili").
				Description("Faqat shu server (nginx orqasida): 127.0.0.1:9000 · Hamma uchun: 0.0.0.0:9000").
				Value(&listen).Validate(func(v string) error {
				if _, _, err := net.SplitHostPort(strings.TrimSpace(v)); err != nil {
					return errors.New("host:port ko'rinishida yozing")
				}
				return nil
			}),
		).Title("2. Tarmoq"),
	}
	if first {
		groups = append(groups,
			huh.NewGroup(huh.NewSelect[bool]().
				Title("S3 kalitlari").
				Description("mc, aws, boto3 kabi dasturlar shu kalitlar bilan ulanadi").
				Options(huh.NewOption("Avtomatik yaratilsin (tavsiya)", true), huh.NewOption("O'zim kiritaman", false)).
				Value(&autoKeys)).Title("3. S3 kalitlari"),
			huh.NewGroup(
				huh.NewInput().Title("Access key").Value(&accessKey).Validate(func(v string) error {
					if len(strings.TrimSpace(v)) < 3 || strings.ContainsAny(v, "/ ") {
						return errors.New("kamida 3 belgi, / va bo'shliqsiz")
					}
					return nil
				}),
				huh.NewInput().Title("Secret key").EchoMode(huh.EchoModePassword).Value(&secretKey).Validate(func(v string) error {
					if len(v) < 16 {
						return errors.New("kamida 16 belgi")
					}
					return nil
				}),
			).Title("3. S3 kalitlari").WithHideFunc(func() bool { return autoKeys }),
		)
	}
	groups = append(groups, huh.NewGroup(
		huh.NewInput().Title("Kanalga tashlangan fayllar bucketi").
			Description("Kanalga qo'lda tashlangan fayllar shu bucketga tushadi. Bo'sh: o'chiq").
			Value(&inbox).Validate(func(v string) error {
			if v = strings.TrimSpace(v); v != "" && !s3api.ValidBucketName(v) {
				return errors.New("3–63 ta kichik harf, raqam, - va .")
			}
			return nil
		}),
	).Title("4. Telegram kanal"))
	if !first {
		groups = append(groups, huh.NewGroup(huh.NewConfirm().
			Title("Zaxira akkauntlar yuklab olishda qatnashsinmi?").
			Description("Yo'q: ular faqat nusxa saqlaydi, asosiy kanal fayl bera olmasagina ishlatiladi.\nHa: har bir yuklab olishni teng bo'lishadi, tezroq bo'ladi").
			Affirmative("Ha").Negative("Yo'q, faqat zaxira").Value(&backupReads)).Title("5. Zaxira akkauntlar"))
	}
	escAction := "orqaga (saqlanmaydi)"
	if first {
		escAction = "bekor qilish"
	}
	if err := runFormEsc(escAction, groups...); err != nil {
		return err
	}

	f.Set("TELES3_API_ID", strings.TrimSpace(apiID))
	f.Set("TELES3_API_HASH", strings.TrimSpace(apiHash))
	f.Set("TELES3_PUBLIC_URL", strings.TrimRight(strings.TrimSpace(publicURL), "/"))
	f.Set("TELES3_LISTEN", strings.TrimSpace(listen))
	f.setKept("TELES3_INBOX_BUCKET", strings.TrimSpace(inbox), "inbox")
	if backupReads {
		f.Set("TELES3_BACKUP_READS", "true")
	} else {
		f.Set("TELES3_BACKUP_READS", "")
	}
	if first {
		if autoKeys {
			accessKey, secretKey = newKeys()
		}
		f.Set("TELES3_ACCESS_KEY", strings.TrimSpace(accessKey))
		f.Set("TELES3_SECRET_KEY", secretKey)
		if s.system {
			f.Set("TELES3_DATA_DIR", serviceDataDir)
		}
	}
	return nil
}

func validPublicURL(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return errors.New("https://s3.example.uz ko'rinishida, yo'lsiz")
	}
	return nil
}

func newKeys() (access, secret string) {
	return rand.Text()[:20], rand.Text() + rand.Text()
}

// lookup tells whether the key is set, even to nothing.
func (f *envFile) lookup(key string) (string, bool) {
	for _, l := range f.lines {
		if k, v, ok := parseEnvLine(l); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// setKept writes a setting whose empty value means something (off): the
// default is left out, anything else is written, even empty.
func (f *envFile) setKept(key, value, def string) {
	if value == def {
		f.Set(key, "")
		return
	}
	f.Set(key, value)
	if value == "" {
		f.lines = append(f.lines, key+"=")
	}
}

// installService puts the server in place: user, folders, settings, binary,
// admin wrapper and systemd unit. Running it again updates them.
func (s *setup) installService() error {
	steps := []struct {
		title string
		do    func() error
	}{
		{"Xizmat foydalanuvchisi (" + serviceUser + ")", ensureServiceUser},
		{"Ma'lumotlar papkasi " + serviceDataDir, ensureDataDir},
		{"Sozlamalar " + systemConfigPath, s.save},
		{"Dastur " + installedBinary, installBinary},
		{"Boshqaruv buyrug'i " + adminWrapperPath, func() error { return writeIfChanged(adminWrapperPath, deploy.AdminWrapper, 0o755) }},
		{"systemd xizmati", installUnit},
	}
	for _, st := range steps {
		if err := st.do(); err != nil {
			failLine("%s: %v", st.title, err)
			return err
		}
		okLine("%s", st.title)
	}
	return nil
}

func ensureServiceUser() error {
	if _, err := user.Lookup(serviceUser); err == nil {
		return nil
	}
	shell := "/usr/sbin/nologin"
	if _, err := os.Stat(shell); err != nil {
		shell = "/bin/false"
	}
	out, err := exec.Command("useradd", "--system", "--home-dir", serviceDataDir, "--shell", shell, serviceUser).CombinedOutput()
	if err != nil {
		return fmt.Errorf("useradd: %v %s", err, out)
	}
	return nil
}

func ensureDataDir() error {
	u, err := user.Lookup(serviceUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if err := os.MkdirAll(serviceDataDir, 0o700); err != nil {
		return err
	}
	return os.Chown(serviceDataDir, uid, gid)
}

func installBinary() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return err
	}
	if self == installedBinary {
		return nil
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(installedBinary), ".teles3-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), installedBinary)
}

func writeIfChanged(path, content string, perm os.FileMode) error {
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return nil
	}
	return os.WriteFile(path, []byte(content), perm)
}

func installUnit() error {
	if err := writeIfChanged(unitPath, deploy.Unit, 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", serviceName}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v %s", args[0], err, out)
		}
	}
	return nil
}

// startService (re)starts the service and waits until it answers.
func (s *setup) startService(fresh bool) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	verb, title := "restart", "Server qayta ishga tushirilmoqda"
	if fresh {
		verb, title = "start", "Server ishga tushirilmoqda"
	}
	err = spin(s.ctx, title, func(ctx context.Context) error {
		if out, err := exec.CommandContext(ctx, "systemctl", verb, serviceName).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v %s", verb, err, out)
		}
		// The first start creates channels and copies backups: allow time.
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if _, up := serverState(ctx, cfg); up {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		return errors.New("server javob bermadi: Loglar bo'limiga qarang")
	})
	if err != nil {
		failLine("%v", err)
		return err
	}
	okLine("Server ishlayapti: %s", cfg.endpoint())
	return nil
}

// --- control panel ---

type panelAction string

const (
	actStatus     panelAction = "status"
	actConnect    panelAction = "connect"
	actAccounts   panelAction = "accounts"
	actPublic     panelAction = "public"
	actSettings   panelAction = "settings"
	actKeys       panelAction = "keys"
	actRestart    panelAction = "restart"
	actLogs       panelAction = "logs"
	actExit       panelAction = "exit"
	actBack       panelAction = "back"
	actAddHelper  panelAction = "add-helper"
	actAddBackup  panelAction = "add-backup"
	actRemoveAcct panelAction = "remove-account"
	actListAccts  panelAction = "list-accounts"
	actOpen       panelAction = "open"
	actClose      panelAction = "close"
	actListPublic panelAction = "list-public"
)

func (s *setup) panel() error {
	for {
		cfg, err := s.config()
		if err != nil {
			return err
		}
		state, up := serverState(s.ctx, cfg)
		dot := styleGood.Render("●")
		if !up {
			dot = styleBad.Render("●")
		}
		header := dot + " " + state + styleMuted.Render("  ·  "+cfg.endpoint())
		screen("")

		var choice panelAction
		options := []huh.Option[panelAction]{
			huh.NewOption("📊  Holat: akkauntlar, bucketlar, zaxira", actStatus),
			huh.NewOption("🔌  Ulanish ma'lumotlari (mc, aws, boto3)", actConnect),
			huh.NewOption("👥  Akkauntlar: yordamchi va zaxira", actAccounts),
			huh.NewOption("🌐  Ochiq (public) joylar", actPublic),
			huh.NewOption("⚙️   Sozlamalar", actSettings),
			huh.NewOption("🔑  S3 kalitlarini yangilash", actKeys),
		}
		if s.system {
			label := "🔄  Serverni qayta ishga tushirish"
			if !up {
				label = "▶️   Serverni ishga tushirish"
			}
			options = append(options, huh.NewOption(label, actRestart), huh.NewOption("📜  Loglar", actLogs))
		}
		options = append(options, huh.NewOption("🚪  Chiqish", actExit))
		err = runFormEsc("chiqish", huh.NewGroup(huh.NewSelect[panelAction]().
			Title("Boshqaruv paneli").Description(header).
			Options(options...).Value(&choice)))
		if errors.Is(err, errCancelled) || choice == actExit {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.do(choice, up); err != nil && !errors.Is(err, errCancelled) {
			failLine("%v", err)
			if err := waitEnter(); err != nil {
				return err
			}
		}
	}
}

func (s *setup) do(a panelAction, up bool) error {
	screen("")
	switch a {
	case actStatus:
		if err := s.run("status"); err != nil {
			return err
		}
		return waitEnter()
	case actConnect:
		return s.showConnection()
	case actAccounts:
		return s.accounts()
	case actPublic:
		return s.public()
	case actSettings:
		if err := s.askSettings(false); err != nil {
			return err
		}
		if err := s.save(); err != nil {
			return err
		}
		okLine("Sozlamalar saqlandi")
		return s.offerRestart()
	case actKeys:
		return s.rotateKeys()
	case actRestart:
		return s.restart(!up)
	case actLogs:
		cmd := exec.CommandContext(s.ctx, "journalctl", "-u", serviceName, "-n", "40", "--no-pager", "-o", "short-iso")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}
		return waitEnter()
	}
	return nil
}

func (s *setup) showConnection() error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	lipgloss.Println(panel("Ulanish ma'lumotlari",
		[2]string{"Endpoint", cfg.endpoint()},
		[2]string{"Access key", cfg.AccessKey},
		[2]string{"Secret key", cfg.SecretKey},
		[2]string{"Region", cfg.Region},
	))
	// Commands stay outside the box: long lines would break its border, and
	// they copy cleanly from a terminal this way.
	lipgloss.Println("\n" + styleMuted.Render("# mc"))
	fmt.Printf("mc alias set teles3 %s %s %s\n", cfg.endpoint(), cfg.AccessKey, cfg.SecretKey)
	lipgloss.Println(styleMuted.Render("# aws cli"))
	fmt.Printf("AWS_ACCESS_KEY_ID=%s AWS_SECRET_ACCESS_KEY=%s aws --endpoint-url %s s3 ls\n", cfg.AccessKey, cfg.SecretKey, cfg.endpoint())
	lipgloss.Println(styleMuted.Render("# boto3"))
	fmt.Printf("boto3.client(\"s3\", endpoint_url=%q, aws_access_key_id=%q, aws_secret_access_key=%q, region_name=%q)\n\n",
		cfg.endpoint(), cfg.AccessKey, cfg.SecretKey, cfg.Region)
	return waitEnter()
}

func (s *setup) offerRestart() error {
	if !s.system {
		warnLine("O'zgarish %s qayta ishga tushganda kuchga kiradi", styleValue.Render("teles3 serve"))
		return waitEnter()
	}
	now := true
	if err := runForm(huh.NewGroup(huh.NewConfirm().
		Title("Server qayta ishga tushirilsinmi?").
		Description("O'zgarish shundan keyin kuchga kiradi").
		Affirmative("Ha, hozir").Negative("Keyinroq").Value(&now))); err != nil {
		return err
	}
	if !now {
		return nil
	}
	return s.restart(false)
}

func (s *setup) restart(fresh bool) error {
	if !fresh {
		cfg, err := s.config()
		if err != nil {
			return err
		}
		if n := activeConnections(cfg.Listen); n > 0 {
			ok := false
			if err := runForm(huh.NewGroup(huh.NewConfirm().
				Title(fmt.Sprintf("Hozir %d ta faol ulanish bor", n)).
				Description("Qayta ishga tushirish ularni uzadi (yuklanayotgan fayllar to'xtaydi)").
				Affirmative("Baribir").Negative("Bekor").Value(&ok))); err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
	}
	return s.startService(fresh)
}

// activeConnections counts clients connected to the listen port, so a
// restart does not cut an upload by surprise. Unknown counts as none.
func activeConnections(listen string) int {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	out, err := exec.Command("ss", "-Htn", "state", "established", "( sport = :"+port+" )").Output()
	if err != nil {
		return 0
	}
	return len(strings.Fields(strings.TrimSpace(string(out)))) / 4
}

func (s *setup) rotateKeys() error {
	ok := false
	if err := runForm(huh.NewGroup(huh.NewConfirm().
		Title("Yangi S3 kalitlari yaratilsinmi?").
		Description("Eski kalitlar ishlamay qoladi: mc, ilovalar va imzolangan havolalarni yangilash kerak bo'ladi").
		Affirmative("Ha, yangilash").Negative("Bekor").Value(&ok))); err != nil || !ok {
		return err
	}
	access, secret := newKeys()
	s.file.Set("TELES3_ACCESS_KEY", access)
	s.file.Set("TELES3_SECRET_KEY", secret)
	if err := s.save(); err != nil {
		return err
	}
	okLine("Yangi kalitlar saqlandi")
	if s.system {
		if err := s.restart(false); err != nil {
			return err
		}
	}
	return s.showConnection()
}

func (s *setup) accounts() error {
	for {
		screen("")
		var a panelAction
		err := runForm(huh.NewGroup(huh.NewSelect[panelAction]().
			Title("Akkauntlar").
			Description("Har bir akkaunt o'zining \"TeleS3 Backup\" kanalida har bir faylning nusxasini saqlaydi").
			Options(
				huh.NewOption("📋  Ro'yxat va holat", actListAccts),
				huh.NewOption("➕  Yordamchi qo'shish (yuklash va yuklab olishni tezlatadi)", actAddHelper),
				huh.NewOption("🛡   Zaxira akkaunt qo'shish (faqat nusxa saqlaydi)", actAddBackup),
				huh.NewOption("➖  Akkauntni olib tashlash", actRemoveAcct),
				huh.NewOption("↩   Orqaga", actBack),
			).Value(&a)))
		if errors.Is(err, errCancelled) || a == actBack {
			return nil
		}
		if err != nil {
			return err
		}
		switch a {
		case actListAccts:
			if err := s.run("status"); err != nil {
				return err
			}
			if err := waitEnter(); err != nil {
				return err
			}
		case actAddHelper:
			err = s.addAccount(helperRole, "helper")
		case actAddBackup:
			err = s.addAccount(backupRole, "backup")
		case actRemoveAcct:
			err = s.removeAccount()
		}
		if err != nil {
			return err
		}
	}
}

func (s *setup) addAccount(r accountRole, prefix string) error {
	existing, err := s.lines(r.command, "names")
	if err != nil {
		return err
	}
	name := prefix + "1"
	for i := 2; contains(existing, name); i++ {
		name = prefix + strconv.Itoa(i)
	}
	if err := runForm(huh.NewGroup(huh.NewInput().
		Title("Akkaunt nomi").
		Description("Dastur ichidagi qisqa nom (kichik harf, raqam, - va _). Keyin Telegram'ga kirasiz").
		Value(&name).Validate(func(v string) error {
		if !accountName.MatchString(v) {
			return errors.New("kichik harf, raqam, - va _, 32 belgigacha")
		}
		return nil
	}))); err != nil {
		return err
	}
	if err := s.run(r.command, "add", name); err != nil {
		return err
	}
	return s.offerRestart()
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *setup) removeAccount() error {
	var options []huh.Option[[2]string]
	for _, r := range []accountRole{helperRole, backupRole} {
		names, err := s.lines(r.command, "names")
		if err != nil {
			return err
		}
		for _, n := range names {
			options = append(options, huh.NewOption(fmt.Sprintf("%s (%s)", n, r.label), [2]string{r.command, n}))
		}
	}
	if len(options) == 0 {
		warnLine("Yordamchi yoki zaxira akkaunt yo'q")
		return waitEnter()
	}
	var pick [2]string
	ok := false
	if err := runForm(
		huh.NewGroup(huh.NewSelect[[2]string]().Title("Qaysi akkaunt olib tashlansin?").Options(options...).Value(&pick)),
		huh.NewGroup(huh.NewConfirm().
			TitleFunc(func() string { return pick[1] + " olib tashlansinmi?" }, &pick).
			Description("Uning zaxira kanali Telegram'da qoladi, lekin endi yangilanmaydi").
			Affirmative("Ha").Negative("Yo'q").Value(&ok)),
	); err != nil || !ok {
		return err
	}
	if err := s.run(pick[0], "rm", pick[1]); err != nil {
		return err
	}
	return s.offerRestart()
}

func (s *setup) public() error {
	for {
		screen("")
		var a panelAction
		err := runForm(huh.NewGroup(huh.NewSelect[panelAction]().
			Title("Ochiq joylar").
			Description("Ochiq joydagi fayllar kalitsiz, muddatsiz havola bilan o'qiladi. Faqat o'qish ochiladi").
			Options(
				huh.NewOption("📋  Ro'yxat", actListPublic),
				huh.NewOption("🔓  Ochish", actOpen),
				huh.NewOption("🔒  Yopish", actClose),
				huh.NewOption("↩   Orqaga", actBack),
			).Value(&a)))
		if errors.Is(err, errCancelled) || a == actBack {
			return nil
		}
		if err != nil {
			return err
		}
		switch a {
		case actListPublic:
			if err := s.run("public", "ls"); err != nil {
				return err
			}
			err = waitEnter()
		case actOpen:
			err = s.openPublic()
		case actClose:
			err = s.closePublic()
		}
		if err != nil && !errors.Is(err, errCancelled) {
			return err
		}
	}
}

func (s *setup) openPublic() error {
	var target string
	if err := runForm(huh.NewGroup(huh.NewInput().
		Title("Nimani ochamiz?").
		Description("Butun bucket: media · Papka: media/videos/ (oxiri /) · Fayl: media/kino.mp4").
		Value(&target).Validate(func(v string) error {
		bucket, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "/"), "/")
		if !s3api.ValidBucketName(bucket) {
			return errors.New("bucket nomi bilan boshlang: media/...")
		}
		return nil
	}))); err != nil {
		return err
	}
	if err := s.run("public", "add", strings.TrimSpace(target)); err != nil {
		return err
	}
	return waitEnter()
}

func (s *setup) closePublic() error {
	places, err := s.lines("public", "names")
	if err != nil {
		return err
	}
	if len(places) == 0 {
		warnLine("Hech narsa ochiq emas")
		return waitEnter()
	}
	var pick string
	if err := runForm(huh.NewGroup(huh.NewSelect[string]().
		Title("Qaysi joy yopilsin?").Options(huh.NewOptions(places...)...).Value(&pick))); err != nil {
		return err
	}
	if err := s.run("public", "rm", pick); err != nil {
		return err
	}
	return waitEnter()
}
