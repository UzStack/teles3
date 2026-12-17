package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"charm.land/huh/v2"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"golang.org/x/term"

	"teles3/internal/telegram"
)

var phoneNumber = regexp.MustCompile(`^\+?[0-9]{7,15}$`)

func runLogin(ctx context.Context, cfg config, name string) error {
	client, err := telegram.NewClient(tgConfig(cfg), name)
	if err != nil {
		return err
	}
	return client.Run(ctx, func(ctx context.Context) error {
		var user *tg.User
		if term.IsTerminal(int(os.Stdin.Fd())) {
			user, err = telegram.LoginWith(ctx, client, formAuth{account: name})
		} else {
			user, err = telegram.Login(ctx, client, os.Stdin, os.Stdout)
		}
		if err != nil {
			return err
		}
		okLine("%q akkauntiga kirildi: %s", name, strings.TrimSpace(user.FirstName+" "+user.LastName+" @"+user.Username))
		return nil
	})
}

// formAuth asks for the sign-in details in terminal forms.
type formAuth struct {
	account string
}

func (a formAuth) ask(title, description string, secret bool, validate func(string) error) (string, error) {
	var v string
	in := huh.NewInput().Title(title).Description(description).Value(&v).Validate(validate)
	if secret {
		in.EchoMode(huh.EchoModePassword)
	}
	if err := runForm(huh.NewGroup(in)); err != nil {
		return "", err
	}
	return strings.TrimSpace(v), nil
}

func (a formAuth) Phone(context.Context) (string, error) {
	return a.ask(fmt.Sprintf("📱 %q uchun telefon raqami", a.account), "Xalqaro ko'rinishda, masalan +998901234567", false,
		func(s string) error {
			if !phoneNumber.MatchString(strings.ReplaceAll(strings.TrimSpace(s), " ", "")) {
				return errors.New("raqamni +998901234567 ko'rinishida yozing")
			}
			return nil
		})
}

func (a formAuth) Code(context.Context, *tg.AuthSentCode) (string, error) {
	return a.ask("✉️  Tasdiqlash kodi", "Telegram ilovasiga kelgan 5 xonali kod", false, func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("kodni yozing")
		}
		return nil
	})
}

func (a formAuth) Password(context.Context) (string, error) {
	return a.ask("🔐 Ikki bosqichli parol", "Akkauntda 2FA yoqilgan: parol hech qayerda saqlanmaydi", true, func(s string) error {
		if s == "" {
			return errors.New("parolni yozing")
		}
		return nil
	})
}

func (formAuth) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error { return nil }

func (formAuth) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("bu raqamda Telegram akkaunt yo'q: avval Telegram ilovasida ro'yxatdan o'ting")
}
