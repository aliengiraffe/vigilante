package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nicobistolfi/vigilante/internal/environment"
	"github.com/nicobistolfi/vigilante/internal/state"
	"github.com/nicobistolfi/vigilante/internal/testutil"
)

// fakeTreehouseScript emulates the Treehouse lease contract Vigilante relies
// on: `get --lease --json`, guarded `return`, and `status --json`. Slots are
// real detached git worktrees under FAKE_TREEHOUSE_POOL, reused after return.
// FAKE_TREEHOUSE_GET_MODE=garbage leases a slot but prints unusable output;
// FAKE_TREEHOUSE_GET_MODE=fail leases a slot and then exits non-zero.
const fakeTreehouseScript = `#!/bin/sh
set -u
STATE="$FAKE_TREEHOUSE_STATE"
POOL="$FAKE_TREEHOUSE_POOL"
mkdir -p "$STATE/slots"
lock() { while ! mkdir "$STATE/lock" 2>/dev/null; do sleep 0.01; done; }
unlock() { rmdir "$STATE/lock"; }
cmd="$1"; shift
if [ "${1:-}" = "--help" ]; then
  case "$cmd" in
    get) echo "--lease --json --lease-holder --no-fetch" ;;
    return) echo "--if-lease-id --force" ;;
    status) echo "--json" ;;
  esac
  exit 0
fi
case "$cmd" in
get)
  holder=""
  while [ $# -gt 0 ]; do
    if [ "$1" = "--lease-holder" ]; then holder="$2"; shift; fi
    shift
  done
  repo="$(git rev-parse --show-toplevel)"
  lock
  slot=""
  for d in "$STATE"/slots/*; do
    [ -d "$d" ] || continue
    if [ ! -f "$d/id" ]; then slot="$d"; break; fi
  done
  n=$(( $(cat "$STATE/next" 2>/dev/null || echo 0) + 1 ))
  echo "$n" > "$STATE/next"
  if [ -z "$slot" ]; then
    slot="$STATE/slots/$n"
    mkdir -p "$slot"
    path="$POOL/slot $n/my repo"
    mkdir -p "$POOL/slot $n"
    git -C "$repo" worktree add --detach -q "$path" HEAD >/dev/null 2>&1 || { unlock; echo "worktree add failed" >&2; exit 1; }
    printf '%s' "$path" > "$slot/path"
  fi
  path="$(cat "$slot/path")"
  printf 'lease-%s' "$n" > "$slot/id"
  printf '%s' "$holder" > "$slot/holder"
  unlock
  echo "🌳 Setting up worktree..." >&2
  case "${FAKE_TREEHOUSE_GET_MODE:-}" in
    garbage) echo "not json at all"; exit 0 ;;
    fail) echo "interrupted" >&2; exit 1 ;;
  esac
  printf '{"path":"%s","lease_id":"lease-%s","lease_holder":"%s","leased_at":"2026-12-05T00:00:00Z","base_branch":"main"}\n' "$path" "$n" "$holder"
  ;;
return)
  target="$1"; shift
  id=""; force=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --if-lease-id) id="$2"; shift ;;
      --force) force=1 ;;
    esac
    shift
  done
  for d in "$STATE"/slots/*; do
    [ -d "$d" ] || continue
    [ "$(cat "$d/path")" = "$target" ] || continue
    if [ ! -f "$d/id" ]; then echo "failed to return worktree: lease precondition failed: worktree $target is not leased" >&2; exit 1; fi
    if [ "$(cat "$d/id")" != "$id" ]; then echo "failed to return worktree: lease precondition failed: lease identity does not match worktree $target" >&2; exit 1; fi
    if [ -n "$(git -C "$target" status --porcelain)" ]; then
      if [ "$force" -ne 1 ]; then echo "worktree not returned: it has uncommitted changes" >&2; exit 3; fi
      git -C "$target" reset -q --hard && git -C "$target" clean -qfd
    fi
    git -C "$target" checkout -q --detach
    rm -f "$d/id" "$d/holder"
    echo "🌳 Worktree returned to pool." >&2
    exit 0
  done
  echo "worktree $target is not managed by treehouse" >&2
  exit 1
  ;;
status)
  printf '['
  sep=""
  for d in "$STATE"/slots/*; do
    [ -d "$d" ] || continue
    id=""; holder=""
    [ -f "$d/id" ] && id="$(cat "$d/id")"
    [ -f "$d/holder" ] && holder="$(cat "$d/holder")"
    printf '%s{"name":"%s","path":"%s","status":"x","lease_id":"%s","lease_holder":"%s"}' "$sep" "$(basename "$d")" "$(cat "$d/path")" "$id" "$holder"
    sep=","
  done
  printf ']\n'
  ;;
*)
  echo "unknown command $cmd" >&2; exit 2 ;;
esac
`

type treehouseFixture struct {
	ctx    context.Context
	runner environment.ExecRunner
	repo   string
	origin string
	pool   string
	state  string
	binDir string
}

// newTreehouseFixture builds a repository at a path containing spaces, an
// origin remote, and a fake treehouse on PATH whose pool lives outside the
// repository's .worktrees directory.
func newTreehouseFixture(t *testing.T) treehouseFixture {
	t.Helper()
	home := t.TempDir()
	f := treehouseFixture{
		ctx:    context.Background(),
		repo:   filepath.Join(home, "primary checkout", "my repo"),
		origin: filepath.Join(home, "origin.git"),
		pool:   filepath.Join(home, "tree house pool"),
		state:  filepath.Join(home, "fake-state"),
		binDir: filepath.Join(home, "bin"),
	}
	for _, dir := range []string{f.repo, f.origin, f.pool, f.state, f.binDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.binDir, "treehouse"), []byte(fakeTreehouseScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", f.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_TREEHOUSE_STATE", f.state)
	t.Setenv("FAKE_TREEHOUSE_POOL", f.pool)
	t.Setenv("FAKE_TREEHOUSE_GET_MODE", "")
	t.Setenv(BackendEnv, "auto")

	mustRun(t, f.runner, f.ctx, f.origin, "git", "init", "--bare", "--initial-branch=main")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "init", "--initial-branch=main")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "config", "user.email", "test@example.com")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, f.runner, f.ctx, f.repo, "git", "add", "README.md")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "commit", "-m", "init")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "remote", "add", "origin", f.origin)
	mustRun(t, f.runner, f.ctx, f.repo, "git", "push", "-u", "origin", "HEAD:main")
	return f
}

func (f treehouseFixture) target() state.WatchTarget {
	return state.WatchTarget{Path: f.repo, Repo: "owner/repo", Branch: "main"}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := environment.ExecRunner{}.Run(context.Background(), dir, "git", args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func TestTreehouseBackendLeasesSlotAndReturnsItForReuse(t *testing.T) {
	f := newTreehouseFixture(t)

	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 7, "Pooled work")
	if err != nil {
		t.Fatal(err)
	}
	if wt.Backend != BackendTreehouse || wt.Lease == nil || wt.Lease.ID == "" {
		t.Fatalf("expected a treehouse lease, got %+v", wt)
	}
	if !strings.HasPrefix(wt.Path, f.pool) || !strings.Contains(wt.Path, " ") {
		t.Fatalf("expected a slot path with spaces under the pool, got %q", wt.Path)
	}
	if !strings.HasPrefix(wt.Lease.Holder, "vigilante:owner/repo#7:") {
		t.Fatalf("unexpected lease holder %q", wt.Lease.Holder)
	}
	if got := gitOutput(t, wt.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != "vigilante/issue-7-pooled-work" {
		t.Fatalf("expected issue branch checked out in slot, got %q", got)
	}
	if got := gitOutput(t, f.repo, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Fatalf("primary checkout must stay on main, got %q", got)
	}
	if _, err := os.Stat(IssueWorktreePath(f.repo, 7)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("treehouse backend must not create the git backend path, stat err=%v", err)
	}

	// Ignored caches in the slot survive return and reuse.
	exclude := filepath.Join(f.repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(wt.Path, "cache", "blob")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFile, []byte("warm"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CleanupAllocationArtifacts(f.ctx, f.runner, f.repo, wt.Path, wt.Lease, []string{wt.Branch}); err != nil {
		t.Fatal(err)
	}
	if wt.Lease.Active() || wt.Lease.ReleasedAt == "" {
		t.Fatalf("expected lease to be marked released, got %+v", wt.Lease)
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("returned slot must stay in the pool for reuse: %v", err)
	}
	if _, err := f.runner.Run(f.ctx, f.repo, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+wt.Branch); err == nil {
		t.Fatalf("expected issue branch %s to be deleted after return", wt.Branch)
	}

	next, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 8, "Next issue")
	if err != nil {
		t.Fatal(err)
	}
	if next.Path != wt.Path {
		t.Fatalf("expected returned slot %q to be reused, got %q", wt.Path, next.Path)
	}
	if next.Lease.ID == wt.Lease.ID {
		t.Fatalf("expected a new lease identity on reuse")
	}
	if content, err := os.ReadFile(cacheFile); err != nil || string(content) != "warm" {
		t.Fatalf("expected ignored cache to be retained in the reused slot, got %q err=%v", content, err)
	}

	// A stale cleanup for the first issue must not touch the new occupant.
	stale := &state.WorktreeLease{Backend: BackendTreehouse, ID: wt.Lease.ID, Holder: wt.Lease.Holder}
	if err := CleanupAllocationArtifacts(f.ctx, f.runner, f.repo, wt.Path, stale, []string{wt.Branch}); err != nil {
		t.Fatalf("stale lease cleanup should be a no-op, got %v", err)
	}
	if stale.Active() || !strings.Contains(stale.ReleaseNote, "no longer held") {
		t.Fatalf("expected stale lease to be marked as no longer held, got %+v", stale)
	}
	if got := gitOutput(t, next.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != "vigilante/issue-8-next-issue" {
		t.Fatalf("new occupant's checkout was disturbed: %q", got)
	}
}

func TestTreehouseBackendReusesRemoteIssueBranch(t *testing.T) {
	f := newTreehouseFixture(t)
	mustRun(t, f.runner, f.ctx, f.repo, "git", "checkout", "-q", "-b", "vigilante/issue-9-resume-me")
	if err := os.WriteFile(filepath.Join(f.repo, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, f.runner, f.ctx, f.repo, "git", "add", "work.txt")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "commit", "-q", "-m", "work")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "push", "-q", "origin", "vigilante/issue-9-resume-me")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "checkout", "-q", "main")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "branch", "-D", "vigilante/issue-9-resume-me")

	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 9, "Resume me")
	if err != nil {
		t.Fatal(err)
	}
	if wt.ReusedRemoteBranch != "vigilante/issue-9-resume-me" {
		t.Fatalf("expected remote branch reuse, got %+v", wt)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "work.txt")); err != nil {
		t.Fatalf("expected remote branch content in slot: %v", err)
	}
}

func TestTreehouseCleanupPreservesDirtySlotAndLease(t *testing.T) {
	f := newTreehouseFixture(t)
	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 10, "Dirty")
	if err != nil {
		t.Fatal(err)
	}
	dirty := filepath.Join(wt.Path, "README.md")
	if err := os.WriteFile(dirty, []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = CleanupAllocationArtifacts(f.ctx, f.runner, f.repo, wt.Path, wt.Lease, []string{wt.Branch})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("expected dirty slot to block release, got %v", err)
	}
	if !wt.Lease.Active() {
		t.Fatal("lease must stay held when release is refused")
	}
	if content, _ := os.ReadFile(dirty); string(content) != "uncommitted\n" {
		t.Fatalf("uncommitted work was lost: %q", content)
	}
	if got := gitOutput(t, f.repo, "rev-parse", "--verify", "refs/heads/"+wt.Branch); got == "" {
		t.Fatal("issue branch must be kept when the slot is not returned")
	}
}

func TestTreehouseCleanupWithoutExecutableRetainsLease(t *testing.T) {
	f := newTreehouseFixture(t)
	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 11, "Gone")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.binDir, "treehouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	err = CleanupAllocationArtifacts(f.ctx, f.runner, f.repo, wt.Path, wt.Lease, []string{wt.Branch})
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("expected missing executable error, got %v", err)
	}
	if !wt.Lease.Active() {
		t.Fatal("lease must be retained when treehouse is unavailable")
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("slot must not be deleted: %v", err)
	}
}

func TestTreehouseAmbiguousAcquisitionIsReconciledWithoutGitFallback(t *testing.T) {
	for _, mode := range []string{"garbage", "fail"} {
		t.Run(mode, func(t *testing.T) {
			f := newTreehouseFixture(t)
			t.Setenv("FAKE_TREEHOUSE_GET_MODE", mode)
			_, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 12, "Ambiguous")
			if err == nil {
				t.Fatal("expected acquisition failure")
			}
			if !strings.Contains(err.Error(), "not falling back to git") || !strings.Contains(err.Error(), "returned 1 slot") {
				t.Fatalf("expected reconciled failure without fallback, got %v", err)
			}
			if _, statErr := os.Stat(IssueWorktreePath(f.repo, 12)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("must not fall back to a git worktree, stat err=%v", statErr)
			}
			status := gitOutputFromTreehouseStatus(t, f)
			if strings.Contains(status, "lease-") {
				t.Fatalf("expected no slot to remain leased, status=%s", status)
			}
		})
	}
}

func gitOutputFromTreehouseStatus(t *testing.T, f treehouseFixture) string {
	t.Helper()
	out, err := f.runner.Run(f.ctx, f.repo, "treehouse", "status", "--json")
	if err != nil {
		t.Fatalf("treehouse status: %v", err)
	}
	return out
}

func TestTreehouseConcurrentAcquisitionsGetDistinctSlots(t *testing.T) {
	f := newTreehouseFixture(t)
	// Give both issues a local branch up front so the concurrent part is the
	// lease and checkout, not two racing base-branch refreshes.
	mustRun(t, f.runner, f.ctx, f.repo, "git", "branch", "vigilante/issue-21-a", "main")
	mustRun(t, f.runner, f.ctx, f.repo, "git", "branch", "vigilante/issue-22-b", "main")
	var wg sync.WaitGroup
	results := make([]Worktree, 2)
	errs := make([]error, 2)
	for i, issue := range []struct {
		number int
		title  string
	}{{21, "a"}, {22, "b"}} {
		wg.Add(1)
		go func(i, number int, title string) {
			defer wg.Done()
			results[i], errs[i] = CreateIssueWorktree(f.ctx, f.runner, f.target(), number, title)
		}(i, issue.number, issue.title)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if results[0].Path == results[1].Path || results[0].Lease.ID == results[1].Lease.ID {
		t.Fatalf("concurrent acquisitions shared an allocation: %+v %+v", results[0], results[1])
	}
}

func TestRecreateSessionWorktreeLeasesFreshSlotForPooledSession(t *testing.T) {
	f := newTreehouseFixture(t)
	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 13, "Recover")
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, f.runner, f.ctx, wt.Path, "git", "commit", "-q", "--allow-empty", "-m", "progress")
	mustRun(t, f.runner, f.ctx, wt.Path, "git", "push", "-q", "origin", wt.Branch)
	session := state.Session{RepoPath: f.repo, Repo: "owner/repo", IssueNumber: 13}
	wt.ApplyTo(&session)
	oldLease := session.WorktreeLease

	if err := RecreateSessionWorktree(f.ctx, f.runner, &session); err != nil {
		t.Fatal(err)
	}
	if oldLease.Active() {
		t.Fatal("previous lease must be returned")
	}
	if !session.WorktreeLease.Active() || session.WorktreeLease.ID == oldLease.ID {
		t.Fatalf("expected a fresh lease, got %+v", session.WorktreeLease)
	}
	if got := gitOutput(t, session.WorktreePath, "log", "-1", "--format=%s"); got != "progress" {
		t.Fatalf("expected recreated slot at the branch head, got %q", got)
	}
}

func TestSelectBackend(t *testing.T) {
	ctx := context.Background()
	compatible := testutil.FakeRunner{
		LookPaths: map[string]string{"treehouse": "/opt/bin/treehouse"},
		Outputs: map[string]string{
			"treehouse get --help":    "--lease --json --lease-holder --no-fetch",
			"treehouse return --help": "--if-lease-id --force",
			"treehouse status --help": "--json",
		},
	}
	outdated := testutil.FakeRunner{
		LookPaths: map[string]string{"treehouse": "/opt/bin/treehouse"},
		Outputs: map[string]string{
			"treehouse get --help":    "--branch",
			"treehouse return --help": "--force",
			"treehouse status --help": "--json",
		},
	}
	cases := []struct {
		name    string
		env     string
		runner  testutil.FakeRunner
		backend string
		reason  string
		wantErr string
	}{
		{name: "auto compatible", env: "", runner: compatible, backend: BackendTreehouse, reason: "compatible treehouse found at /opt/bin/treehouse"},
		{name: "auto missing", env: "auto", runner: testutil.FakeRunner{}, backend: BackendGit, reason: "treehouse executable not found on PATH; using git worktrees"},
		{name: "auto outdated", env: "", runner: outdated, backend: BackendGit, reason: "lacks --lease"},
		{name: "forced git", env: "git", runner: compatible, backend: BackendGit, reason: BackendEnv + "=git"},
		{name: "forced treehouse missing", env: "treehouse", runner: testutil.FakeRunner{}, wantErr: "treehouse executable not found"},
		{name: "invalid", env: "jj", runner: compatible, wantErr: "unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(BackendEnv, tc.env)
			got, err := SelectBackend(ctx, tc.runner)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Backend != tc.backend || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("got %+v, want backend %s reason containing %q", got, tc.backend, tc.reason)
			}
		})
	}
}

func TestParseTreehouseLease(t *testing.T) {
	holder := "vigilante:o/r#1:abcd"
	good := "🌳 Leased worktree at /pool/1/r.\n" + fmt.Sprintf(`{"path":"/pool/1/my repo","lease_id":"id1","lease_holder":%q,"leased_at":"t"}`, holder) + "\n"
	lease, err := parseTreehouseLease(good, holder)
	if err != nil || lease.Path != "/pool/1/my repo" || lease.LeaseID != "id1" {
		t.Fatalf("unexpected parse result %+v err=%v", lease, err)
	}
	for name, output := range map[string]string{
		"empty":         "",
		"no json":       "banner only",
		"missing id":    `{"path":"/pool/1/r"}`,
		"relative path": `{"path":"pool/1/r","lease_id":"x"}`,
		"other holder":  `{"path":"/pool/1/r","lease_id":"x","lease_holder":"someone"}`,
	} {
		if _, err := parseTreehouseLease(output, holder); err == nil {
			t.Fatalf("%s: expected parse error", name)
		}
	}
}

func FuzzParseTreehouseLease(f *testing.F) {
	f.Add(`{"path":"/p","lease_id":"x"}`)
	f.Add("garbage\n{")
	f.Fuzz(func(t *testing.T, output string) {
		lease, err := parseTreehouseLease(output, "h")
		if err == nil && (lease.LeaseID == "" || !filepath.IsAbs(lease.Path)) {
			t.Fatalf("accepted unusable lease %+v", lease)
		}
	})
}

func TestCleanupAllocationArtifactsWithoutLeaseUsesGitBackend(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	runner := testutil.FakeRunner{Outputs: map[string]string{
		"git worktree prune":            "",
		"git worktree list --porcelain": "",
	}}
	if err := CleanupAllocationArtifacts(context.Background(), runner, "/repo", missing, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestOwnsWorktreePath(t *testing.T) {
	if OwnsWorktreePath(state.Session{}) {
		t.Fatal("empty path is not owned")
	}
	if !OwnsWorktreePath(state.Session{WorktreePath: "/x"}) {
		t.Fatal("legacy git session owns its path")
	}
	if !OwnsWorktreePath(state.Session{WorktreePath: "/x", WorktreeLease: &state.WorktreeLease{Backend: BackendTreehouse, ID: "a"}}) {
		t.Fatal("active lease owns its path")
	}
	if OwnsWorktreePath(state.Session{WorktreePath: "/x", WorktreeLease: &state.WorktreeLease{Backend: BackendTreehouse, ID: "a", ReleasedAt: "t"}}) {
		t.Fatal("released lease no longer owns its path")
	}
}

// TestRealTreehouseLifecycle runs the lease lifecycle against an installed
// Treehouse. It is opt-in: set VIGILANTE_TREEHOUSE_INTEGRATION=1. The pool is
// rooted in a temporary TREEHOUSE_ROOT so no real pool is touched.
func TestRealTreehouseLifecycle(t *testing.T) {
	if os.Getenv("VIGILANTE_TREEHOUSE_INTEGRATION") != "1" {
		t.Skip("set VIGILANTE_TREEHOUSE_INTEGRATION=1 to run against an installed treehouse")
	}
	realPath := os.Getenv("PATH")
	f := newTreehouseFixture(t)
	t.Setenv("PATH", realPath)
	t.Setenv("TREEHOUSE_ROOT", f.pool)
	t.Setenv(BackendEnv, BackendTreehouse)

	wt, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 31, "Real lease")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if wt.Lease.Active() {
			_ = ReleaseLease(context.Background(), f.runner, f.repo, wt.Path, wt.Lease, true)
		}
	})
	if !strings.HasPrefix(wt.Path, f.pool) || !wt.Lease.Active() {
		t.Fatalf("unexpected allocation %+v", wt)
	}
	if got := gitOutput(t, wt.Path, "rev-parse", "--abbrev-ref", "HEAD"); got != wt.Branch {
		t.Fatalf("expected %s checked out, got %s", wt.Branch, got)
	}
	exclude := filepath.Join(f.repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(wt.Path, "cache", "blob")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFile, []byte("warm"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CleanupAllocationArtifacts(f.ctx, f.runner, f.repo, wt.Path, wt.Lease, []string{wt.Branch}); err != nil {
		t.Fatal(err)
	}
	next, err := CreateIssueWorktree(f.ctx, f.runner, f.target(), 32, "Reuse")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ReleaseLease(context.Background(), f.runner, f.repo, next.Path, next.Lease, true) }()
	if next.Path != wt.Path {
		t.Fatalf("expected slot reuse: %s vs %s", next.Path, wt.Path)
	}
	if content, err := os.ReadFile(cacheFile); err != nil || string(content) != "warm" {
		t.Fatalf("expected ignored cache retained, got %q err=%v", content, err)
	}
	if got := gitOutput(t, f.repo, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Fatalf("primary checkout disturbed: %s", got)
	}
}
