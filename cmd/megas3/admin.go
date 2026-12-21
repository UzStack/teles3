package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"teles3/internal/mega"
	"teles3/internal/meta"
	"teles3/internal/public"

	ui "teles3/internal/termui"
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
			return fmt.Errorf("%s da %d ta bo'lak (%s) ma'lumot bor: avval o'sha fayllarni o'chiring, aks holda ular o'qilmay qoladi", name, u.Blobs, ui.Bytes(u.Bytes))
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
		st := accountState{Total: u.Total, Used: u.Used, At: u.At}
		if u.Down != nil {
			st.Error = u.Down.Error()
		}
		if err := save(u.Name, st); err != nil {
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
	t := ui.NewTable("Akkaunt", "Email", "MegaS3 ma'lumoti", "MEGA band / jami", "Bo'sh")
	for _, n := range names {
		st, ok := states[n]
		email := st.Email
		if email == "" {
			if sess, err := mega.LoadSession(cfg.DataDir, n); err == nil {
				email = sess.Email
			}
		}
		held := fmt.Sprintf("%d fayl, %s", usage[n].Blobs, ui.Bytes(usage[n].Bytes))
		switch {
		case !ok:
			t.Row(n, email, held, ui.Caution.Render("server hali ko'rmagan"), "-")
		case st.Error != "":
			t.Row(n, email, held, ui.Bad.Render("kirolmadi: "+st.Error), "-")
		default:
			free := st.Total - st.Used
			freeText := ui.Bytes(free)
			if free < 1<<30 {
				freeText = ui.Caution.Render(freeText)
			} else {
				freeText = ui.Good.Render(freeText)
			}
			t.Row(n, email, held, ui.Bytes(st.Used)+" / "+ui.Bytes(st.Total), freeText)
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
	ui.Print(table)
	return nil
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
	stateText := ui.Good.Render("● " + state)
	if !up {
		stateText = ui.Bad.Render("● " + state)
	}
	backupText := ui.Caution.Render("hali yo'q")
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
	ui.Print(ui.Panel("MegaS3 holati",
		[2]string{"Server", stateText},
		[2]string{"Manzil", cfg.endpoint()},
		[2]string{"Ombor", fmt.Sprintf("%d ta fayl, %s, MEGA'da %d ta bo'lak", objects, ui.Bytes(bytes), stats.Blobs)},
		[2]string{"Nusxalar", copiesText(ctx, cfg, store)},
		[2]string{"Metadata zaxirasi", backupText},
	))

	table, n, err := accountsTable(ctx, cfg, store)
	if err != nil {
		return err
	}
	if n == 0 {
		ui.Warn("MEGA akkaunt yo'q: megas3 account add <nom>")
	} else {
		ui.Print(table)
	}

	if len(stats.Buckets) == 0 {
		ui.Print(ui.Muted.Render("Bucket hali yo'q. Yaratish: mc mb megas3/<nom>"))
	} else {
		buckets := ui.NewTable("Bucket", "Fayllar", "Hajmi", "Ochiq")
		for _, b := range stats.Buckets {
			buckets.Row(b.Name, strconv.FormatInt(b.Objects, 10), ui.Bytes(b.Bytes), public.Summary(b.Name, policies[b.Name]))
		}
		ui.Print(buckets.Render())
	}

	if stats.Garbage > 0 {
		ui.Warn("%d ta bo'lak MEGA'dan o'chirilishi kutilmoqda", stats.Garbage)
	}
	if stats.Incomplete > 0 {
		ui.Warn("Chala yuklashlar: %d (tozalash: mc rm --incomplete --recursive --force <alias>/<bucket>)", stats.Incomplete)
	}
	return nil
}

// copiesText tells how many blobs have all their copies. It counts the
// copies the refs record; one in a blocked account is replaced by the
// server on its next pass.
func copiesText(ctx context.Context, cfg config, store *meta.Store) string {
	counts, err := store.BlobCopies(ctx)
	if err != nil {
		return "?"
	}
	total, full := 0, 0
	for copies, n := range counts {
		total += n
		if copies >= cfg.Copies {
			full += n
		}
	}
	text := fmt.Sprintf("har bo'lak %d ta akkauntda", cfg.Copies)
	if total > 0 && full < total {
		text += fmt.Sprintf(" · %d/%d ta bo'lak to'liq, qolgani nusxalanmoqda", full, total)
	}
	return text
}

func runPublic(ctx context.Context, cfg config, args []string) error {
	store, err := openMeta(cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	return public.Run(ctx, store, "megas3", cfg.endpoint(), args)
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
