package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	activationModel   = "gemini-4-hydrogen-low" // the cheapest Gemini model
	activationTimeout = 3 * time.Minute

	// A window is not activated twice within activationCooldown, even if it
	// still looks unstarted, so a wrong guess cannot burn quota every round.
	activationCooldown = fiveHours
	activationRetry    = 30 * time.Minute // after agy failed
)

// hours is a daily local time range, start inclusive and end exclusive.
type hours struct{ start, end time.Duration }

func parseHours(value string) (hours, error) {
	from, to, ok := strings.Cut(value, "-")
	if !ok {
		return hours{}, fmt.Errorf("invalid hours %q; use a range within one day such as 07:00-23:00", value)
	}
	start, startErr := time.Parse("15:04", from)
	var end time.Duration
	var endErr error
	if to == "24:00" {
		end = 24 * time.Hour
	} else {
		var endTime time.Time
		endTime, endErr = time.Parse("15:04", to)
		end = sinceMidnight(endTime)
	}
	startDur := sinceMidnight(start)
	if startErr != nil || endErr != nil || startDur >= end {
		return hours{}, fmt.Errorf("invalid hours %q; use a range within one day such as 07:00-23:00", value)
	}
	return hours{startDur, end}, nil
}

func sinceMidnight(t time.Time) time.Duration {
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func (h hours) contain(t time.Time) bool {
	now := sinceMidnight(t)
	return now >= h.start && now < h.end
}

// activator starts the Gemini windows by asking agy one tiny question.
type activator struct {
	hours hours
	ask   func(ctx context.Context) error
	now   func() time.Time
	// nextTry holds, per window, when it may be activated again (wall clock).
	nextTry      map[string]time.Time
	status       string // last attempt, shown under the table
	statusAt     time.Time
	statusFailed bool
}

func newActivator(h hours, ask func(ctx context.Context) error, now func() time.Time) *activator {
	if now == nil {
		now = time.Now
	}
	return &activator{hours: h, ask: ask, now: now, nextTry: map[string]time.Time{}}
}

func (a *activator) clearStatus() {
	a.status = ""
	a.statusAt = time.Time{}
	a.statusFailed = false
}

// run activates the unstarted Gemini windows in groups, if any. One question
// starts both. It reports whether an activation was attempted and whether it
// succeeded.
func (a *activator) run(ctx context.Context, groups []Group) (attempted, ok bool) {
	// Strip the monotonic clock reading so cooldowns track wall-clock time
	// across macOS sleep.
	start := a.now().Round(0)
	if a.status != "" && !sameDay(a.statusAt, start) {
		a.clearStatus()
	}
	var gemini *Group
	for i := range groups {
		if groups[i].Gemini {
			gemini = &groups[i]
			break
		}
	}
	if gemini == nil {
		return false, false
	}
	var unstarted, due []string
	var exhausted bool // agy cannot answer while either window is used up
	for _, w := range []struct {
		name   string
		window *Window
	}{{"5h", gemini.FiveHour}, {"weekly", gemini.Weekly}} {
		if w.window == nil {
			continue
		}
		if w.window.fraction == 0 {
			exhausted = true
		}
		if w.window.Unstarted {
			unstarted = append(unstarted, w.name)
			if !start.Before(a.nextTry[w.name]) {
				due = append(due, w.name)
			}
		}
	}
	if (len(unstarted) == 0 || exhausted) && a.statusFailed {
		a.clearStatus()
	}
	if !a.hours.contain(start) || len(due) == 0 || exhausted {
		return false, false
	}
	err := a.ask(ctx)
	if ctx.Err() != nil {
		return false, false
	}
	done := a.now().Round(0)
	wait, result := activationCooldown, "asked Gemini to start the "+strings.Join(due, " and ")+" window"
	targets := unstarted // one answer starts every unstarted Gemini window
	if err != nil {
		wait = activationRetry
		targets = due
		result = fmt.Sprintf("could not start the %s window (retry in %s): %v", strings.Join(due, " and "), exactDuration(wait), err)
	}
	for _, name := range targets {
		a.nextTry[name] = done.Add(wait)
	}
	a.status = done.Format("15:04:05") + "  " + result
	a.statusAt = done
	a.statusFailed = err != nil
	return true, err == nil
}

// ask sends one question in plan mode, so the agent changes nothing.
func (a *agyCLI) ask(ctx context.Context) error {
	_, err := a.run(ctx, activationTimeout, "--model", activationModel, "--mode", "plan",
		"--disable-slash-commands", "-p", "Reply with the single word OK.")
	return err
}
