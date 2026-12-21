package main

import (
	"fmt"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
)

var (
	colAccent = lipgloss.Color("#D9272E") // MEGA red
	colGood   = lipgloss.Color("#3DDC97")
	colWarn   = lipgloss.Color("#FFB84D")
	colBad    = lipgloss.Color("#FF5F6D")
	colMuted  = lipgloss.Color("#8A8F98")

	styleTitle  = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styleMuted  = lipgloss.NewStyle().Foreground(colMuted)
	styleGood   = lipgloss.NewStyle().Foreground(colGood).Bold(true)
	styleWarn   = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	styleBad    = lipgloss.NewStyle().Foreground(colBad).Bold(true)
	styleKey    = lipgloss.NewStyle().Foreground(colMuted).Width(20)
	styleValue  = lipgloss.NewStyle().Bold(true)
	stylePanel  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colAccent).Padding(0, 2)
	styleHeader = lipgloss.NewStyle().Bold(true).Foreground(colAccent).Padding(0, 1)
	styleCell   = lipgloss.NewStyle().Padding(0, 1)
)

// panel draws a titled box of label/value rows.
func panel(title string, rows ...[2]string) string {
	lines := []string{styleTitle.Render(title), ""}
	for _, r := range rows {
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

func section(title string) {
	lipgloss.Println("\n" + styleTitle.Render(title))
}

func okLine(format string, a ...any) {
	lipgloss.Println(styleGood.Render("✓ ") + fmt.Sprintf(format, a...))
}

func warnLine(format string, a ...any) {
	lipgloss.Println(styleWarn.Render("! ") + fmt.Sprintf(format, a...))
}

func failLine(format string, a ...any) {
	lipgloss.Fprintln(os.Stderr, styleBad.Render("✗ ")+fmt.Sprintf(format, a...))
}

// step says what a slow call is doing, so the terminal does not look stuck.
func step(format string, a ...any) {
	lipgloss.Println(styleMuted.Render("… " + fmt.Sprintf(format, a...)))
}

// hint shows a command to run next.
func hint(text, command string) {
	lipgloss.Println(styleMuted.Render(text+": ") + styleValue.Render(command))
}
