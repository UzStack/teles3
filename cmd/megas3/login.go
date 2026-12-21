package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"teles3/internal/mega"

	ui "teles3/internal/termui"
)

var (
	emailAddress = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	twoFactor    = regexp.MustCompile(`^[0-9]{6}$`)
)

// runLogin signs account name in and keeps only its session: the password
// is used once and forgotten.
func runLogin(ctx context.Context, cfg config, name string) error {
	p := ui.NewPrompter()
	ui.Section(fmt.Sprintf("MEGA akkauntga kirish: %s", name))
	ui.Print(ui.Muted.Render("Parol faqat kirish uchun ishlatiladi: serverda u emas, faqat sessiya saqlanadi."))
	email, err := p.Ask("Email:", false)
	if err != nil {
		return err
	}
	if !emailAddress.MatchString(email) {
		return errors.New("email noto'g'ri")
	}
	password, err := p.Ask("Parol:", true)
	if err != nil {
		return err
	}
	if password == "" {
		return errors.New("parol bo'sh")
	}
	ui.Step("MEGA'ga ulanilmoqda (fayllar ro'yxati ham yuklanadi)")
	sess, err := mega.Login(email, password, "")
	if errors.Is(err, mega.ErrTwoFactor) {
		code, cerr := p.Ask("Ikki bosqichli kod (6 raqam):", false)
		if cerr != nil {
			return cerr
		}
		if !twoFactor.MatchString(code) {
			return errors.New("kod 6 ta raqamdan iborat")
		}
		sess, err = mega.Login(email, password, code)
	}
	if err != nil {
		return fmt.Errorf("MEGA'ga kirib bo'lmadi: %w", err)
	}
	if err := mega.SaveSession(cfg.DataDir, name, sess); err != nil {
		return err
	}
	ui.OK("%s akkauntiga kirildi (%s)", ui.Value.Render(name), sess.Email)
	return ctx.Err()
}
