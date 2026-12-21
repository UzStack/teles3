// Package termui is the look of the command-line tools: colored status
// lines, titled boxes, tables and plain prompts.
package termui

import (
	"bufio"
	"fmt"
	"image/color"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"golang.org/x/term"
)

var (
	colGood  = lipgloss.Color("#3DDC97")
	colWarn  = lipgloss.Color("#FFB84D")
	colBad   = lipgloss.Color("#FF5F6D")
	colMuted = lipgloss.Color("#8A8F98")

	Good    = lipgloss.NewStyle().Foreground(colGood).Bold(true)
	Caution = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	Bad     = lipgloss.NewStyle().Foreground(colBad).Bold(true)
	Muted   = lipgloss.NewStyle().Foreground(colMuted)
	Value   = lipgloss.NewStyle().Bold(true)
	Title   lipgloss.Style

	key    = lipgloss.NewStyle().Foreground(colMuted).Width(20)
	cell   = lipgloss.NewStyle().Padding(0, 1)
	box    lipgloss.Style
	header lipgloss.Style
)

func init() { SetAccent(lipgloss.Color("#7C5CFF")) }

// SetAccent picks the color of titles, boxes and table headers. Each tool
// calls it once at start.
func SetAccent(c color.Color) {
	Title = lipgloss.NewStyle().Bold(true).Foreground(c)
	box = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(c).Padding(0, 2)
	header = lipgloss.NewStyle().Bold(true).Foreground(c).Padding(0, 1)
}

// Panel draws a titled box of label/value rows.
func Panel(title string, rows ...[2]string) string {
	lines := []string{Title.Render(title), ""}
	for _, r := range rows {
		lines = append(lines, key.Render(r[0])+Value.Render(r[1]))
	}
	return box.Render(strings.Join(lines, "\n"))
}

func NewTable(headers ...string) *table.Table {
	return table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(colMuted)).
		Headers(headers...).
		StyleFunc(func(row, _ int) lipgloss.Style {
			if row == table.HeaderRow {
				return header
			}
			return cell
		})
}

func Print(s string) { lipgloss.Println(s) }

func Section(title string) { lipgloss.Println("\n" + Title.Render(title)) }

func OK(format string, a ...any) { lipgloss.Println(Good.Render("✓ ") + fmt.Sprintf(format, a...)) }

func Warn(format string, a ...any) {
	lipgloss.Println(Caution.Render("! ") + fmt.Sprintf(format, a...))
}

func Fail(format string, a ...any) {
	lipgloss.Fprintln(os.Stderr, Bad.Render("✗ ")+fmt.Sprintf(format, a...))
}

// Step says what a slow call is doing, so the terminal does not look stuck.
func Step(format string, a ...any) {
	lipgloss.Println(Muted.Render("… " + fmt.Sprintf(format, a...)))
}

// Hint shows a command to run next.
func Hint(text, command string) { lipgloss.Println(Muted.Render(text+": ") + Value.Render(command)) }

// Bytes is n in binary units, e.g. 1.5 GiB.
func Bytes(n int64) string {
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

// Prompter reads answers from stdin: on a terminal secrets are not echoed;
// from a pipe each answer is one line, so scripts can answer too.
type Prompter struct {
	in       *bufio.Reader
	terminal bool
}

func NewPrompter() *Prompter {
	return &Prompter{in: bufio.NewReader(os.Stdin), terminal: term.IsTerminal(int(os.Stdin.Fd()))}
}

func (p *Prompter) Ask(label string, secret bool) (string, error) {
	if p.terminal {
		lipgloss.Print(Title.Render("? ") + Value.Render(label) + " ")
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
