package main

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"teles3/internal/telegram"
	ui "teles3/internal/termui"
)

var phoneNumber = regexp.MustCompile(`^\+?[0-9]{7,15}$`)

func runLogin(ctx context.Context, cfg config, name string) error {
	client, err := telegram.NewClient(tgConfig(cfg), name)
	if err != nil {
		return err
	}
	ui.Section("Telegram akkauntga kirish: " + name)
	ui.Print(ui.Muted.Render("Kod va 2FA paroli faqat kirish uchun ishlatiladi: serverda faqat sessiya saqlanadi."))
	return client.Run(ctx, func(ctx context.Context) error {
		user, err := telegram.LoginWith(ctx, client, promptAuth{ui.NewPrompter()})
		if err != nil {
			return err
		}
		ui.OK("%s akkauntiga kirildi: %s", ui.Value.Render(name), strings.TrimSpace(user.FirstName+" "+user.LastName+" @"+user.Username))
		return nil
	})
}

// promptAuth asks for the sign-in details on the terminal.
type promptAuth struct{ p *ui.Prompter }

func (a promptAuth) Phone(context.Context) (string, error) {
	v, err := a.p.Ask("Telefon raqam (+998901234567):", false)
	if err != nil {
		return "", err
	}
	v = strings.ReplaceAll(v, " ", "")
	if !phoneNumber.MatchString(v) {
		return "", errors.New("raqamni +998901234567 ko'rinishida yozing")
	}
	return v, nil
}

func (a promptAuth) Code(context.Context, *tg.AuthSentCode) (string, error) {
	ui.Print(ui.Muted.Render("Kod Telegram ilovasiga keldi."))
	return a.p.Ask("Tasdiqlash kodi:", false)
}

func (a promptAuth) Password(context.Context) (string, error) {
	return a.p.Ask("Ikki bosqichli parol (2FA):", true)
}

func (promptAuth) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error { return nil }

func (promptAuth) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("bu raqamda Telegram akkaunt yo'q: avval Telegram ilovasida ro'yxatdan o'ting")
}
