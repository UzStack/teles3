package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"teles3/internal/mega"
)

// importedAccount is one entry of the list `megas3 account import` reads.
type importedAccount struct {
	Mail     string `json:"mail"`
	Password string `json:"password"`
}

// runImport signs in every account of a JSON list read from stdin, like
// [{"mail": "...", "password": "..."}]. Emails already added are skipped
// and new accounts get the next free name m1, m2, ...; one failure does not
// stop the rest. Only sessions are kept, as with `account add`.
func runImport(ctx context.Context, cfg config, r io.Reader) error {
	var list []importedAccount
	if err := json.NewDecoder(r).Decode(&list); err != nil {
		return fmt.Errorf("JSON o'qilmadi (kutilgan: [{\"mail\": \"...\", \"password\": \"...\"}]): %w", err)
	}
	names, err := mega.Accounts(cfg.DataDir)
	if err != nil {
		return err
	}
	known := map[string]string{} // email -> account name
	for _, n := range names {
		if s, err := mega.LoadSession(cfg.DataDir, n); err == nil {
			known[strings.ToLower(s.Email)] = n
		}
	}
	taken := map[string]bool{}
	for _, n := range names {
		taken[n] = true
	}
	next := 1
	freeName := func() string {
		for taken["m"+strconv.Itoa(next)] {
			next++
		}
		name := "m" + strconv.Itoa(next)
		taken[name] = true
		return name
	}

	t := newTable("#", "Email", "Natija")
	var added, skipped, failed int
	for i, acc := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		email := strings.ToLower(strings.TrimSpace(acc.Mail))
		row := func(result string) { t.Row(strconv.Itoa(i+1), email, result) }
		switch {
		case !emailAddress.MatchString(email) || acc.Password == "":
			failed++
			row(styleBad.Render("✗ email yoki parol yo'q"))
			continue
		case known[email] != "":
			skipped++
			row(styleMuted.Render("— allaqachon bor: " + known[email]))
			continue
		}
		step("%d/%d %s", i+1, len(list), email)
		sess, err := mega.Login(email, acc.Password, "")
		if err != nil {
			failed++
			if errors.Is(err, mega.ErrTwoFactor) {
				row(styleBad.Render("✗ 2FA yoqilgan: megas3 account add bilan qo'shing"))
			} else {
				row(styleBad.Render("✗ " + err.Error()))
			}
			continue
		}
		name := freeName()
		if err := mega.SaveSession(cfg.DataDir, name, sess); err != nil {
			return err
		}
		known[email] = name
		added++
		row(styleGood.Render("✓ qo'shildi: " + name))
		// Logins one after another look less like abuse to MEGA.
		time.Sleep(2 * time.Second)
	}
	lipgloss.Println(t.Render())
	okLine("Qo'shildi: %d, bor edi: %d, xato: %d", added, skipped, failed)
	if added > 0 {
		hint("Yangi akkauntlar server qayta ishga tushganda ishlatiladi", "systemctl restart megas3")
	}
	if failed > 0 {
		return fmt.Errorf("%d ta akkaunt qo'shilmadi", failed)
	}
	return nil
}
