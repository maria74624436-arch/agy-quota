package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func at(clock string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", "2026-12-15 "+clock, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

func geminiQuota(fiveHour, weekly bool) []Group {
	return []Group{
		{Name: "Gemini", Gemini: true, FiveHour: &Window{fraction: 1, Unstarted: fiveHour}, Weekly: &Window{fraction: 1, Unstarted: weekly}},
		{Name: "Claude", FiveHour: &Window{fraction: 1, Unstarted: true}, Weekly: &Window{fraction: 1, Unstarted: true}},
	}
}

func TestActivatorOnlyStartsGeminiWithinHours(t *testing.T) {
	h, err := parseHours("07:00-23:00")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		clock            string
		fiveHour, weekly bool
		want             int
	}{
		{"06:59", true, true, 0},
		{"07:00", true, true, 1},
		{"22:59", true, false, 1},
		{"23:00", true, true, 0},
		{"12:00", false, true, 1},
		{"12:00", false, false, 0}, // Claude alone is never a reason
	} {
		asked := 0
		now := at(test.clock)
		a := newActivator(h, func(context.Context) error { asked++; return nil }, func() time.Time { return now })
		a.run(context.Background(), geminiQuota(test.fiveHour, test.weekly))
		if asked != test.want {
			t.Errorf("%+v: asked %d times", test, asked)
		}
	}
}

func TestActivatorCooldown(t *testing.T) {
	h, err := parseHours("07:00-23:00")
	if err != nil {
		t.Fatal(err)
	}
	asked, fail := 0, error(nil)
	now := at("07:00")
	a := newActivator(h, func(context.Context) error { asked++; return fail }, func() time.Time { return now })
	step := func(clock string, fiveHour, weekly bool, want int) {
		t.Helper()
		now = at(clock)
		a.run(context.Background(), geminiQuota(fiveHour, weekly))
		if asked != want {
			t.Errorf("%s: asked %d times, want %d", clock, asked, want)
		}
	}
	step("07:00", true, false, 1)
	step("07:05", true, false, 1) // still looks unstarted: not asked again
	step("09:00", false, true, 2) // weekly ran out meanwhile
	step("12:00", true, false, 3)
	fail = errors.New("offline")
	step("17:00", true, false, 4)
	if !strings.Contains(a.status, "offline") {
		t.Errorf("status = %q", a.status)
	}
	step("17:25", true, false, 4)
	step("17:30", true, false, 5)
}

func TestActivatorWaitsWhileQuotaIsUsedUp(t *testing.T) {
	h, err := parseHours("07:00-23:00")
	if err != nil {
		t.Fatal(err)
	}
	for _, usedUp := range []string{"weekly", "5h"} {
		asked, fail := 0, errors.New("quota exhausted")
		now := at("07:00")
		a := newActivator(h, func(context.Context) error { asked++; return fail }, func() time.Time { return now })
		groups := geminiQuota(usedUp == "weekly", usedUp == "5h")
		window := groups[0].Weekly
		if usedUp == "5h" {
			window = groups[0].FiveHour
		}

		// A failure just before the quota ran out must not stay on screen.
		a.run(context.Background(), groups)
		if asked != 1 || a.status == "" {
			t.Fatalf("%s: asked %d times, status %q", usedUp, asked, a.status)
		}
		window.fraction = 0
		for now = at("07:05"); now.Before(at("22:00")); now = now.Add(5 * time.Minute) {
			a.run(context.Background(), groups)
		}
		if asked != 1 || a.status != "" {
			t.Errorf("%s used up: asked %d times, status %q", usedUp, asked, a.status)
		}

		window.fraction, fail = 1, nil
		a.run(context.Background(), groups)
		if asked != 2 {
			t.Errorf("%s refilled: asked %d times, want 2", usedUp, asked)
		}
	}
}

func TestActivatorDoneTimestampAndSharedSuccessCooldown(t *testing.T) {
	h, err := parseHours("00:00-24:00")
	if err != nil {
		t.Fatal(err)
	}
	now := at("07:00")
	asked := 0
	var fail error
	var askDuration time.Duration
	a := newActivator(h, func(context.Context) error {
		asked++
		now = now.Add(askDuration)
		return fail
	}, func() time.Time { return now })

	// 5h activation fails after 2 minutes: retry should wait 30m from 07:02.
	fail = errors.New("timeout")
	askDuration = 2 * time.Minute
	a.run(context.Background(), geminiQuota(true, false))
	if !strings.HasPrefix(a.status, "07:02:00  ") {
		t.Fatalf("status = %q, want 07:02:00 prefix", a.status)
	}
	now = at("07:31")
	a.run(context.Background(), geminiQuota(true, false))
	if asked != 1 {
		t.Fatalf("retried too early: asked = %d", asked)
	}

	// Weekly becomes due at 07:05 (after resetting test clock to 07:10) and succeeds:
	// the single answer also starts 5h, so 5h must not retry at 07:32.
	fail = nil
	askDuration = time.Minute
	now = at("07:10")
	a.run(context.Background(), geminiQuota(true, true))
	if asked != 2 {
		t.Fatalf("expected weekly to trigger ask: asked = %d", asked)
	}
	now = at("07:35")
	a.run(context.Background(), geminiQuota(true, false))
	if asked != 2 {
		t.Fatalf("5h should share 5h cooldown after successful ask: asked = %d", asked)
	}
}

func TestActivatorStatusClearsWhenRecoveredOrNextDay(t *testing.T) {
	h, err := parseHours("07:00-23:00")
	if err != nil {
		t.Fatal(err)
	}
	now := at("07:00")
	var fail error = errors.New("offline")
	a := newActivator(h, func(context.Context) error { return fail }, func() time.Time { return now })

	a.run(context.Background(), geminiQuota(true, false))
	if a.status == "" {
		t.Fatal("expected failure status")
	}
	// Window started externally -> stale failure status clears even outside retry time.
	now = at("07:05")
	a.run(context.Background(), geminiQuota(false, false))
	if a.status != "" {
		t.Errorf("expected failure status to clear, got %q", a.status)
	}

	// Success status clears on the next calendar day.
	fail = nil
	now = at("08:00")
	a.run(context.Background(), geminiQuota(true, false))
	if a.status == "" {
		t.Fatal("expected success status")
	}
	now = at("08:00").AddDate(0, 0, 1)
	a.run(context.Background(), geminiQuota(false, false))
	if a.status != "" {
		t.Errorf("expected status to clear on next day, got %q", a.status)
	}
}

func TestActivatorStripsMonotonicClockForCooldown(t *testing.T) {
	h, err := parseHours("00:00-24:00")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a := newActivator(h, func(context.Context) error { return nil }, func() time.Time { return now })
	a.run(context.Background(), geminiQuota(true, false))
	if a.nextTry["5h"].String() != a.nextTry["5h"].Round(0).String() {
		t.Errorf("nextTry retained monotonic clock: %s", a.nextTry["5h"])
	}
}

func TestParseHoursAllDayAndErrors(t *testing.T) {
	h, err := parseHours("00:00-24:00")
	if err != nil {
		t.Fatalf("00:00-24:00: %v", err)
	}
	if !h.contain(at("00:00")) || !h.contain(at("23:59")) {
		t.Errorf("all-day hours did not contain 00:00 or 23:59: %+v", h)
	}
	for _, bad := range []string{"", "7-23", "23:00-07:00", "24:00-24:00", "07:00-24:01", "07:00"} {
		if _, err := parseHours(bad); err == nil {
			t.Errorf("parseHours(%q) succeeded, want error", bad)
		}
	}
}

func TestActivateUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--activate", "07:00-23:00"},
		{"--watch", "5m", "--activate", ""},
		{"--watch", "5m", "--activate", "7-23"},
		{"--watch", "5m", "--activate", "23:00-07:00"},
	} {
		if code := run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit = %d", args, code)
		}
	}
}
