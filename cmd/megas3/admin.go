package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"teles3/internal/mega"
	"teles3/internal/meta"
	"teles3/internal/s3api"
)

// accountStateKey + name holds the account's quota as the server last saw
// it, for `megas3 status`, which must not open the sessions itself.
const accountStateKey = "acct_state:"

const restartHint = "O'zgarish server qayta ishga tushganda kuchga kiradi: megas3 panelidagi «Qayta ishga tushirish» yoki systemctl restart megas3"

type accountState struct {
	Email string    `json:"email,omitempty"`
	Total int64     `json:"total"`
	Used  int64     `json:"used"`
	At    time.Time `json:"at"`
	Error string    `json:"error,omitempty"`
}

func openMeta(cfg config) (*meta.Store, error) {
	if _, err := os.Stat(cfg.metaPath()); err != nil {
		return nil, fmt.Errorf("metadata bazasi topilmadi (%w): avval `megas3 serve` ni bir marta ishga tushiring yoki `megas3 restore` qiling", err)
	}
	return meta.Open(cfg.metaPath())
}

// openMetaIfAny opens the database when it exists: account commands work
// before the first start too.
func openMetaIfAny(cfg config) (*meta.Store, error) {
	if _, err := os.Stat(cfg.metaPath()); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return meta.Open(cfg.metaPath())
}

func runAccount(ctx context.Context, cfg config, args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	switch args[0] {
	case "ls", "list":
		return listAccounts(ctx, cfg)
	case "names": // for the setup panel's pickers
		names, err := mega.Accounts(cfg.DataDir)
		for _, n := range names {
			fmt.Println(n)
		}
		return err
	case "import": // a JSON list on stdin
		return runImport(ctx, cfg, os.Stdin)
	case "add", "login", "rm", "remove":
	default:
		return errors.New("foydalanish: megas3 account [ls | add <nom> | login <nom> | rm <nom> | import < fayl.json]")
	}
	if len(args) != 2 {
		return fmt.Errorf("foydalanish: megas3 account %s <nom>", args[0])
	}
	name := args[1]
	if !mega.ValidAccountName(name) {
		return errors.New("akkaunt nomi: kichik harf, raqam, - va _, 32 belgigacha (masalan: main, extra1)")
	}
	_, statErr := os.Stat(mega.SessionPath(cfg.DataDir, name))
	exists := statErr == nil
	switch args[0] {
	case "add":
		if exists {
			return fmt.Errorf("%s allaqachon bor; qayta kirish uchun: megas3 account login %s", name, name)
		}
		if err := runLogin(ctx, cfg, name); err != nil {
			return err
		}
		fmt.Printf("%q qo'shildi: yangi fayllar bo'sh joyi eng ko'p akkauntga tushadi.\n%s\n", name, restartHint)
		return nil
	case "login":
		if !exists {
			return fmt.Errorf("%s degan akkaunt yo'q; qo'shish: megas3 account add %s", name, name)
		}
		if err := runLogin(ctx, cfg, name); err != nil {
			return err
		}
		fmt.Printf("%q sessiyasi yangilandi.\n%s\n", name, restartHint)
		return nil
	}
	if !exists {
		return fmt.Errorf("%s degan akkaunt yo'q (ro'yxat: megas3 account)", name)
	}
	return removeAccount(ctx, cfg, name)
}

// removeAccount forgets an account that holds no data: files kept there
// would become unreadable.
func removeAccount(ctx context.Context, cfg config, name string) error {
	store, err := openMetaIfAny(cfg)
	if err != nil {
		return err
	}
	if store != nil {
		defer store.Close()
		usage, err := store.UsageByAccount(ctx)
		if err != nil {
			return err
		}
		if u := usage[name]; u.Blobs > 0 {
			return fmt.Errorf("%s da %d ta bo'lak (%s) ma'lumot bor: avval o'sha fayllarni o'chiring, aks holda ular o'qilmay qoladi", name, u.Blobs, humanBytes(u.Bytes))
		}
		if err := store.DeleteSetting(ctx, accountStateKey+name); err != nil {
			return err
		}
	}
	if err := mega.RemoveSession(cfg.DataDir, name); err != nil {
		return err
	}
	fmt.Printf("%q olib tashlandi. MEGA'dagi sessiyani ham yopish uchun: mega.nz → Sozlamalar → Xavfsizlik → Sessiyalar.\n%s\n", name, restartHint)
	return nil
}

func loadAccountStates(ctx context.Context, store *meta.Store, names []string) map[string]accountState {
	out := map[string]accountState{}
	if store == nil {
		return out
	}
	for _, n := range names {
		raw, err := store.Setting(ctx, accountStateKey+n)
		if err != nil {
			continue
		}
		var st accountState
		if json.Unmarshal([]byte(raw), &st) == nil {
			out[n] = st
		}
	}
	return out
}

// recordAccounts saves each account's quota, or why it could not sign in.
func recordAccounts(ctx context.Context, cfg config, store *meta.Store, usage []mega.Usage, failed map[string]error) error {
	save := func(name string, st accountState) error {
		if sess, err := mega.LoadSession(cfg.DataDir, name); err == nil {
			st.Email = sess.Email
		}
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return store.SetSetting(ctx, accountStateKey+name, string(b))
	}
	for _, u := range usage {
		if err := save(u.Name, accountState{Total: u.Total, Used: u.Used, At: u.At}); err != nil {
			return err
		}
	}
	for name, ferr := range failed {
		if err := save(name, accountState{At: time.Now(), Error: ferr.Error()}); err != nil {
			return err
		}
	}
	return nil
}

func accountsTable(ctx context.Context, cfg config, store *meta.Store) (string, int, error) {
	names, err := mega.Accounts(cfg.DataDir)
	if err != nil || len(names) == 0 {
		return "", 0, err
	}
	states := loadAccountStates(ctx, store, names)
	usage := map[string]meta.AccountUsage{}
	if store != nil {
		if usage, err = store.UsageByAccount(ctx); err != nil {
			return "", 0, err
		}
	}
	t := newTable("Akkaunt", "Email", "MegaS3 ma'lumoti", "MEGA band / jami", "Bo'sh")
	for _, n := range names {
		st, ok := states[n]
		email := st.Email
		if email == "" {
			if sess, err := mega.LoadSession(cfg.DataDir, n); err == nil {
				email = sess.Email
			}
		}
		held := fmt.Sprintf("%d fayl, %s", usage[n].Blobs, humanBytes(usage[n].Bytes))
		switch {
		case !ok:
			t.Row(n, email, held, styleWarn.Render("server hali ko'rmagan"), "-")
		case st.Error != "":
			t.Row(n, email, held, styleBad.Render("kirolmadi: "+st.Error), "-")
		default:
			free := st.Total - st.Used
			freeText := humanBytes(free)
			if free < 1<<30 {
				freeText = styleWarn.Render(freeText)
			} else {
				freeText = styleGood.Render(freeText)
			}
			t.Row(n, email, held, humanBytes(st.Used)+" / "+humanBytes(st.Total), freeText)
		}
	}
	return t.Render(), len(names), nil
}

func listAccounts(ctx context.Context, cfg config) error {
	store, err := openMetaIfAny(cfg)
	if err != nil {
		return err
	}
	if store != nil {
		defer store.Close()
	}
	table, n, err := accountsTable(ctx, cfg, store)
	if err != nil {
		return err
	}
	if n == 0 {
		fmt.Println("MEGA akkaunt yo'q. Qo'shish: megas3 account add <nom>")
		return nil
	}
	_, err = lipgloss.Println(table)
	return err
}

func runStatus(ctx context.Context, cfg config) error {
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	stats, err := store.Stats(ctx)
	if err != nil {
		return err
	}
	policies, err := store.BucketPolicies(ctx)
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
	var objects, bytes int64
	for _, b := range stats.Buckets {
		objects += b.Objects
		bytes += b.Bytes
	}
	lipgloss.Println(panel("MegaS3 holati",
		[2]string{"Server", stateText},
		[2]string{"Manzil", cfg.endpoint()},
		[2]string{"Ombor", fmt.Sprintf("%d ta fayl, %s, MEGA'da %d ta bo'lak", objects, humanBytes(bytes), stats.Blobs)},
		[2]string{"Metadata zaxirasi", backupText},
	))

	table, n, err := accountsTable(ctx, cfg, store)
	if err != nil {
		return err
	}
	if n == 0 {
		warnLine("MEGA akkaunt yo'q: megas3 account add <nom>")
	} else {
		lipgloss.Println(table)
	}

	if len(stats.Buckets) == 0 {
		lipgloss.Println(styleMuted.Render("Bucket hali yo'q. Yaratish: mc mb megas3/<nom>"))
	} else {
		buckets := newTable("Bucket", "Fayllar", "Hajmi", "Ochiq")
		for _, b := range stats.Buckets {
			buckets.Row(b.Name, strconv.FormatInt(b.Objects, 10), humanBytes(b.Bytes), publicSummary(b.Name, policies[b.Name]))
		}
		lipgloss.Println(buckets.Render())
	}

	if stats.Garbage > 0 {
		warnLine("%d ta bo'lak MEGA'dan o'chirilishi kutilmoqda", stats.Garbage)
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
		return errors.New("foydalanish: megas3 public [ls | add bucket[/yo'l] | rm bucket[/yo'l]]")
	}
	if len(args) != 2 {
		return fmt.Errorf("foydalanish: megas3 public %s bucket[/papka/ | /fayl]", args[0])
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(args[1], "/"), "/")
	if !s3api.ValidBucketName(bucket) {
		return fmt.Errorf("%q bucket nomi emas", bucket)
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
		return fmt.Errorf("%s alohida ochiq emas; bu bucketda ochiqlari: %v", args[1], current)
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
			return fmt.Errorf("%s degan bucket yo'q", bucket)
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
			fmt.Println("Hech narsa ochiq emas. Ochish: megas3 public add bucket/papka/")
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
