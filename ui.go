package main

// Small terminal UI kit: colours, banner, tables, prompts and a progress bar.
// No dependencies; colours are disabled when NO_COLOR is set or output is
// not a terminal.

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

var useColor = true

func initUI() {
	enableVT()
	if os.Getenv("NO_COLOR") != "" {
		useColor = false
	}
	if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
		useColor = false
	}
}

func c(code, s string) string {
	if !useColor {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func bold(s string) string   { return c("1", s) }
func dim(s string) string    { return c("2", s) }
func red(s string) string    { return c("31", s) }
func green(s string) string  { return c("32", s) }
func yellow(s string) string { return c("33", s) }
func cyan(s string) string   { return c("36", s) }

const banner = `
 ____  ____  _   _       _
/ ___||  _ \| \ | | __ _| |_ ___  _ __
\___ \| | | |  \| |/ _` + "`" + ` | __/ _ \| '__|
 ___) | |_| | |\  | (_| | || (_) | |
|____/|____/|_| \_|\__,_|\__\___/|_|`

func printBanner() {
	fmt.Println(bold(cyan(banner)))
	fmt.Println(dim(fmt.Sprintf(T("   RAW SD card rescue · v%s · Made by gpsn0w & Claude"), version)))
	fmt.Println()
}

func dot(level string) string {
	switch level {
	case LvlOK:
		return green("●")
	case LvlWarn:
		return yellow("●")
	case LvlBad:
		return red("●")
	}
	return cyan("●")
}

func printFindings(a *Analysis) {
	fmt.Printf(T("%s · %s · layout: %s · sector 0: %s")+"\n", bold(a.Path), human(a.Size), bold(T(a.Layout)), T(a.Sector0))
	for _, f := range a.Findings {
		fmt.Printf("  %s %s\n", dot(f.Level), f.Msg)
	}
	for _, v := range a.Volumes {
		fmt.Printf("  %s "+T("%s at sector %d, %s %s")+"\n", cyan("→"), bold(v.FsType), v.Start/Sector, human(v.Size), dim("("+T(v.Source)+")"))
	}
}

func width(s string) int { return utf8.RuneCountInString(s) }

func table(title string, header []string, rows [][]string) {
	w := make([]int, len(header))
	for i, h := range header {
		w[i] = width(h)
	}
	for _, r := range rows {
		for i, cell := range r {
			w[i] = max(w[i], width(cell))
		}
	}
	line := func(l, m, r string) string {
		var parts []string
		for _, x := range w {
			parts = append(parts, strings.Repeat("─", x+2))
		}
		return l + strings.Join(parts, m) + r
	}
	row := func(cells []string, style func(string) string) {
		fmt.Print("│")
		for i, cell := range cells {
			fmt.Print(" " + style(cell) + strings.Repeat(" ", w[i]-width(cell)) + " │")
		}
		fmt.Println()
	}
	if title != "" {
		fmt.Println(bold(title))
	}
	fmt.Println(line("┌", "┬", "┐"))
	row(header, bold)
	fmt.Println(line("├", "┼", "┤"))
	for _, r := range rows {
		row(r, func(s string) string { return s })
	}
	fmt.Println(line("└", "┴", "┘"))
}

func panel(title, body, color string) {
	lines := strings.Split(body, "\n")
	wd := width(title) + 2
	for _, l := range lines {
		wd = max(wd, width(l))
	}
	paint := func(s string) string { return c(color, s) }
	fmt.Println(paint("╭─ " + title + " " + strings.Repeat("─", wd-width(title)-1) + "╮"))
	for _, l := range lines {
		fmt.Println(paint("│") + " " + l + strings.Repeat(" ", wd-width(l)) + " " + paint("│"))
	}
	fmt.Println(paint("╰" + strings.Repeat("─", wd+2) + "╯"))
}

var stdin = bufio.NewReader(os.Stdin)

func ask(q, def string) string {
	if def != "" {
		fmt.Printf("%s %s: ", q, dim("["+def+"]"))
	} else {
		fmt.Printf("%s: ", q)
	}
	s, err := stdin.ReadString('\n')
	s = strings.TrimSpace(s)
	if err != nil && s == "" {
		fmt.Println()
		return def
	}
	if s == "" {
		return def
	}
	return s
}

// askWord asks for the confirmation word before anything is written to a card.
func askWord(what string) bool {
	a := strings.ToUpper(ask(fmt.Sprintf(T("Type %s %s, or press Enter to skip"), red(T("REPAIR")), what), ""))
	return a == "REPAIR" || a == "ПОПРАВИ" || a == "POPRAVI"
}

func confirm(q string, def bool) bool {
	d := T("y/N")
	if def {
		d = T("Y/n")
	}
	for {
		a := strings.ToLower(ask(q, d))
		switch a {
		case "y", "yes", "d", "д", "да", "da":
			return true
		case "n", "no", "н", "не", "ne":
			return false
		case strings.ToLower(d):
			return def
		}
	}
}

// Progress is a single-line bar with speed and ETA.
type Progress struct {
	label    string
	total    int64
	started  time.Time
	lastDraw time.Time
	done     int64
	extra    string
	full     bool
}

func NewProgress(label string, total int64) *Progress {
	return &Progress{label: label, total: max(total, 1), started: time.Now()}
}

func (p *Progress) Update(done int64, extra string) {
	p.done, p.extra = done, extra
	if !useColor && done < p.total {
		return
	}
	if time.Since(p.lastDraw) < 120*time.Millisecond && done < p.total {
		return
	}
	p.lastDraw = time.Now()
	p.draw()
	p.full = p.done >= p.total
}

func (p *Progress) SetLabel(l string) { p.label = l }

func (p *Progress) draw() {
	frac := float64(p.done) / float64(p.total)
	frac = min(max(frac, 0), 1)
	const barW = 28
	fill := int(frac * barW)
	bar := c("36", strings.Repeat("━", fill)) + dim(strings.Repeat("━", barW-fill))
	el := time.Since(p.started).Seconds()
	speed := ""
	eta := ""
	if el > 0.5 && p.done > 0 {
		sp := float64(p.done) / el
		speed = human(int64(sp)) + "/s"
		if frac < 1 {
			eta = T("ETA ") + (time.Duration(float64(p.total-p.done)/sp) * time.Second).Round(time.Second).String()
		}
	}
	clear := "\r\x1b[2K"
	if !useColor {
		clear = ""
	}
	fmt.Printf("%s%s %s %5.1f%% %s %s %s", clear, p.label, bar, frac*100, dim(speed), dim(eta), p.extra)
}

func (p *Progress) Done() {
	p.done = max(p.done, p.total)
	if useColor || !p.full {
		p.draw()
	}
	fmt.Println()
}

func sortedKeys[V any](m map[string]V) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
