package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	fiveHours    = 5 * time.Hour
	oneWeek      = 7 * 24 * time.Hour
	usageTimeout = 45 * time.Second
)

type Window struct {
	Percent  int
	fraction float64
	ResetsAt time.Time // zero when unknown
	// Unstarted is true when nothing was used and the clock is not running.
	// agy then reports no reset time, or one that keeps moving to a full
	// window from now.
	Unstarted bool
}

type Group struct {
	Name             string
	Gemini           bool
	FiveHour, Weekly *Window
}

// agyCLI talks to Google only through the official agy command. Antigravity's
// terms forbid using its OAuth tokens outside agy, so this program must never
// read them or call the service itself.
type agyCLI struct {
	path string
	now  func() time.Time
	// waitDelay is how long to wait for output once agy itself has exited.
	waitDelay time.Duration
}

func newAgyCLI() *agyCLI {
	path := os.Getenv("AGY_PATH")
	if path == "" {
		path = "agy"
	} else if strings.ContainsRune(path, filepath.Separator) {
		// agy runs in another directory, so a relative path must be resolved here.
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	return &agyCLI{path: path, now: time.Now, waitDelay: 5 * time.Second}
}

// run executes agy in an empty directory and returns its standard output.
func (a *agyCLI) run(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "agy-quota-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(runCtx, a.path, args...)
	command.Dir = dir
	command.Env = append(os.Environ(), "AGY_CLI_DISABLE_AUTO_UPDATE=1")
	command.Stdout, command.Stderr = &stdout, &stderr
	command.WaitDelay = a.waitDelay
	err = command.Run()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, errors.New("agy was not found on PATH; set AGY_PATH to its binary")
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("agy was not found at %s; set AGY_PATH to its binary", a.path)
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case runCtx.Err() != nil:
		return nil, fmt.Errorf("agy did not answer within %s", exactDuration(timeout))
	case errors.Is(err, exec.ErrWaitDelay):
		// agy succeeded, but a process it left behind kept the output open.
	case err != nil:
		detail := lastLine(stderr.String())
		if detail == "" {
			detail = lastLine(stdout.String())
		}
		return nil, fmt.Errorf("agy failed (%w): %s", err, detail)
	}
	return stdout.Bytes(), nil
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}

// usageReply is the part of `agy usage --json` that is shown.
type usageReply struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command struct {
		Data struct {
			Groups []usageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type usageGroup struct {
	Name    string        `json:"name"`
	Buckets []usageBucket `json:"buckets"`
}

type usageBucket struct {
	ID        string   `json:"id"`
	Window    string   `json:"window"`
	Remaining *float64 `json:"remaining_fraction"`
	ResetTime string   `json:"reset_time"`
}

func (a *agyCLI) usage(ctx context.Context) ([]Group, error) {
	raw, err := a.run(ctx, usageTimeout, "usage", "--json")
	if err != nil {
		return nil, err
	}
	var reply usageReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, errors.New("`agy usage --json` printed something unexpected; check it with `agy usage`")
	}
	if reply.Status != "" && reply.Status != "SUCCESS" {
		if reply.Error != "" {
			return nil, fmt.Errorf("agy reported %s: %s", reply.Status, reply.Error)
		}
		return nil, fmt.Errorf("agy reported status %s; check it with `agy usage`", reply.Status)
	}
	groups := readGroups(reply.Command.Data.Groups, a.now())
	if len(groups) == 0 {
		return nil, errors.New("agy reported no 5-hour or weekly quota; check it with `agy usage`")
	}
	return groups, nil
}

// readGroups keeps the most used bucket of each window in every group.
func readGroups(source []usageGroup, now time.Time) []Group {
	var groups []Group
	for _, from := range source {
		group := Group{Name: from.Name}
		for _, bucket := range from.Buckets {
			group.Gemini = group.Gemini || strings.HasPrefix(bucket.ID, "gemini-")
			switch bucket.Window {
			case "5h":
				group.FiveHour = lower(group.FiveHour, readWindow(bucket, fiveHours, now))
			case "weekly":
				group.Weekly = lower(group.Weekly, readWindow(bucket, oneWeek, now))
			}
		}
		if group.FiveHour != nil || group.Weekly != nil {
			groups = append(groups, group)
		}
	}
	return groups
}

func readWindow(bucket usageBucket, length time.Duration, now time.Time) *Window {
	if bucket.Remaining == nil {
		return nil
	}
	fraction := min(max(*bucket.Remaining, 0), 1)
	window := &Window{
		Percent:  int(math.Round(fraction * 100)),
		fraction: fraction,
	}
	var resetParsed bool
	if bucket.ResetTime != "" {
		if t, err := time.Parse(time.RFC3339, bucket.ResetTime); err == nil {
			window.ResetsAt = t
			resetParsed = true
		}
	}
	window.Unstarted = fraction == 1 &&
		(bucket.ResetTime == "" || (resetParsed && window.ResetsAt.After(now.Add(length-time.Minute))))
	return window
}

func lower(current, candidate *Window) *Window {
	if current == nil {
		return candidate
	}
	if candidate == nil {
		return current
	}
	if candidate.fraction != current.fraction {
		if candidate.fraction < current.fraction {
			return candidate
		}
		return current
	}
	if current.Unstarted && !candidate.Unstarted {
		return candidate
	}
	return current
}
