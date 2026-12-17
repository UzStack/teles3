package main

import (
	"charm.land/bubbles/v2/key"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"charm.land/huh/v2"
	"charm.land/huh/v2/spinner"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
)

var (
	colAccent = lipgloss.Color("#7C5CFF")
	colGood   = lipgloss.Color("#3DDC97")
	colWarn   = lipgloss.Color("#FFB84D")
	colBad    = lipgloss.Color("#FF5F6D")
	colMuted  = lipgloss.Color("#8A8F98")

	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styleMuted  = lipgloss.NewStyle().Foreground(colMuted)
	styleGood   = lipgloss.NewStyle().Foreground(colGood).Bold(true)
	styleWarn   = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	styleBad    = lipgloss.NewStyle().Foreground(colBad).Bold(true)
	styleKey    = lipgloss.NewStyle().Foreground(colMuted).Width(14)
	styleValue  = lipgloss.NewStyle().Bold(true)
	stylePanel  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colAccent).Padding(0, 2)
	styleHeader = lipgloss.NewStyle().Bold(true).Foreground(colAccent).Padding(0, 1)
	styleCell   = lipgloss.NewStyle().Padding(0, 1)

	formTheme = huh.ThemeFunc(huh.ThemeCharm)
)

// errCancelled is returned when the person leaves a form with Esc or Ctrl+C.
var errCancelled = errors.New("bekor qilindi")

// runForm shows a form that Esc leaves, going back.
func runForm(groups ...*huh.Group) error {
	return runFormEsc("orqaga", groups...)
}

// runFormEsc shows a form whose help line names what Esc (or Ctrl+C) does
// here; leaving that way returns errCancelled.
func runFormEsc(escAction string, groups ...*huh.Group) error {
	err := huh.NewForm(groups...).WithTheme(formTheme).WithKeyMap(formKeys(escAction)).Run()
	if errors.Is(err, huh.ErrUserAborted) {
		return errCancelled
	}
	return err
}

// formKeys makes Esc leave the form and puts the help line in Uzbek, with
// the Esc action on the key that is always shown (next or submit).
func formKeys(escAction string) *huh.KeyMap {
	k := huh.NewDefaultKeyMap()
	k.Quit = key.NewBinding(key.WithKeys("esc", "ctrl+c"))
	esc := " • esc " + escAction
	help := func(b *key.Binding, desc string) { b.SetHelp(b.Help().Key, desc) }
	for _, b := range []*key.Binding{&k.Input.Prev, &k.Text.Prev, &k.Select.Prev, &k.MultiSelect.Prev, &k.Note.Prev, &k.Confirm.Prev} {
		help(b, "oldingi")
	}
	help(&k.Input.Next, "keyingi"+esc)
	help(&k.Input.Submit, "tasdiqlash"+esc)
	help(&k.Input.AcceptSuggestion, "to'ldirish")
	help(&k.Text.Next, "keyingi"+esc)
	help(&k.Text.Submit, "tasdiqlash"+esc)
	help(&k.Select.Up, "yuqori")
	help(&k.Select.Down, "past")
	help(&k.Select.Next, "tanlash"+esc)
	help(&k.Select.Submit, "tanlash"+esc)
	// Esc means back here, not "leave the filter".
	k.Select.Filter.SetEnabled(false)
	help(&k.Confirm.Toggle, "almashtirish")
	help(&k.Confirm.Next, "keyingi"+esc)
	help(&k.Confirm.Submit, "tasdiqlash"+esc)
	help(&k.Note.Next, "davom"+esc)
	help(&k.Note.Submit, "davom"+esc)
	return k
}

// spin runs action behind a spinner titled with what is happening.
func spin(ctx context.Context, title string, action func(context.Context) error) error {
	var actionErr error
	err := spinner.New().Title(" " + title).Context(ctx).
		ActionWithErr(func(ctx context.Context) error {
			actionErr = action(ctx)
			return nil
		}).Run()
	if err != nil {
		return err
	}
	return actionErr
}

// screen starts a fresh page: forms leave their last view behind, which
// piles up in a menu loop.
func screen(subtitle string) {
	fmt.Print("\033[H\033[2J")
	lipgloss.Println(banner(subtitle) + "\n")
}

func banner(subtitle string) string {
	logo := styleTitle.Render("◆ TeleS3") + styleMuted.Render("  Telegram ustidagi S3 ombor")
	if subtitle == "" {
		return logo
	}
	return logo + "\n" + subtitle
}

// panel draws a titled box of label/value rows.
func panel(title string, rows ...[2]string) string {
	lines := []string{styleTitle.Render(title), ""}
	for _, r := range rows {
		if r[0] == "" {
			lines = append(lines, r[1])
			continue
		}
		lines = append(lines, styleKey.Render(r[0])+styleValue.Render(r[1]))
	}
	return stylePanel.Render(strings.Join(lines, "\n"))
}

func newTable(headers ...string) *table.Table {
	return table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(colMuted)).
		Headers(headers...).
		StyleFunc(func(row, _ int) lipgloss.Style {
			if row == table.HeaderRow {
				return styleHeader
			}
			return styleCell
		})
}

func okLine(format string, a ...any) {
	lipgloss.Println(styleGood.Render("✓ ") + fmt.Sprintf(format, a...))
}

func warnLine(format string, a ...any) {
	lipgloss.Println(styleWarn.Render("! ") + fmt.Sprintf(format, a...))
}

// failLine goes to stderr: a child command's errors must not mix with the
// lines the panel reads from its output.
func failLine(format string, a ...any) {
	lipgloss.Fprintln(os.Stderr, styleBad.Render("✗ ")+fmt.Sprintf(format, a...))
}

func waitEnter() error {
	err := runForm(huh.NewGroup(huh.NewNote().Title("").NextLabel("Orqaga").Next(true)))
	if errors.Is(err, errCancelled) {
		return nil
	}
	return err
}
