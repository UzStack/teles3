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
	"strings"
	"text/tabwriter"
	"time"

	"teles3/internal/meta"
	"teles3/internal/s3api"
	"teles3/internal/telegram"
)

const (
	helpersKey  = "helpers"    // helper accounts added with `teles3 helper add`
	acctInfoKey = "acct_info:" // + name: who the account is, recorded by serve
	restartHint = "O'zgarish server qayta ishga tushganda kuchga kiradi: systemctl restart teles3"
)

var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// storedHelpers are the helper accounts kept in the database.
func storedHelpers(ctx context.Context, store *meta.Store) ([]string, error) {
	raw, err := store.Setting(ctx, helpersKey)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("stored helper list: %w", err)
	}
	return names, nil
}

func saveHelpers(ctx context.Context, store *meta.Store, names []string) error {
	if len(names) == 0 {
		return store.DeleteSetting(ctx, helpersKey)
	}
	b, err := json.Marshal(names)
	if err != nil {
		return err
	}
	return store.SetSetting(ctx, helpersKey, string(b))
}

// allHelpers joins the helpers of the environment and of the database.
func allHelpers(ctx context.Context, cfg config, store *meta.Store) ([]string, error) {
	stored, err := storedHelpers(ctx, store)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(cfg.HelperAccounts)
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

func runHelper(ctx context.Context, cfg config, args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	stored, err := storedHelpers(ctx, store)
	if err != nil {
		return err
	}
	switch args[0] {
	case "ls", "list":
		return listHelpers(ctx, cfg, store, stored)
	case "add", "rm", "remove":
	default:
		return errors.New("usage: teles3 helper [ls | add <nom> | rm <nom>]")
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: teles3 helper %s <nom>", args[0])
	}
	name := args[1]
	if args[0] == "add" {
		return addHelper(ctx, cfg, store, stored, name)
	}
	if slices.Contains(cfg.HelperAccounts, name) {
		return fmt.Errorf("%s is set in TELES3_HELPER_ACCOUNTS: remove it there", name)
	}
	if !slices.Contains(stored, name) {
		return fmt.Errorf("%s is not a helper account", name)
	}
	if err := saveHelpers(ctx, store, slices.DeleteFunc(stored, func(n string) bool { return n == name })); err != nil {
		return err
	}
	// Its blobs stay readable: every account in the channel can read them.
	fmt.Printf("%q yordamchi akkauntlardan olib tashlandi. Sessiyasini ham yopish uchun: teles3 logout %s\n%s\n", name, name, restartHint)
	return nil
}

func addHelper(ctx context.Context, cfg config, store *meta.Store, stored []string, name string) error {
	if !accountName.MatchString(name) {
		return errors.New("account name: lowercase letters, digits, - and _, up to 32 characters")
	}
	if name == cfg.PrimaryAccount || slices.Contains(cfg.BackupAccounts, name) {
		return fmt.Errorf("%s is already the primary or a backup account", name)
	}
	if slices.Contains(cfg.HelperAccounts, name) || slices.Contains(stored, name) {
		return fmt.Errorf("%s is already a helper account", name)
	}
	if _, err := os.Stat(telegram.SessionPath(cfg.DataDir, name)); errors.Is(err, os.ErrNotExist) {
		fmt.Printf("%q akkauntiga kirilmagan, hozir kiramiz.\n", name)
		if err := runLogin(ctx, cfg, name); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := saveHelpers(ctx, store, append(stored, name)); err != nil {
		return err
	}
	fmt.Printf("%q yordamchi akkaunt qilindi: u ham fayl yuklaydi va o'qiydi.\n%s\n", name, restartHint)
	return nil
}

func listHelpers(ctx context.Context, cfg config, store *meta.Store, stored []string) error {
	all, err := allHelpers(ctx, cfg, store)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Println("Yordamchi akkaunt yo'q. Qo'shish: teles3 helper add <nom>")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NOM\tQAYERDAN\tSESSIYA\tAKKAUNT")
	for _, n := range all {
		source := "buyruq"
		if slices.Contains(cfg.HelperAccounts, n) {
			source = "env"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", n, source, sessionState(cfg, n), accountInfo(ctx, store, n))
	}
	return w.Flush()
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
	helpers, err := allHelpers(ctx, cfg, store)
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

	fmt.Printf("Server:      %s\n", serverState(ctx, cfg))
	fmt.Printf("Manzil:      %s\n", cfg.endpoint())
	if at, err := store.Setting(ctx, backupAtKey); err == nil {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			fmt.Printf("Zaxira:      %s (%s oldin)\n", t.Local().Format(time.DateTime), time.Since(t).Round(time.Minute))
		}
	} else {
		fmt.Println("Zaxira:      hali yo'q")
	}
	inbox := cfg.InboxBucket
	if inbox == "" {
		inbox = "o'chiq"
	}
	fmt.Printf("Inbox:       %s\n\n", inbox)

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "AKKAUNT\tVAZIFA\tSESSIYA\tKIM")
	row := func(name, role string) {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, role, sessionState(cfg, name), accountInfo(ctx, store, name))
	}
	row(cfg.PrimaryAccount, "asosiy")
	for _, n := range helpers {
		row(n, "yordamchi")
	}
	for _, n := range cfg.BackupAccounts {
		row(n, "zaxira")
	}
	if err := w.Flush(); err != nil {
		return err
	}

	fmt.Println()
	w = tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "BUCKET\tFAYLLAR\tHAJMI\tOCHIQ\t")
	var objects, bytes int64
	for _, b := range stats.Buckets {
		objects += b.Objects
		bytes += b.Bytes
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t\n", b.Name, b.Objects, humanBytes(b.Bytes), publicSummary(b.Name, policies[b.Name]))
	}
	fmt.Fprintf(w, "JAMI\t%d\t%s\t\t\n", objects, humanBytes(bytes))
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nTelegram xabarlari: %d", stats.Blobs)
	if stats.Garbage > 0 {
		fmt.Printf(", o'chirilishi kutilmoqda: %d", stats.Garbage)
	}
	fmt.Println()
	if stats.Incomplete > 0 {
		fmt.Printf("Chala yuklashlar: %d (tozalash: mc rm --incomplete --recursive --force <alias>/<bucket>)\n", stats.Incomplete)
	}
	return nil
}

// publicSummary names what a bucket policy opens: "-", "hammasi" or the
// public prefixes.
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
	}
	return strings.Join(prefixes, ", ")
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
		return listPublic(ctx, cfg, store)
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

func listPublic(ctx context.Context, cfg config, store *meta.Store) error {
	policies, err := store.BucketPolicies(ctx)
	if err != nil {
		return err
	}
	if len(policies) == 0 {
		fmt.Println("Hech narsa ochiq emas. Ochish: teles3 public add bucket/papka/")
		return nil
	}
	buckets := make([]string, 0, len(policies))
	for b := range policies {
		buckets = append(buckets, b)
	}
	slices.Sort(buckets)
	for _, b := range buckets {
		prefixes, err := s3api.PublicPrefixes(b, policies[b])
		if err != nil {
			fmt.Printf("%s: qoida noto'g'ri (%v)\n", b, err)
			continue
		}
		for _, p := range prefixes {
			fmt.Println(publicURL(cfg, b, p))
		}
	}
	return nil
}

func publicURL(cfg config, bucket, prefix string) string {
	u := cfg.endpoint() + "/" + bucket + "/" + prefix
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		u += "*"
	}
	return u
}

// serverState tells whether something answers on the listen address.
func serverState(ctx context.Context, cfg config) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	scheme := "http"
	if cfg.TLSCert != "" {
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+cfg.Listen+"/", nil)
	if err != nil {
		return "noma'lum"
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "ishlamayapti (" + cfg.Listen + ")"
	}
	resp.Body.Close()
	return "ishlayapti (" + cfg.Listen + ")"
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
