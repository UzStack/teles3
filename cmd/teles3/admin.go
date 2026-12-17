package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"teles3/internal/meta"
	"teles3/internal/s3api"
	"teles3/internal/telegram"
)

const (
	acctInfoKey = "acct_info:" // + name: who the account is, recorded by serve
	restartHint = "O'zgarish server qayta ishga tushganda kuchga kiradi: systemctl restart teles3"
)

var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// accountRole is a list of extra accounts: some from the environment, the
// rest added with commands and kept in the database.
type accountRole struct {
	command string // teles3 <command> ls|add|rm
	key     string // setting holding the added names
	env     string
	label   string
	added   string // what the account will do, said after add
	fromEnv func(config) []string
}

var (
	helperRole = accountRole{command: "helper", key: "helpers", env: "TELES3_HELPER_ACCOUNTS", label: "yordamchi",
		added:   "u ham fayl yuklaydi, o'qiydi va o'zining zaxira kanalini yuritadi",
		fromEnv: func(c config) []string { return c.HelperAccounts }}
	backupRole = accountRole{command: "backup", key: "backups", env: "TELES3_BACKUP_ACCOUNTS", label: "zaxira",
		added:   "u o'z kanalida har bir faylning nusxasini saqlaydi; yuklash va yuklab olishda qatnashmaydi (TELES3_BACKUP_READS=true yoqadi)",
		fromEnv: func(c config) []string { return c.BackupAccounts }}
)

func (r accountRole) stored(ctx context.Context, store *meta.Store) ([]string, error) {
	raw, err := store.Setting(ctx, r.key)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("stored %s list: %w", r.command, err)
	}
	return names, nil
}

func (r accountRole) save(ctx context.Context, store *meta.Store, names []string) error {
	if len(names) == 0 {
		return store.DeleteSetting(ctx, r.key)
	}
	b, err := json.Marshal(names)
	if err != nil {
		return err
	}
	return store.SetSetting(ctx, r.key, string(b))
}

// all joins the accounts of the environment and of the database.
func (r accountRole) all(ctx context.Context, cfg config, store *meta.Store) ([]string, error) {
	stored, err := r.stored(ctx, store)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(r.fromEnv(cfg))
	for _, n := range stored {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

func openMeta(cfg config) (*meta.Store, error) {
	if _, err := os.Stat(cfg.metaPath()); err != nil {
		return nil, fmt.Errorf("metadata database not found (%w): run `teles3 serve` once, or `teles3 restore`", err)
	}
	return meta.Open(cfg.metaPath())
}

func (r accountRole) run(ctx context.Context, cfg config, args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	stored, err := r.stored(ctx, store)
	if err != nil {
		return err
	}
	switch args[0] {
	case "ls", "list":
		return r.list(ctx, cfg, store)
	case "names": // for the setup panel's pickers
		all, err := r.all(ctx, cfg, store)
		for _, n := range all {
			fmt.Println(n)
		}
		return err
	case "add", "rm", "remove":
	default:
		return fmt.Errorf("usage: teles3 %s [ls | add <nom> | rm <nom>]", r.command)
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: teles3 %s %s <nom>", r.command, args[0])
	}
	name := args[1]
	if args[0] == "add" {
		return r.add(ctx, cfg, store, stored, name)
	}
	if slices.Contains(r.fromEnv(cfg), name) {
		return fmt.Errorf("%s is set in %s: remove it there", name, r.env)
	}
	if !slices.Contains(stored, name) {
		return fmt.Errorf("%s is not a %s account", name, r.command)
	}
	if err := r.save(ctx, store, slices.DeleteFunc(stored, func(n string) bool { return n == name })); err != nil {
		return err
	}
	// Its copies stay in its channel but are no longer kept up to date.
	fmt.Printf("%q %s akkauntlardan olib tashlandi. Sessiyasini ham yopish uchun: teles3 logout %s\n%s\n", name, r.label, name, restartHint)
	return nil
}

func (r accountRole) add(ctx context.Context, cfg config, store *meta.Store, stored []string, name string) error {
	if !accountName.MatchString(name) {
		return errors.New("account name: lowercase letters, digits, - and _, up to 32 characters")
	}
	if name == cfg.PrimaryAccount {
		return fmt.Errorf("%s is the primary account", name)
	}
	for _, other := range []accountRole{helperRole, backupRole} {
		names, err := other.all(ctx, cfg, store)
		if err != nil {
			return err
		}
		if slices.Contains(names, name) {
			return fmt.Errorf("%s is already a %s account", name, other.command)
		}
	}
	if _, err := os.Stat(telegram.SessionPath(cfg.DataDir, name)); errors.Is(err, os.ErrNotExist) {
		fmt.Printf("%q akkauntiga kirilmagan, hozir kiramiz.\n", name)
		if err := runLogin(ctx, cfg, name); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := r.save(ctx, store, append(stored, name)); err != nil {
		return err
	}
	fmt.Printf("%q %s akkaunt qilindi: %s.\n%s\n", name, r.label, r.added, restartHint)
	return nil
}

func (r accountRole) list(ctx context.Context, cfg config, store *meta.Store) error {
	all, err := r.all(ctx, cfg, store)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Printf("%s akkaunt yo'q. Qo'shish: teles3 %s add <nom>\n", strings.ToUpper(r.label[:1])+r.label[1:], r.command)
		return nil
	}
	t := newTable("Nom", "Qayerdan", "Sessiya", "Akkaunt")
	for _, n := range all {
		source := "buyruq"
		if slices.Contains(r.fromEnv(cfg), n) {
			source = "env"
		}
		t.Row(n, source, sessionState(cfg, n), accountInfo(ctx, store, n))
	}
	_, err = lipgloss.Println(t.Render())
	return err
}

func sessionState(cfg config, name string) string {
	if _, err := os.Stat(telegram.SessionPath(cfg.DataDir, name)); err != nil {
		return "yo'q"
	}
	return "bor"
}

func accountInfo(ctx context.Context, store *meta.Store, name string) string {
	if v, err := store.Setting(ctx, acctInfoKey+name); err == nil {
		return v
	}
	return "-"
}

// recordAccounts saves who each account is, for `teles3 status`, which must
// not open the sessions while the server uses them.
func recordAccounts(ctx context.Context, store *meta.Store, accounts map[string]*telegram.Account) error {
	for name, acc := range accounts {
		u := acc.User
		info := strings.TrimSpace(u.FirstName + " " + u.LastName)
		if u.Username != "" {
			info += " @" + u.Username
		}
		info += fmt.Sprintf(" (id %d)", u.ID)
		if err := store.SetSetting(ctx, acctInfoKey+name, info); err != nil {
			return err
		}
	}
	return nil
}

func runStatus(ctx context.Context, cfg config) error {
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	helpers, err := helperRole.all(ctx, cfg, store)
	if err != nil {
		return err
	}
	backups, err := backupRole.all(ctx, cfg, store)
	if err != nil {
		return err
	}
	stats, err := store.Stats(ctx)
	if err != nil {
		return err
	}
	policies, err := store.BucketPolicies(ctx)
	if err != nil {
		return err
	}
	copies, err := store.ReplicaCounts(ctx)
	if err != nil {
		return err
	}

	state, up := serverState(ctx, cfg)
	stateText := styleGood.Render("● " + state)
	if !up {
		stateText = styleBad.Render("● " + state)
	}
	backupText := styleWarn.Render("hali yo'q")
	if at, err := store.Setting(ctx, backupAtKey); err == nil {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			backupText = fmt.Sprintf("%s (%s oldin)", t.Local().Format("02.01.2006 15:04"), time.Since(t).Round(time.Minute))
		}
	}
	inbox := cfg.InboxBucket
	if inbox == "" {
		inbox = "o'chiq"
	}
	var objects, bytes int64
	for _, b := range stats.Buckets {
		objects += b.Objects
		bytes += b.Bytes
	}
	lipgloss.Println(panel("TeleS3 holati",
		[2]string{"Server", stateText},
		[2]string{"Manzil", cfg.endpoint()},
		[2]string{"Ombor", fmt.Sprintf("%d ta fayl, %s, %d ta Telegram xabari", objects, humanBytes(bytes), stats.Blobs)},
		[2]string{"Metadata", backupText},
		[2]string{"Inbox", inbox},
	))

	accounts := newTable("Akkaunt", "Vazifa", "Sessiya", "Zaxira kanali", "Kim")
	row := func(name, role string) {
		fill := fmt.Sprintf("%d/%d", copies[name], stats.Blobs)
		if copies[name] >= int64(stats.Blobs) {
			fill = styleGood.Render("✓ " + fill)
		} else {
			fill = styleWarn.Render("⏳ " + fill)
		}
		session := styleGood.Render("bor")
		if sessionState(cfg, name) != "bor" {
			session = styleBad.Render("yo'q")
		}
		accounts.Row(name, role, session, fill, accountInfo(ctx, store, name))
	}
	row(cfg.PrimaryAccount, "asosiy")
	for _, n := range helpers {
		row(n, "yordamchi")
	}
	for _, n := range backups {
		row(n, "zaxira")
	}
	lipgloss.Println(accounts.Render())

	buckets := newTable("Bucket", "Fayllar", "Hajmi", "Ochiq")
	for _, b := range stats.Buckets {
		buckets.Row(b.Name, strconv.FormatInt(b.Objects, 10), humanBytes(b.Bytes), publicSummary(b.Name, policies[b.Name]))
	}
	lipgloss.Println(buckets.Render())

	if stats.Garbage > 0 {
		warnLine("%d ta Telegram xabari o'chirilishi kutilmoqda", stats.Garbage)
	}
	if stats.Incomplete > 0 {
		warnLine("Chala yuklashlar: %d (tozalash: mc rm --incomplete --recursive --force <alias>/<bucket>)", stats.Incomplete)
	}
	return nil
}

func publicSummary(bucket, raw string) string {
	if raw == "" {
		return "-"
	}
	prefixes, err := s3api.PublicPrefixes(bucket, raw)
	switch {
	case err != nil:
		return "?"
	case slices.Contains(prefixes, ""):
		return "hammasi"
	case len(prefixes) == 1 && len(prefixes[0]) <= 30:
		return prefixes[0]
	}
	return fmt.Sprintf("%d ta joy", len(prefixes))
}

func runPublic(ctx context.Context, cfg config, args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	switch args[0] {
	case "ls", "list":
		return listPublic(ctx, cfg, store, false)
	case "names": // for the setup panel's pickers
		return listPublic(ctx, cfg, store, true)
	case "add", "rm", "remove":
	default:
		return errors.New("usage: teles3 public [ls | add bucket[/yo'l] | rm bucket[/yo'l]]")
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: teles3 public %s bucket[/papka/ | /fayl]", args[0])
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(args[1], "/"), "/")
	if !s3api.ValidBucketName(bucket) {
		return fmt.Errorf("%q is not a bucket name", bucket)
	}
	current, err := publicPrefixes(ctx, store, bucket)
	if err != nil {
		return err
	}
	if args[0] == "add" {
		if slices.Contains(current, prefix) {
			fmt.Println("Allaqachon ochiq:", publicURL(cfg, bucket, prefix))
			return nil
		}
		if err := setPublic(ctx, store, bucket, append(current, prefix)); err != nil {
			return err
		}
		fmt.Println("Ochiq qilindi, havolasiz ham o'qiladi:", publicURL(cfg, bucket, prefix))
		return nil
	}
	if !slices.Contains(current, prefix) {
		return fmt.Errorf("%s is not public by itself; public here: %v", args[1], current)
	}
	if err := setPublic(ctx, store, bucket, slices.DeleteFunc(current, func(p string) bool { return p == prefix })); err != nil {
		return err
	}
	fmt.Println("Yopildi:", args[1])
	return nil
}

func publicPrefixes(ctx context.Context, store *meta.Store, bucket string) ([]string, error) {
	raw, err := store.BucketPolicy(ctx, bucket)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s3api.PublicPrefixes(bucket, raw)
}

func setPublic(ctx context.Context, store *meta.Store, bucket string, prefixes []string) error {
	policy := s3api.PublicPolicy(bucket, prefixes)
	if policy == "" {
		return store.DeleteBucketPolicy(ctx, bucket)
	}
	if err := store.SetBucketPolicy(ctx, bucket, policy); err != nil {
		if errors.Is(err, meta.ErrNoSuchBucket) {
			return fmt.Errorf("bucket %s does not exist", bucket)
		}
		return err
	}
	return nil
}

// listPublic shows every public place with its link; names prints only
// bucket/path lines.
func listPublic(ctx context.Context, cfg config, store *meta.Store, names bool) error {
	policies, err := store.BucketPolicies(ctx)
	if err != nil {
		return err
	}
	if len(policies) == 0 {
		if !names {
			fmt.Println("Hech narsa ochiq emas. Ochish: teles3 public add bucket/papka/")
		}
		return nil
	}
	buckets := make([]string, 0, len(policies))
	for b := range policies {
		buckets = append(buckets, b)
	}
	slices.Sort(buckets)
	t := newTable("Ochiq joy", "Havola")
	for _, b := range buckets {
		prefixes, err := s3api.PublicPrefixes(b, policies[b])
		if err != nil {
			t.Row(b, "qoida noto'g'ri: "+err.Error())
			continue
		}
		for _, p := range prefixes {
			if names {
				fmt.Println(b + "/" + p)
				continue
			}
			t.Row(b+"/"+p, publicURL(cfg, b, p))
		}
	}
	if !names {
		_, err = lipgloss.Println(t.Render())
	}
	return err
}

func publicURL(cfg config, bucket, prefix string) string {
	u := cfg.endpoint() + "/" + bucket + "/" + prefix
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		u += "*"
	}
	return u
}

// serverState tells whether something answers on the listen address.
// serverState asks the local listener whether the server is up.
func serverState(ctx context.Context, cfg config) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	scheme := "http"
	if cfg.TLSCert != "" {
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+cfg.Listen+"/", nil)
	if err != nil {
		return "noma'lum", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "ishlamayapti (" + cfg.Listen + ")", false
	}
	resp.Body.Close()
	return "ishlayapti (" + cfg.Listen + ")", true
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
