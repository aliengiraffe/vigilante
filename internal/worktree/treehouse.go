package worktree

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nicobistolfi/vigilante/internal/environment"
	"github.com/nicobistolfi/vigilante/internal/state"
)

const (
	// BackendGit creates per-issue worktrees directly with `git worktree`
	// under <repo>/.worktrees/vigilante.
	BackendGit = "git"
	// BackendTreehouse leases reusable worktrees from a Treehouse pool.
	BackendTreehouse = "treehouse"

	// BackendEnv selects the worktree backend: "auto" (default) prefers a
	// compatible Treehouse and falls back to git, "git" always uses git, and
	// "treehouse" requires a compatible Treehouse.
	BackendEnv = "VIGILANTE_WORKTREE_BACKEND"

	// TreehouseExecutable is the executable name looked up on PATH.
	TreehouseExecutable = "treehouse"

	// treehouseCleanupTimeout bounds reconciliation and release work that
	// must run even after the caller's context was cancelled.
	treehouseCleanupTimeout = 2 * time.Minute
)

// treehouseCapabilities is the Treehouse capability contract Vigilante relies
// on. Each entry is a subcommand and the flags its --help must advertise.
// Treehouse v3.1.8 is the reference release that satisfies it.
var treehouseCapabilities = []struct {
	command string
	flags   []string
}{
	{command: "get", flags: []string{"--lease", "--json", "--lease-holder", "--no-fetch"}},
	{command: "return", flags: []string{"--if-lease-id", "--force"}},
	{command: "status", flags: []string{"--json"}},
}

// BackendSelection is the outcome of choosing a worktree backend.
type BackendSelection struct {
	Backend string
	Reason  string
}

// SelectBackend chooses the worktree backend for a new allocation. Without an
// explicit BackendEnv override it prefers a compatible Treehouse executable
// and otherwise falls back to git, explaining why in Reason.
func SelectBackend(ctx context.Context, runner environment.Runner) (BackendSelection, error) {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(BackendEnv)))
	switch mode {
	case "", "auto":
	case BackendGit:
		return BackendSelection{Backend: BackendGit, Reason: BackendEnv + "=git"}, nil
	case BackendTreehouse:
	default:
		return BackendSelection{}, fmt.Errorf("unsupported %s value %q (want auto, git, or treehouse)", BackendEnv, mode)
	}

	reason, ok := treehouseCompatible(ctx, runner)
	if ok {
		return BackendSelection{Backend: BackendTreehouse, Reason: reason}, nil
	}
	if mode == BackendTreehouse {
		return BackendSelection{}, fmt.Errorf("%s=treehouse but %s", BackendEnv, reason)
	}
	return BackendSelection{Backend: BackendGit, Reason: reason + "; using git worktrees"}, nil
}

func treehouseCompatible(ctx context.Context, runner environment.Runner) (string, bool) {
	path, err := runner.LookPath(TreehouseExecutable)
	if err != nil || strings.TrimSpace(path) == "" {
		return "treehouse executable not found on PATH", false
	}
	for _, capability := range treehouseCapabilities {
		help, err := runner.Run(ctx, "", TreehouseExecutable, capability.command, "--help")
		if err != nil {
			return fmt.Sprintf("treehouse at %s failed capability probe `treehouse %s --help`: %v", path, capability.command, err), false
		}
		for _, flag := range capability.flags {
			if !strings.Contains(help, flag) {
				return fmt.Sprintf("treehouse at %s is unsupported: `treehouse %s` lacks %s (upgrade to v3.1.8 or later)", path, capability.command, flag), false
			}
		}
	}
	return fmt.Sprintf("compatible treehouse found at %s", path), true
}

// HeldAllocationError reports a failure that left a pooled worktree leased.
// Callers must persist Worktree's path and lease so the allocation can be
// released later instead of leaking.
type HeldAllocationError struct {
	Worktree Worktree
	Err      error
}

func (e *HeldAllocationError) Error() string {
	lease := e.Worktree.Lease
	id := ""
	if lease != nil {
		id = lease.ID
	}
	return fmt.Sprintf("%v; treehouse lease %s on %s is still held: release it with `treehouse return %q --if-lease-id %s` or `vigilante cleanup`", e.Err, id, e.Worktree.Path, e.Worktree.Path, id)
}

func (e *HeldAllocationError) Unwrap() error { return e.Err }

type treehouseLease struct {
	Path        string `json:"path"`
	LeaseID     string `json:"lease_id"`
	LeaseHolder string `json:"lease_holder"`
	LeasedAt    string `json:"leased_at"`
}

type treehouseStatusEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Status      string `json:"status"`
	LeaseID     string `json:"lease_id"`
	LeaseHolder string `json:"lease_holder"`
}

func createTreehouseIssueWorktree(ctx context.Context, runner environment.Runner, target state.WatchTarget, issueNumber int, issueTitle string, selection BackendSelection) (Worktree, error) {
	if _, err := runner.Run(ctx, target.Path, "git", "worktree", "prune"); err != nil {
		return Worktree{}, err
	}
	// A git worktree left at Vigilante's own legacy path by an earlier
	// session would keep the issue branch checked out; the git backend removes
	// it before re-creating, so do the same here.
	legacyPath := IssueWorktreePath(target.Path, issueNumber)
	if _, err := os.Stat(legacyPath); err == nil {
		if err := Remove(ctx, runner, target.Path, legacyPath); err != nil {
			return Worktree{}, fmt.Errorf("remove stale worktree for issue #%d: %w", issueNumber, err)
		}
		if err := Prune(ctx, runner, target.Path); err != nil {
			return Worktree{}, err
		}
	}

	branch, reused, checkout, err := planIssueBranch(ctx, runner, target, issueNumber, issueTitle)
	if err != nil {
		return Worktree{}, err
	}
	wt, err := acquireTreehouseWorktree(ctx, runner, target.Path, leaseHolder(target.Repo, issueNumber), checkout)
	wt.Branch = branch
	wt.ReusedRemoteBranch = reused
	wt.BackendReason = selection.Reason
	return wt, err
}

// planIssueBranch resolves the issue branch with the same precedence as the
// git backend (remote issue branch, local issue branch, fresh branch from the
// refreshed base) and returns the `git` arguments that check it out inside a
// pooled slot. Everything that can fail runs before a slot is leased.
func planIssueBranch(ctx context.Context, runner environment.Runner, target state.WatchTarget, issueNumber int, issueTitle string) (string, string, []string, error) {
	pushRemote := target.EffectivePushRemote()
	candidates := IssueBranchCandidates(issueNumber, issueTitle)
	for _, candidate := range candidates {
		exists, err := remoteBranchExistsWithError(ctx, runner, target.Path, pushRemote, candidate)
		if err != nil {
			return "", "", nil, err
		}
		if !exists {
			continue
		}
		if err := refuseAttachedBranch(ctx, runner, target.Path, candidate); err != nil {
			return "", "", nil, err
		}
		if _, err := runner.Run(ctx, target.Path, "git", "fetch", pushRemote, candidate+":"+candidate); err != nil {
			return "", "", nil, fmt.Errorf("prepare remote issue branch %q: %w", candidate, err)
		}
		return candidate, candidate, []string{"checkout", candidate}, nil
	}
	for _, candidate := range candidates {
		if branchExists(ctx, runner, target.Path, candidate) {
			if err := refuseAttachedBranch(ctx, runner, target.Path, candidate); err != nil {
				return "", "", nil, err
			}
			return candidate, "", []string{"checkout", candidate}, nil
		}
	}
	if err := refreshBaseBranch(ctx, runner, target.Path, target.Branch); err != nil {
		return "", "", nil, err
	}
	branch := IssueBranchName(issueNumber, issueTitle)
	return branch, "", []string{"checkout", "-b", branch, "origin/" + target.Branch}, nil
}

func refuseAttachedBranch(ctx context.Context, runner environment.Runner, repoPath string, branch string) error {
	attachedPath, err := worktreePathForBranch(ctx, runner, repoPath, branch)
	if err != nil {
		return err
	}
	if attachedPath != "" {
		return fmt.Errorf("issue branch %q is already checked out in worktree %s", branch, attachedPath)
	}
	return nil
}

func leaseHolder(repo string, issueNumber int) string {
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Sprintf("vigilante:%s#%d:%d", repo, issueNumber, time.Now().UnixNano())
	}
	return fmt.Sprintf("vigilante:%s#%d:%s", repo, issueNumber, hex.EncodeToString(nonce))
}

// acquireTreehouseWorktree leases a pool slot non-interactively and checks
// out the issue branch in it. An acquisition that fails or returns unusable
// output may still have leased a slot, so it is reconciled by its unique
// holder label instead of silently falling back to git.
func acquireTreehouseWorktree(ctx context.Context, runner environment.Runner, repoPath string, holder string, checkout []string) (Worktree, error) {
	output, err := runner.Run(ctx, repoPath, TreehouseExecutable, "get", "--lease", "--json", "--lease-holder", holder, "--no-fetch")
	var lease treehouseLease
	if err == nil {
		lease, err = parseTreehouseLease(output, holder)
	}
	if err != nil {
		note := reconcileTreehouseAcquisition(ctx, runner, repoPath, holder)
		return Worktree{Backend: BackendTreehouse}, fmt.Errorf("treehouse lease acquisition failed (holder %q); not falling back to git because a slot may have been allocated: %w; %s", holder, err, note)
	}

	wt := Worktree{
		Path:    lease.Path,
		Backend: BackendTreehouse,
		Lease: &state.WorktreeLease{
			Backend:  BackendTreehouse,
			ID:       lease.LeaseID,
			Holder:   holder,
			LeasedAt: lease.LeasedAt,
		},
	}

	prepErr := func() error {
		if info, statErr := os.Stat(lease.Path); statErr != nil {
			return fmt.Errorf("leased treehouse worktree %s is not accessible: %w", lease.Path, statErr)
		} else if !info.IsDir() {
			return fmt.Errorf("leased treehouse worktree %s is not a directory", lease.Path)
		}
		if _, err := runner.Run(ctx, lease.Path, "git", checkout...); err != nil {
			return fmt.Errorf("check out issue branch in treehouse worktree %s: %w", lease.Path, err)
		}
		return nil
	}()
	if prepErr == nil {
		return wt, nil
	}

	// The slot was leased moments ago and nothing has worked in it yet, so it
	// is safe to clean and return it.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), treehouseCleanupTimeout)
	defer cancel()
	if releaseErr := ReleaseLease(releaseCtx, runner, repoPath, wt.Path, wt.Lease, true); releaseErr != nil {
		return wt, &HeldAllocationError{Worktree: wt, Err: fmt.Errorf("%w (returning the slot also failed: %v)", prepErr, releaseErr)}
	}
	return Worktree{Backend: BackendTreehouse}, prepErr
}

func parseTreehouseLease(output string, holder string) (treehouseLease, error) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var lease treehouseLease
		if err := json.Unmarshal([]byte(line), &lease); err != nil {
			continue
		}
		lease.Path = strings.TrimSpace(lease.Path)
		lease.LeaseID = strings.TrimSpace(lease.LeaseID)
		switch {
		case lease.Path == "" || lease.LeaseID == "":
			return treehouseLease{}, fmt.Errorf("treehouse lease output is missing path or lease_id: %s", summarizeOutput(line))
		case !filepath.IsAbs(lease.Path):
			return treehouseLease{}, fmt.Errorf("treehouse lease path %q is not absolute", lease.Path)
		case lease.LeaseHolder != "" && lease.LeaseHolder != holder:
			return treehouseLease{}, fmt.Errorf("treehouse lease holder %q does not match requested holder %q", lease.LeaseHolder, holder)
		}
		return lease, nil
	}
	return treehouseLease{}, fmt.Errorf("treehouse lease output contained no JSON allocation: %s", summarizeOutput(output))
}

// reconcileTreehouseAcquisition returns any slot leased under holder after an
// ambiguous acquisition and describes the outcome for diagnostics.
func reconcileTreehouseAcquisition(ctx context.Context, runner environment.Runner, repoPath string, holder string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), treehouseCleanupTimeout)
	defer cancel()
	output, err := runner.Run(ctx, repoPath, TreehouseExecutable, "status", "--json")
	if err != nil {
		return fmt.Sprintf("reconciliation could not read `treehouse status --json` (%v); inspect the pool for lease holder %q", err, holder)
	}
	var entries []treehouseStatusEntry
	if err := json.Unmarshal([]byte(jsonPayload(output, '[')), &entries); err != nil {
		return fmt.Sprintf("reconciliation could not parse `treehouse status --json` (%v); inspect the pool for lease holder %q", err, holder)
	}
	returned := 0
	var failures []string
	for _, entry := range entries {
		if entry.LeaseHolder != holder || strings.TrimSpace(entry.LeaseID) == "" {
			continue
		}
		lease := &state.WorktreeLease{Backend: BackendTreehouse, ID: entry.LeaseID, Holder: holder}
		if err := ReleaseLease(ctx, runner, repoPath, entry.Path, lease, true); err != nil {
			failures = append(failures, err.Error())
			continue
		}
		returned++
	}
	if len(failures) > 0 {
		return fmt.Sprintf("reconciliation returned %d slot(s) but could not return others leased by %q: %s", returned, holder, strings.Join(failures, "; "))
	}
	if returned == 0 {
		return "reconciliation found no slot leased by this attempt"
	}
	return fmt.Sprintf("reconciliation returned %d slot(s) leased by this attempt", returned)
}

func jsonPayload(output string, open byte) string {
	if idx := strings.IndexByte(output, open); idx >= 0 {
		end := strings.LastIndexByte(output, open+2) // ']' or '}'
		if end > idx {
			return output[idx : end+1]
		}
	}
	return output
}

func summarizeOutput(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return "(empty output)"
	}
	if len(output) > 300 {
		return output[:300] + "..."
	}
	return output
}

// ReleaseLease returns a leased pool slot, guarded by the recorded lease
// identity so a slot that has since been handed to someone else is never
// touched. Without force, Treehouse refuses to discard uncommitted changes and
// the lease stays held. A lease that is no longer held is marked released and
// left alone. On success lease.ReleasedAt is set.
func ReleaseLease(ctx context.Context, runner environment.Runner, repoPath string, worktreePath string, lease *state.WorktreeLease, force bool) error {
	if lease == nil || !lease.Active() {
		return nil
	}
	if lease.Backend != BackendTreehouse {
		return fmt.Errorf("cannot release worktree lease from unknown backend %q at %s; lease %s retained", lease.Backend, worktreePath, lease.ID)
	}
	if _, err := runner.LookPath(TreehouseExecutable); err != nil {
		return fmt.Errorf("treehouse executable is not available to release lease %s on %s; the lease and any work are retained: reinstall treehouse, then run `vigilante cleanup` (or `treehouse return %q --if-lease-id %s`)", lease.ID, worktreePath, worktreePath, lease.ID)
	}
	args := []string{"return", worktreePath, "--if-lease-id", lease.ID}
	if force {
		args = append(args, "--force")
	}
	dir := repoPath
	if _, err := os.Stat(dir); err != nil {
		dir = ""
	}
	output, err := runner.Run(ctx, dir, TreehouseExecutable, args...)
	if err != nil {
		combined := output + " " + err.Error()
		if strings.Contains(combined, "lease precondition failed") {
			lease.ReleasedAt = time.Now().UTC().Format(time.RFC3339)
			lease.ReleaseNote = "lease no longer held by this session (returned or reused elsewhere); slot left untouched"
			return nil
		}
		if strings.Contains(combined, "is not managed by treehouse") {
			if _, statErr := os.Stat(worktreePath); errors.Is(statErr, os.ErrNotExist) {
				lease.ReleasedAt = time.Now().UTC().Format(time.RFC3339)
				lease.ReleaseNote = "pool slot no longer exists (destroyed outside Vigilante)"
				return nil
			}
		}
		if strings.Contains(combined, "uncommitted changes") {
			return fmt.Errorf("treehouse kept lease %s on %s because it has uncommitted changes; the work is preserved: inspect it, commit or discard the changes, then run `vigilante cleanup`", lease.ID, worktreePath)
		}
		return fmt.Errorf("treehouse return of lease %s on %s failed; the lease is retained: %w: %s", lease.ID, worktreePath, err, summarizeOutput(output))
	}
	lease.ReleasedAt = time.Now().UTC().Format(time.RFC3339)
	lease.ReleaseNote = ""
	return nil
}

// CleanupAllocationArtifacts removes the issue's local worktree and branches.
// Without a lease it behaves exactly like CleanupIssueArtifactsForBranches.
// For a pooled allocation it returns the slot through its manager, never by
// removing the directory, and then deletes branches no worktree still uses.
func CleanupAllocationArtifacts(ctx context.Context, runner environment.Runner, repoPath string, worktreePath string, lease *state.WorktreeLease, branches []string) error {
	if lease == nil {
		return CleanupIssueArtifactsForBranches(ctx, runner, repoPath, worktreePath, branches)
	}
	if err := ReleaseLease(ctx, runner, repoPath, worktreePath, lease, false); err != nil {
		return err
	}
	if err := Prune(ctx, runner, repoPath); err != nil {
		return err
	}
	return deleteIssueBranches(ctx, runner, repoPath, branches)
}

// RecreateSessionWorktree rebuilds the session's worktree from the latest
// committed state of its branch. Git sessions are recreated in place; pooled
// sessions return their slot (refusing to discard uncommitted work) and lease
// a fresh one, updating session.WorktreePath and session.WorktreeLease.
func RecreateSessionWorktree(ctx context.Context, runner environment.Runner, session *state.Session) error {
	if session.WorktreeLease == nil {
		return RecreateBranchWorktree(ctx, runner, session.RepoPath, session.WorktreePath, session.Branch)
	}
	if err := ReleaseLease(ctx, runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, false); err != nil {
		return err
	}
	if err := Prune(ctx, runner, session.RepoPath); err != nil {
		return err
	}
	if err := prepareExistingBranch(ctx, runner, session.RepoPath, session.Branch); err != nil {
		return err
	}
	wt, err := acquireTreehouseWorktree(ctx, runner, session.RepoPath, leaseHolder(session.Repo, session.IssueNumber), []string{"checkout", session.Branch})
	if wt.Lease != nil {
		session.WorktreePath = wt.Path
		session.WorktreeLease = wt.Lease
	}
	return err
}

// ApplyTo records the worktree's path, branch, and ownership on session.
func (w Worktree) ApplyTo(session *state.Session) {
	session.Branch = w.Branch
	session.WorktreePath = w.Path
	session.ReusedRemoteBranch = w.ReusedRemoteBranch
	session.WorktreeLease = w.Lease
}

// HeldAllocation extracts the still-leased worktree from err, if any.
func HeldAllocation(err error) (Worktree, bool) {
	var held *HeldAllocationError
	if errors.As(err, &held) && held.Worktree.Lease != nil {
		return held.Worktree, true
	}
	return Worktree{}, false
}

// OwnsWorktreePath reports whether the session may still treat its recorded
// worktree path as its own. A released pooled slot may already belong to
// another session.
func OwnsWorktreePath(session state.Session) bool {
	if strings.TrimSpace(session.WorktreePath) == "" {
		return false
	}
	return session.WorktreeLease == nil || session.WorktreeLease.Active()
}
