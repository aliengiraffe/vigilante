package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	ghcli "github.com/nicobistolfi/vigilante/internal/github"
	"github.com/nicobistolfi/vigilante/internal/state"
	"github.com/nicobistolfi/vigilante/internal/testutil"
	"github.com/nicobistolfi/vigilante/internal/worktree"
)

func TestCreateIssueWorktreeKeepsPreviousLeaseWhenReturnIsRefused(t *testing.T) {
	app := New()
	t.Cleanup(func() { _ = app.state.Close() })
	app.stdout = testutil.IODiscard{}
	app.stderr = testutil.IODiscard{}
	slot := "/pool/slot 1/repo"
	returnCmd := testutil.Key("treehouse", "return", slot, "--if-lease-id", "lease-1")
	app.env.Runner = testutil.FakeRunner{
		LookPaths:    map[string]string{"treehouse": "/usr/local/bin/treehouse"},
		Errors:       map[string]error{returnCmd: errors.New("exit status 3")},
		ErrorOutputs: map[string]string{returnCmd: "worktree not returned: it has uncommitted changes"},
	}
	target := state.WatchTarget{Path: t.TempDir(), Repo: "owner/repo", Branch: "main"}
	previous := state.Session{
		Repo:          "owner/repo",
		IssueNumber:   5,
		Branch:        "vigilante/issue-5-x",
		WorktreePath:  slot,
		WorktreeLease: &state.WorktreeLease{Backend: worktree.BackendTreehouse, ID: "lease-1", Holder: "vigilante:owner/repo#5:aa"},
	}

	_, err := app.createIssueWorktree(context.Background(), target, 5, "X", previous, true)
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("expected the refused return to block a second allocation, got %v", err)
	}

	blocked := blockedIssueSessionForDispatchFailure(target, ghcli.Issue{Number: 5, Title: "X"}, "claude", err, time.Now())
	if blocked.WorktreePath != slot || !blocked.WorktreeLease.Active() || blocked.WorktreeLease.ID != "lease-1" {
		t.Fatalf("blocked session must keep the held allocation, got path=%q lease=%+v", blocked.WorktreePath, blocked.WorktreeLease)
	}
	if blocked.Branch != previous.Branch {
		t.Fatalf("expected branch %q, got %q", previous.Branch, blocked.Branch)
	}
}

func TestBlockedDispatchFailureWithoutHeldAllocationUsesGitDefaults(t *testing.T) {
	target := state.WatchTarget{Path: "/repo", Repo: "owner/repo", Branch: "main"}
	blocked := blockedIssueSessionForDispatchFailure(target, ghcli.Issue{Number: 3, Title: "T"}, "claude", errors.New("boom"), time.Now())
	if blocked.WorktreeLease != nil || blocked.WorktreePath != worktree.IssueWorktreePath("/repo", 3) {
		t.Fatalf("unexpected blocked session %+v", blocked)
	}
}

func TestIterationWorktreePathFollowsActiveLease(t *testing.T) {
	target := state.WatchTarget{Path: "/repo"}
	legacy := state.Session{WorktreePath: worktree.IssueWorktreePath("/repo", 4)}
	if got := iterationWorktreePath(target, 4, legacy); got != worktree.IssueWorktreePath("/repo", 4) {
		t.Fatalf("legacy session should use the git path, got %q", got)
	}
	leased := state.Session{WorktreePath: "/pool/1/repo", WorktreeLease: &state.WorktreeLease{Backend: "treehouse", ID: "l"}}
	if got := iterationWorktreePath(target, 4, leased); got != "/pool/1/repo" {
		t.Fatalf("leased session should reuse its slot, got %q", got)
	}
	leased.WorktreeLease.ReleasedAt = "t"
	if got := iterationWorktreePath(target, 4, leased); got == "/pool/1/repo" {
		t.Fatal("a released slot must not be reused")
	}
}

func TestManualCleanupInstructionsForPooledWorktree(t *testing.T) {
	session := state.Session{
		Repo: "owner/repo", IssueNumber: 9, RepoPath: "/repo", Branch: "b",
		WorktreePath:  "/pool/1/repo",
		WorktreeLease: &state.WorktreeLease{Backend: "treehouse", ID: "lease-9", Holder: "h"},
	}
	got := manualCleanupInstructions(session)
	if !strings.Contains(got, `treehouse return "/pool/1/repo" --if-lease-id lease-9`) || strings.Contains(got, "rm -rf") || strings.Contains(got, "git worktree remove") {
		t.Fatalf("unexpected pooled instructions: %s", got)
	}
	session.WorktreeLease = nil
	if got := manualCleanupInstructions(session); !strings.Contains(got, "git worktree remove --force") {
		t.Fatalf("legacy instructions should keep git commands: %s", got)
	}
}
