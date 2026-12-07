//go:build unix

package repo

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nicobistolfi/vigilante/internal/environment"
)

type shortProbeRunner struct {
	environment.Runner
	t                *testing.T
	waitForPipeDrain bool
}

func (r shortProbeRunner) Run(ctx context.Context, dir, name string, args ...string) (string, error) {
	if len(args) > 0 && args[0] == "ls-remote" {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 10*time.Second {
			r.t.Fatal("remote probe needs a finite deadline")
		}
		short, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		if !r.waitForPipeDrain {
			// Start the short cancellation timer only once the child exists;
			// executable startup can be slow on macOS under parallel test load.
			done := make(chan struct{})
			defer func() { cancel(nil); <-done }()
			go func() {
				defer close(done)
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-short.Done():
						return
					case <-ticker.C:
						data, _ := os.ReadFile(filepath.Join(dir, "ssh.pid"))
						if _, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
							timer := time.NewTimer(50 * time.Millisecond)
							defer timer.Stop()
							select {
							case <-short.Done():
							case <-timer.C:
								cancel(errors.New("default branch lookup timed out"))
							}
							return
						}
					}
				}
			}()
		}
		return r.Runner.Run(short, dir, name, args...)
	}
	if ctx.Err() != nil {
		r.t.Fatalf("fallback inherited canceled context: %v", ctx.Err())
	}
	return r.Runner.Run(ctx, dir, name, args...)
}

func TestDefaultBranchProbeCleansUpChildrenAndFallsBack(t *testing.T) {
	for _, mode := range []string{"git-waits-for-ssh", "ssh-holds-pipe-after-git-exits", "pipe-drain-deadline"} {
		parentExit := mode != "git-waits-for-ssh"
		tail := "wait"
		if parentExit {
			tail = "exit 0"
		}
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in\nls-remote)\n echo $$ > git.pid\n sleep 60 &\n echo $! > ssh.pid\n " + tail + "\n ;;\nsymbolic-ref) echo origin/local-main ;;\n*) exit 1 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			// Cleanup even if the regression returns without killing its children.
			t.Cleanup(func() {
				for _, file := range []string{"git.pid", "ssh.pid"} {
					data, _ := os.ReadFile(filepath.Join(dir, file))
					pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
					if pid > 0 {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})
			var logs bytes.Buffer
			runner := shortProbeRunner{t: t, waitForPipeDrain: mode == "pipe-drain-deadline", Runner: environment.LoggingRunner{Base: environment.ExecRunner{}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}}
			start := time.Now()
			branch, err := ResolveDefaultBranch(context.Background(), runner, dir, "cached")
			if err != nil || branch != "local-main" {
				t.Fatalf("branch = %q, err = %v", branch, err)
			}
			if elapsed := time.Since(start); elapsed > 9*time.Second {
				t.Fatalf("probe took %s", elapsed)
			}
			for _, file := range []string{"git.pid", "ssh.pid"} {
				data, err := os.ReadFile(filepath.Join(dir, file))
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
				if err != nil {
					t.Fatal(err)
				}
				until := time.Now().Add(time.Second)
				for {
					err := syscall.Kill(pid, 0)
					if errors.Is(err, syscall.ESRCH) {
						break
					}
					// Linux containers may leave an orphan zombie until PID 1 reaps it.
					stat, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
					if strings.Contains(string(stat), ") Z ") {
						break
					}
					if time.Now().After(until) {
						t.Fatalf("%s process %d remains alive: %v", file, pid, err)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			wantError := "default branch lookup timed out"
			if mode == "pipe-drain-deadline" {
				wantError = "WaitDelay"
			}
			for _, want := range []string{dir, "ls-remote --symref origin HEAD", wantError} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log missing %q: %s", want, logs.String())
				}
			}
		})
	}
}
