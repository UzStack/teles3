package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"teles3/internal/mega"
)

var (
	emailAddress = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	twoFactor    = regexp.MustCompile(`^[0-9]{6}$`)
)

// prompter reads answers from stdin: on a terminal the password is not
// echoed; from a pipe each answer is one line, so scripts can sign in too.
type prompter struct {
	in       *bufio.Reader
	terminal bool
}

func newPrompter() *prompter {
	return &prompter{in: bufio.NewReader(os.Stdin), terminal: term.IsTerminal(int(os.Stdin.Fd()))}
}

func (p *prompter) ask(label string, secret bool) (string, error) {
	if p.terminal {
		lipgloss.Print(styleTitle.Render("? ") + styleValue.Render(label) + " ")
	}
	if secret && p.terminal {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(b), err
	}
	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("%s javob berilmadi", label)
	}
	line = strings.TrimRight(line, "\r\n")
	if !secret {
		line = strings.TrimSpace(line)
	}
	return line, nil
}

// runLogin signs account name in and keeps only its session: the password
// is used once and forgotten.
func runLogin(ctx context.Context, cfg config, name string) error {
	p := newPrompter()
	section(fmt.Sprintf("MEGA akkauntga kirish: %s", name))
	lipgloss.Println(styleMuted.Render("Parol faqat kirish uchun ishlatiladi: serverda u emas, faqat sessiya saqlanadi."))
	email, err := p.ask("Email:", false)
	if err != nil {
		return err
	}
	if !emailAddress.MatchString(email) {
		return errors.New("email noto'g'ri")
	}
	password, err := p.ask("Parol:", true)
	if err != nil {
		return err
	}
	if password == "" {
		return errors.New("parol bo'sh")
	}
	step("MEGA'ga ulanilmoqda (fayllar ro'yxati ham yuklanadi)")
	sess, err := mega.Login(email, password, "")
	if errors.Is(err, mega.ErrTwoFactor) {
		code, cerr := p.ask("Ikki bosqichli kod (6 raqam):", false)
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
	okLine("%s akkauntiga kirildi (%s)", styleValue.Render(name), sess.Email)
	return ctx.Err()
}
