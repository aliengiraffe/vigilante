package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nicobistolfi/vigilante/internal/state"
	"github.com/nicobistolfi/vigilante/internal/testutil"
)

type stalledBranchRunner struct {
	testutil.FakeRunner
	t          *testing.T
	fallback   bool
	discovered map[string]int
}

func (r *stalledBranchRunner) Run(ctx context.Context, dir, name string, args ...string) (string, error) {
	if ctx.Err() != nil {
		r.t.Fatalf("scan context canceled: %v", ctx.Err())
	}
	if name == "git" {
		switch strings.Join(args, " ") {
		case "ls-remote --symref origin HEAD":
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
				r.t.Fatal("missing probe deadline")
			}
			short, cancel := context.WithTimeout(ctx, time.Millisecond)
			defer cancel()
			<-short.Done()
			return "", short.Err()
		case "symbolic-ref --short refs/remotes/origin/HEAD":
			if r.fallback {
				return "origin/local-main\n", nil
			}
			return "", errors.New("no local HEAD")
		case "branch --show-current":
			return "", errors.New("no current branch")
		}
	}
	if name == "gh" && len(args) > 3 && args[0] == "issue" && args[1] == "list" {
		r.discovered[args[3]]++
		return `[{"number":1,"title":"discovered","labels":[]}]`, nil
	}
	return r.FakeRunner.Run(ctx, dir, name, args...)
}

func TestScanContinuesAfterDefaultBranchProbeTimeout(t *testing.T) {
	for _, fallback := range []bool{true, false} {
		label := "resolution-fails"
		if fallback {
			label = "local-fallback"
		}
		t.Run(label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("VIGILANTE_HOME", filepath.Join(home, ".vigilante"))
			app := New()
			var stdout, logs bytes.Buffer
			app.stdout = &stdout
			app.logger = slog.New(slog.NewTextHandler(&logs, nil))
			runner := &stalledBranchRunner{t: t, fallback: fallback, discovered: map[string]int{}}
			app.env.Runner = runner
			if err := app.state.EnsureLayout(); err != nil {
				t.Fatal(err)
			}
			targets := []state.WatchTarget{
				{Path: filepath.Join(home, "a"), Repo: "owner/a", BranchMode: state.BranchModeAuto, Assignee: "tester", Labels: []string{"ready"}},
				{Path: filepath.Join(home, "b"), Repo: "owner/b", Branch: "main", Assignee: "tester", Labels: []string{"ready"}},
			}
			if err := app.state.SaveWatchTargets(targets); err != nil {
				t.Fatal(err)
			}
			// Repeat with the same healthy parent context to cover subsequent scans.
			for range 2 {
				if err := app.ScanOnce(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if runner.discovered["owner/b"] != 2 {
				t.Fatalf("second repo discovery: %v", runner.discovered)
			}
			if fallback {
				if runner.discovered["owner/a"] != 2 {
					t.Fatalf("fallback discovery: %v", runner.discovered)
				}
				if !strings.Contains(logs.String(), "new=local-main") {
					t.Fatalf("fallback branch not refreshed: %s", logs.String())
				}
			} else {
				if runner.discovered["owner/a"] != 0 {
					t.Fatal("unresolved repo should be skipped")
				}
				if !strings.Contains(logs.String(), "scan repo branch resolution failed") || !strings.Contains(logs.String(), "owner/a") {
					t.Fatalf("missing failure log: %s", logs.String())
				}
			}
		})
	}
}
