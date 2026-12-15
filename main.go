// Command agy-quota shows the 5-hour and weekly quota left for the account
// Antigravity CLI (agy) is signed in to, as reported by `agy usage`. With
// --activate it also starts the Gemini quota windows.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const minInterval = 30 * time.Second

const usageText = `agy-quota - 5-hour and weekly quota of the account agy is signed in to

Usage:
  agy-quota               Show the quota once
  agy-quota --watch 5m    Refresh it every 5 minutes (at least 30s) until Ctrl-C
  agy-quota --watch 5m --activate 07:00-23:00
                          Also start the Gemini 5-hour and weekly windows between
                          these hours by asking agy a one-word question. This
                          uses a little quota.
  agy-quota --watch 5m --log FILE
                          Append to FILE instead of printing. At 1 MiB it is
                          renamed to FILE.1, replacing the previous one.

AGY_PATH names the agy binary when it is not on PATH. NO_COLOR disables colors.
`

type app struct {
	out   io.Writer
	agy   *agyCLI
	clear bool // redraw in place (terminal)
	color bool
	// activate, when set, starts unstarted Gemini windows while watching.
	activate *activator
}

// report is one successful lookup.
type report struct {
	groups []Group
	at     time.Time
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agy-quota", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usageText) }
	interval := flags.Duration("watch", 0, "")
	activate := flags.String("activate", "", "")
	logPath := flags.String("log", "", "")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	watching := given["watch"]
	if flags.NArg() > 0 || (watching && *interval < minInterval) {
		fmt.Fprintf(stderr, "error: expected no arguments, or --watch with an interval of at least %s\n", exactDuration(minInterval))
		return 2
	}
	agy := newAgyCLI()
	var starter *activator
	if given["activate"] {
		activeHours, err := parseHours(*activate)
		if err == nil && !watching {
			err = errors.New("--activate needs --watch")
		}
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 2
		}
		starter = newActivator(activeHours, agy.ask, agy.now)
	}

	if given["log"] {
		if !watching || *logPath == "" {
			fmt.Fprintln(stderr, "error: --log needs a file name and --watch")
			return 2
		}
		log := &logFile{path: *logPath, limit: logLimit}
		if _, err := log.Write(nil); err != nil { // report a bad path now
			fmt.Fprintf(stderr, "error: cannot write the log: %v\n", err)
			return 2
		}
		stdout = log
	}

	terminal := isTerminal(stdout)
	a := &app{
		out:      stdout,
		agy:      agy,
		clear:    terminal,
		color:    terminal && os.Getenv("NO_COLOR") == "",
		activate: starter,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if watching {
		a.watch(ctx, *interval)
		return 0
	}
	current, err := a.lookup(ctx)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	a.print(stdout, current)
	return 0
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func (a *app) lookup(ctx context.Context) (*report, error) {
	groups, err := a.agy.usage(ctx)
	if err != nil {
		return nil, err
	}
	return &report{groups: groups, at: a.agy.now()}, nil
}

// watch refreshes until ctx ends. A failed round keeps the last result on
// screen, marked with its age, and the next round tries again.
func (a *app) watch(ctx context.Context, interval time.Duration) {
	var last *report
	for {
		current, err := a.lookup(ctx)
		var attempted bool
		if err == nil && a.activate != nil {
			var ok bool
			attempted, ok = a.activate.run(ctx, current.groups)
			if ok {
				// Show the started windows. The result above stays if this fails.
				if after, afterErr := a.lookup(ctx); afterErr == nil {
					current = after
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		// One write per round, so that log rotation cannot split it.
		var round bytes.Buffer
		if a.clear {
			fmt.Fprint(&round, "\x1b[H\x1b[2J")
		}
		if err == nil {
			last = current
		}
		if last != nil {
			a.print(&round, last)
		}
		if err != nil {
			fmt.Fprintln(&round, a.paint("31", fmt.Sprintf("%s  refresh failed: %v", a.agy.now().Format("15:04:05"), err)))
		}
		if a.activate != nil && a.activate.status != "" && (a.clear || attempted) {
			fmt.Fprintln(&round, a.paint("2", a.activate.status))
		}
		fmt.Fprintln(&round, a.paint("2", fmt.Sprintf("Refreshes every %s. Ctrl-C to quit.", exactDuration(interval))))
		if !a.clear {
			fmt.Fprintln(&round)
		}
		a.out.Write(round.Bytes())
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

type cell struct{ text, color string }

func (a *app) print(out io.Writer, r *report) {
	fmt.Fprintf(out, "Antigravity quota  %s\n", a.paint("2", "updated "+r.at.Format("15:04:05")))

	now := a.agy.now()
	rows := [][]cell{{{text: "GROUP"}, {text: "5H LEFT"}, {text: "WEEKLY LEFT"}}}
	for _, group := range r.groups {
		name := group.Name
		if name == "" {
			name = "-"
		}
		rows = append(rows, []cell{{text: name}, windowCell(group.FiveHour, now), windowCell(group.Weekly, now)})
	}
	var widths [3]int
	for _, row := range rows {
		for i, c := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(c.text))
		}
	}
	for _, row := range rows {
		for i, c := range row {
			fmt.Fprint(out, a.paint(c.color, c.text))
			if i < len(row)-1 {
				fmt.Fprint(out, strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.text)+2))
			}
		}
		fmt.Fprintln(out)
	}
}

func windowCell(w *Window, now time.Time) cell {
	if w == nil {
		return cell{text: "-"}
	}
	c := cell{text: fmt.Sprintf("%d%%", w.Percent), color: "32"}
	switch {
	case w.Percent <= 10:
		c.color = "31"
	case w.Percent <= 30:
		c.color = "33"
	}
	if w.Unstarted {
		c.text += " (not started)"
	} else if w.ResetsAt.After(now) {
		c.text += " (resets in " + shortDuration(w.ResetsAt.Sub(now)) + ")"
	}
	return c
}

func (a *app) paint(code, text string) string {
	if !a.color || code == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// shortDuration prints the two largest units: 6d 22h, 3h 40m, 5m, 30s.
func shortDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(d.Seconds())))
	}
	minutes := int(d.Round(time.Minute) / time.Minute)
	units := []struct {
		size int
		name string
	}{{24 * 60, "d"}, {60, "h"}, {1, "m"}}
	var parts []string
	for _, unit := range units {
		if n := minutes / unit.size; n > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", n, unit.name))
			minutes %= unit.size
		}
	}
	return strings.Join(parts[:min(2, len(parts))], " ")
}

// exactDuration is d.String() without trailing zero units: 5m, 1m30s, 1h.
func exactDuration(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}
