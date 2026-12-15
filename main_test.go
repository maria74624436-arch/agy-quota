package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

const usageJSON = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
 {"name":"Gemini Models","buckets":[
  {"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9,"reset_time":"2026-12-22T10:00:00Z"},
  {"id":"gemini-5h","window":"5h","remaining_fraction":0.33,"reset_time":"2026-12-15T15:40:00Z"}]},
 {"name":"Other","buckets":[
  {"id":"3p-weekly","window":"weekly","remaining_fraction":0.05},
  {"id":"3p-5h","window":"5h","remaining_fraction":1}]}]}}}`

// fakeAgy is a shell script standing in for agy. It logs its arguments and
// working directory.
type fakeAgy struct {
	t   *testing.T
	dir string
}

func newFakeAgy(t *testing.T, script string) (*fakeAgy, *agyCLI) {
	f := &fakeAgy{t: t, dir: t.TempDir()}
	f.write("usage.json", usageJSON)
	f.set(script)
	return f, &agyCLI{path: filepath.Join(f.dir, "agy"), now: func() time.Time { return testNow }, waitDelay: 5 * time.Second}
}

func (f *fakeAgy) write(name, text string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(text), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeAgy) set(script string) {
	f.write("agy.new", "#!/bin/sh\ncd_from=$PWD; D='"+f.dir+"'\necho \"$cd_from|$*\" >> \"$D/log\"\n"+script+"\n")
	if err := os.Rename(filepath.Join(f.dir, "agy.new"), filepath.Join(f.dir, "agy")); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeAgy) log() []string {
	raw, _ := os.ReadFile(filepath.Join(f.dir, "log"))
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func TestShowsEveryGroup(t *testing.T) {
	fake, agy := newFakeAgy(t, `echo "Fetching..." >&2; cat "$D/usage.json"`)
	out := &bytes.Buffer{}
	a := &app{out: out, agy: agy}
	current, err := a.lookup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a.print(out, current)
	want := strings.Join([]string{
		"Antigravity quota  updated 12:00:00",
		"GROUP          5H LEFT                 WEEKLY LEFT",
		"Gemini Models  33% (resets in 3h 40m)  90% (resets in 6d 22h)",
		"Other          100% (not started)      5%",
		"",
	}, "\n")
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
	dir, args, _ := strings.Cut(fake.log()[0], "|")
	if args != "usage --json" {
		t.Errorf("args = %q", args)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("temporary directory %s was left behind", dir)
	}
}

func TestUsageFailures(t *testing.T) {
	for script, want := range map[string]string{
		`echo starting; echo "not signed in" >&2; exit 1`:  "not signed in",
		`echo "flag not defined"; exit 2`:                  "flag not defined",
		`echo "plain text"`:                                "unexpected",
		`echo '{"command":{"data":{"groups":[]}}}'`:        "no 5-hour or weekly quota",
		`echo '{"status":"ERROR","error":"auth expired"}'`: "auth expired",
	} {
		_, agy := newFakeAgy(t, script)
		if _, err := agy.usage(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", script, err)
		}
	}
	missing := &agyCLI{path: "agy-that-does-not-exist", now: time.Now}
	if _, err := missing.usage(context.Background()); err == nil || !strings.Contains(err.Error(), "AGY_PATH") {
		t.Errorf("missing agy: err = %v", err)
	}
	missing.path = filepath.Join(t.TempDir(), "agy")
	if _, err := missing.usage(context.Background()); err == nil || !strings.Contains(err.Error(), "not found at "+missing.path) {
		t.Errorf("missing agy at a path: err = %v", err)
	}
	_, slow := newFakeAgy(t, "exec sleep 5")
	if _, err := slow.run(context.Background(), 50*time.Millisecond, "usage"); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("slow agy: err = %v", err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := slow.run(cancelCtx, 5*time.Second, "usage"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled agy: err = %v, want context.Canceled", err)
	}
}

func TestUsageSurvivesLeftoverProcess(t *testing.T) {
	_, agy := newFakeAgy(t, `sleep 3 & cat "$D/usage.json"`)
	agy.waitDelay = 100 * time.Millisecond
	groups, err := agy.usage(context.Background())
	if err != nil || len(groups) != 2 {
		t.Errorf("groups = %v, err = %v", groups, err)
	}

	_, agy = newFakeAgy(t, `sleep 3 & echo "not signed in" >&2; exit 1`)
	agy.waitDelay = 100 * time.Millisecond
	if _, err := agy.usage(context.Background()); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Errorf("failed agy: err = %v", err)
	}
}

func TestAgyPath(t *testing.T) {
	fake, _ := newFakeAgy(t, `cat "$D/usage.json"`)
	t.Chdir(fake.dir)
	t.Setenv("AGY_PATH", "./agy")
	if _, err := newAgyCLI().usage(context.Background()); err != nil {
		t.Errorf("relative AGY_PATH: %v", err)
	}
	for value, want := range map[string]string{"": "agy", "agy-beta": "agy-beta", "/opt/agy": "/opt/agy"} {
		t.Setenv("AGY_PATH", value)
		if got := newAgyCLI().path; got != want {
			t.Errorf("AGY_PATH=%q: path = %q, want %q", value, got, want)
		}
	}
}

func TestUnstartedWindows(t *testing.T) {
	for _, test := range []struct {
		name     string
		fraction float64
		window   string
		left     time.Duration // 0: no reset time
		want     bool
	}{
		{"no reset time", 1, "5h", 0, true},
		{"reset moves with now", 1, "5h", fiveHours + 5*time.Second, true},
		{"running at 100%", 1, "5h", 4*time.Hour + 30*time.Minute, false},
		{"just started", 0.99947, "5h", fiveHours, false},
		{"weekly unstarted", 1, "weekly", oneWeek, true},
		{"weekly running", 1, "weekly", oneWeek - time.Hour, false},
	} {
		bucket := usageBucket{ID: "gemini-" + test.window, Window: test.window, Remaining: &test.fraction}
		if test.left > 0 {
			bucket.ResetTime = testNow.Add(test.left).Format(time.RFC3339)
		}
		group := readGroups([]usageGroup{{Buckets: []usageBucket{bucket}}}, testNow)[0]
		window := group.FiveHour
		if test.window == "weekly" {
			window = group.Weekly
		}
		if !group.Gemini || window.Unstarted != test.want {
			t.Errorf("%s: gemini %v, unstarted %v", test.name, group.Gemini, window.Unstarted)
		}
	}

	// Unparseable non-empty reset_time must not be treated as unstarted.
	one := 1.0
	bad := usageBucket{ID: "gemini-5h", Window: "5h", Remaining: &one, ResetTime: "not-a-timestamp"}
	group := readGroups([]usageGroup{{Buckets: []usageBucket{bad}}}, testNow)[0]
	if group.FiveHour.Unstarted {
		t.Errorf("unparseable reset_time was marked unstarted")
	}

	// lower() compares raw fractions rather than rounded integer percentages.
	justStarted := 0.99947
	bUnstarted := usageBucket{ID: "gemini-5h", Window: "5h", Remaining: &one}
	bStarted := usageBucket{ID: "gemini-5h", Window: "5h", Remaining: &justStarted, ResetTime: testNow.Add(fiveHours).Format(time.RFC3339)}
	for _, buckets := range [][]usageBucket{{bUnstarted, bStarted}, {bStarted, bUnstarted}} {
		g := readGroups([]usageGroup{{Buckets: buckets}}, testNow)[0]
		if g.FiveHour.Unstarted {
			t.Errorf("expected started bucket to win over unstarted bucket")
		}
	}
}

// stopAfter ends the watch once n rounds were printed.
type stopAfter struct {
	bytes.Buffer
	n     int
	after func(round int)
	stop  func()
}

func (w *stopAfter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if strings.Contains(string(p), "Ctrl-C to quit") {
		round := strings.Count(w.String(), "Ctrl-C to quit")
		w.after(round)
		if round >= w.n {
			w.stop()
		}
	}
	return n, err
}

func TestWatchKeepsLastResultAndRecovers(t *testing.T) {
	works := `cat "$D/usage.json"`
	fake, agy := newFakeAgy(t, works)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := &stopAfter{n: 3, stop: cancel, after: func(round int) {
		if round == 1 {
			fake.set(`echo offline >&2; exit 1`)
		} else {
			fake.set(works)
		}
	}}
	(&app{out: out, agy: agy}).watch(ctx, time.Millisecond)

	rounds := strings.Split(strings.TrimSpace(out.String()), "\n\n")
	if len(rounds) != 3 {
		t.Fatalf("rounds = %d:\n%s", len(rounds), out.String())
	}
	if !strings.Contains(rounds[1], "refresh failed") || !strings.Contains(rounds[1], "offline") || !strings.Contains(rounds[1], "33%") {
		t.Errorf("failed round:\n%s", rounds[1])
	}
	if strings.Contains(rounds[2], "failed") || !strings.Contains(rounds[2], "33%") {
		t.Errorf("recovered round:\n%s", rounds[2])
	}
}

func TestWatchActivatesAndShowsTheStartedWindow(t *testing.T) {
	fake, agy := newFakeAgy(t, `case "$1" in
usage) if [ -f "$D/asked" ]; then cat "$D/usage.json"; else sed 's/0.33/1/; s/T15:40/T17:00/' "$D/usage.json"; fi ;;
*) touch "$D/asked"; echo OK ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := &stopAfter{n: 2, stop: cancel, after: func(int) {}}
	allDay, err := parseHours("00:00-24:00")
	if err != nil {
		t.Fatal(err)
	}
	(&app{out: out, agy: agy, activate: newActivator(allDay, agy.ask, agy.now)}).watch(ctx, time.Millisecond)

	text := out.String()
	if !strings.Contains(text, "33% (resets in 3h 40m)") || !strings.Contains(text, "asked Gemini to start the 5h window") {
		t.Errorf("output:\n%s", text)
	}
	if count := strings.Count(text, "asked Gemini to start the 5h window"); count != 1 {
		t.Errorf("expected activation note once in non-terminal log mode, got %d:\n%s", count, text)
	}
	asked := 0
	for _, line := range fake.log() {
		if strings.Contains(line, "-p ") {
			asked++
			if !strings.Contains(line, "|--model gemini-4-hydrogen-low --mode plan --disable-slash-commands -p ") {
				t.Errorf("question = %q", line)
			}
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"status"}, {"--watch", "5s"}, {"--watch", "0s"}, {"--watch", "-5m"}, {"--watch", "x"}, {"--nope"}} {
		if code := run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit = %d", args, code)
		}
	}
	if code := run([]string{"--help"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("help exit = %d", code)
	}
}

func TestDurations(t *testing.T) {
	for d, want := range map[time.Duration]string{
		500 * time.Millisecond: "1s", 30 * time.Second: "30s", 5 * time.Minute: "5m", 220 * time.Minute: "3h 40m", 166*time.Hour + 5*time.Minute: "6d 22h",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%s) = %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		30 * time.Second: "30s", 90 * time.Second: "1m30s", 5 * time.Minute: "5m", time.Hour: "1h",
	} {
		if got := exactDuration(d); got != want {
			t.Errorf("exactDuration(%s) = %q, want %q", d, got, want)
		}
	}
	if isTerminal(&bytes.Buffer{}) {
		t.Errorf("bytes.Buffer reported as terminal")
	}
}
