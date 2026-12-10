// Package app implements the vigilante command surface: argument parsing, the
// subcommand handlers behind the CLI, and the operator-facing reporting such as
// `vigilante status` and `vigilante logs`.
//
// It is the composition layer. Business logic belongs in the packages it calls
// into (state, runner, worktree, github, and so on) rather than here.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"log/slog"

	"github.com/nicobistolfi/vigilante/internal/backend"
	githubbackend "github.com/nicobistolfi/vigilante/internal/backend/github"
	linearbackend "github.com/nicobistolfi/vigilante/internal/backend/linear"
	"github.com/nicobistolfi/vigilante/internal/blocking"
	"github.com/nicobistolfi/vigilante/internal/build"
	"github.com/nicobistolfi/vigilante/internal/environment"
	forkmode "github.com/nicobistolfi/vigilante/internal/fork"
	ghcli "github.com/nicobistolfi/vigilante/internal/github"
	"github.com/nicobistolfi/vigilante/internal/hardening"
	"github.com/nicobistolfi/vigilante/internal/logging"
	"github.com/nicobistolfi/vigilante/internal/provider"
	"github.com/nicobistolfi/vigilante/internal/repo"
	issuerunner "github.com/nicobistolfi/vigilante/internal/runner"
	"github.com/nicobistolfi/vigilante/internal/sandbox"
	"github.com/nicobistolfi/vigilante/internal/sandbox/container"
	"github.com/nicobistolfi/vigilante/internal/service"
	"github.com/nicobistolfi/vigilante/internal/skill"
	"github.com/nicobistolfi/vigilante/internal/state"
	"github.com/nicobistolfi/vigilante/internal/telemetry"
	"github.com/nicobistolfi/vigilante/internal/worktree"
)

const defaultScanInterval = 1 * time.Minute
const defaultAssigneeFilter = "me"
const defaultStalledSessionThreshold = 10 * time.Minute
const defaultStaleAutoRestartDelay = 20 * time.Minute

// Continuation sources recorded on a session when Vigilante continues existing
// implementation work instead of starting fresh.
const (
	continuationSourceIncompleteRerun = "incomplete_rerun"
	continuationSourceBlockedResume   = "blocked_resume"
)
const defaultMaintenanceAutoRecoveryTimeout = 10 * time.Minute
const defaultSuccessfulSessionPollInterval = 5 * time.Minute
const issueDetailsCacheTTL = 3 * time.Minute
const staleAutoRestartAttemptLimit = 3
const maxAutomaticCleanupAttempts = 3
const maxConsecutiveCIRemediationAttempts = 3
const ciRemediationNoProgressTimeout = 30 * time.Minute
const githubCoreLowQuotaThreshold = 100
const unsetMaxParallel = -2147483648
const autoRecoverySource = "auto_recovery"

const (
	labelQueued                 = "vigilante:queued"
	labelRunning                = "vigilante:running"
	labelIterating              = "vigilante:iterating"
	labelBlocked                = "vigilante:blocked"
	labelRecovering             = "vigilante:recovering"
	labelReadyForReview         = "vigilante:ready-for-review"
	labelAwaitingUserValidation = "vigilante:awaiting-user-validation"
	labelDone                   = "vigilante:done"
	labelNeedsReview            = "vigilante:needs-review"
	labelNeedsHumanInput        = "vigilante:needs-human-input"
	labelNeedsProviderFix       = "vigilante:needs-provider-fix"
	labelNeedsGitFix            = "vigilante:needs-git-fix"
	labelFlaggedSecurityReview  = "vigilante:flagged-security-review"
)

var managedIssueLabels = []string{
	labelQueued,
	labelRunning,
	labelIterating,
	labelBlocked,
	labelRecovering,
	labelReadyForReview,
	labelAwaitingUserValidation,
	labelDone,
	labelNeedsReview,
	labelNeedsHumanInput,
	labelNeedsProviderFix,
	labelNeedsGitFix,
}

var automergeLabels = []string{"vigilante:automerge", "automerge"}

var supportedCompletionShells = []string{"bash", "fish", "zsh"}
var errHelpHandled = errors.New("help handled")

// statusCommandUsage is the single source of truth for the `status` usage line.
const statusCommandUsage = "usage: vigilante status [--plain] [-w]"

var cloneIntoPattern = regexp.MustCompile(`Cloning into (?:bare repository )?'([^']+)'`)

type App struct {
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	state   *state.Store
	logger  *slog.Logger
	clock   func() time.Time
	env     *environment.Environment
	version string

	issueTracker  backend.IssueTracker
	labelManager  backend.LabelManager
	prManager     backend.PullRequestManager
	rateLimiter   backend.RateLimiter
	issueTrackers map[string]backend.IssueTracker
	labelManagers map[string]backend.LabelManager
	prManagers    map[string]backend.PullRequestManager

	sessionWG                 sync.WaitGroup
	cancelMu                  sync.Mutex
	cancels                   map[string]context.CancelFunc
	repoLabelProvisioningMu   sync.Mutex
	repoLabelsProvisionedOnce map[string]bool
	githubRateLimitMu         sync.Mutex
	githubRateLimitState      githubRateLimitState
	githubBudget              *environment.GitHubBudgetRunner
	commentSweepMu            sync.Mutex
	commentSweepSeen          map[string]map[int64]time.Time
	proxyExec                 func(context.Context, io.Reader, io.Writer, io.Writer, string, ...string) (int, error)
	sandboxManager            *sandbox.Manager
}

type githubRateLimitState struct {
	Active   bool
	ResetAt  time.Time
	Snapshot ghcli.RateLimitSnapshot
}

type scanIssueDetailsCacheEntry struct {
	details   *ghcli.IssueDetails
	fetchedAt time.Time
}

type scanIssueDetailsCache map[string]scanIssueDetailsCacheEntry

type stringListFlag []string

type watchBranchOptions struct {
	pinnedBranch        string
	trackDefaultBranch  bool
	branchFlagSet       bool
	trackDefaultFlagSet bool
	forkMode            bool
	forkFlagSet         bool
	forkOwner           string
}

type watchIssueOptions struct {
	issueBackend string
	issueStage   string
}

// watchSandboxOptions carries the watch flags that shape how a target's
// coding-agent sessions execute: the sandbox settings and the agent profile.
type watchSandboxOptions struct {
	sandboxFlagSet bool
	sandboxMode    bool
	sandboxImage   string
	// agentProfileFlagSet distinguishes --agent-profile "" (clear the profile
	// on an existing target) from the flag being absent (leave it alone).
	agentProfileFlagSet bool
	agentProfile        string
}

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return errors.New("label cannot be empty")
	}
	*f = append(*f, trimmed)
	return nil
}

func New() *App {
	store := state.NewStore()
	configureLogRotation(store)
	logger, err := logging.NewDaemonLogger(store.DaemonLogPath())
	if err != nil {
		logger = logging.Discard()
	}
	config, _ := store.LoadServiceConfig()
	budget := &environment.GitHubBudgetRunner{Base: environment.ExecRunner{}, Path: filepath.Join(store.Root(), "github-budget.json"), Limit: config.GitHubBackgroundBudget, GraphQLLimit: config.GitHubGraphQLBackgroundBudget, AccessLog: store.AppendAccessLogEntry}
	runner := environment.LoggingRunner{
		Base:             budget,
		CaptureCommand:   telemetry.CaptureInternalCommand,
		AccessLog:        store.AppendAccessLogEntry,
		Logger:           logger,
		LogSuccessOutput: os.Getenv("VIGILANTE_DEBUG_COMMAND_OUTPUT") == "1",
	}
	env := &environment.Environment{
		OS:     runtime.GOOS,
		Runner: runner,
	}
	ghBackend := githubbackend.NewBackend(&env.Runner)
	linearBackend := linearbackend.NewBackend(&env.Runner)
	return &App{
		stdin:        os.Stdin,
		stdout:       os.Stdout,
		stderr:       os.Stderr,
		state:        store,
		githubBudget: budget,
		logger:       logger,
		clock:        func() time.Time { return time.Now().UTC() },
		version:      build.Version,
		issueTracker: ghBackend,
		labelManager: ghBackend,
		prManager:    ghBackend,
		rateLimiter:  ghBackend,
		issueTrackers: map[string]backend.IssueTracker{
			string(backend.BackendGitHub): ghBackend,
			string(backend.BackendLinear): linearBackend,
		},
		labelManagers: map[string]backend.LabelManager{
			string(backend.BackendGitHub): ghBackend,
			string(backend.BackendLinear): linearBackend,
		},
		prManagers: map[string]backend.PullRequestManager{
			string(backend.BackendGitHub): ghBackend,
		},
		cancels:                   make(map[string]context.CancelFunc),
		repoLabelsProvisionedOnce: make(map[string]bool),
		proxyExec:                 runProxyBinary,
		env:                       env,
	}
}

func (a *App) loadIssueDetailsForScan(ctx context.Context, cache scanIssueDetailsCache, repo string, issueNumber int) (*ghcli.IssueDetails, error) {
	ctx = a.withIssueAccessLogContext(ctx, "", repo, issueNumber, "", "")
	if cache != nil {
		if cached, ok := cache[sessionKey(repo, issueNumber)]; ok {
			return cached.details, nil
		}
	}
	tracker := a.issueTracker
	project := repo
	if target, ok := a.watchTargetByRepo(repo); ok {
		tracker = a.issueTrackerForTarget(target)
		project = target.EffectiveProjectRef()
	}
	details, err := tracker.GetWorkItemDetails(ctx, project, issueNumber)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		cache[sessionKey(repo, issueNumber)] = scanIssueDetailsCacheEntry{
			details:   details,
			fetchedAt: a.clock(),
		}
	}
	return details, nil
}

func (a *App) seedScanIssueDetailsCache(cache scanIssueDetailsCache, sessions []state.Session) {
	now := a.clock()
	for i := range sessions {
		entry, ok := sessionIssueDetailsCacheEntry(sessions[i], now)
		if !ok {
			continue
		}
		cache[sessionKey(sessions[i].Repo, sessions[i].IssueNumber)] = entry
	}
}

func (a *App) persistScanIssueDetailsCache(sessions []state.Session, cache scanIssueDetailsCache) {
	for i := range sessions {
		entry, ok := cache[sessionKey(sessions[i].Repo, sessions[i].IssueNumber)]
		if !ok || entry.details == nil {
			continue
		}
		sessions[i].CachedIssueDetails = &state.CachedIssueDetails{
			FetchedAt: entry.fetchedAt.UTC().Format(time.RFC3339),
			Details:   backend.WorkItemDetails(*entry.details),
		}
	}
}

func sessionIssueDetailsCacheEntry(session state.Session, now time.Time) (scanIssueDetailsCacheEntry, bool) {
	if session.CachedIssueDetails == nil {
		return scanIssueDetailsCacheEntry{}, false
	}
	fetchedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(session.CachedIssueDetails.FetchedAt))
	if err != nil {
		return scanIssueDetailsCacheEntry{}, false
	}
	if now.Sub(fetchedAt) > issueDetailsCacheTTL {
		return scanIssueDetailsCacheEntry{}, false
	}
	details := ghcli.IssueDetails(session.CachedIssueDetails.Details)
	return scanIssueDetailsCacheEntry{
		details:   &details,
		fetchedAt: fetchedAt,
	}, true
}

func (a *App) issueTrackerForBackend(id string) backend.IssueTracker {
	if tracker := a.issueTrackers[strings.TrimSpace(id)]; tracker != nil {
		return tracker
	}
	return a.issueTracker
}

func (a *App) labelManagerForBackend(id string) backend.LabelManager {
	if manager := a.labelManagers[strings.TrimSpace(id)]; manager != nil {
		return manager
	}
	return a.labelManager
}

func (a *App) prManagerForBackend(id string) backend.PullRequestManager {
	if manager := a.prManagers[strings.TrimSpace(id)]; manager != nil {
		return manager
	}
	return a.prManager
}

func (a *App) issueTrackerForTarget(target state.WatchTarget) backend.IssueTracker {
	return a.issueTrackerForBackend(target.EffectiveIssueBackend())
}

func (a *App) labelManagerForTarget(target state.WatchTarget) backend.LabelManager {
	return a.labelManagerForBackend(target.EffectiveIssueBackend())
}

func (a *App) prManagerForTarget(target state.WatchTarget) backend.PullRequestManager {
	return a.prManagerForBackend(target.EffectivePRBackend())
}

func (a *App) issueTrackerForSession(session state.Session) backend.IssueTracker {
	return a.issueTrackerForTarget(a.fallbackWatchTargetForSession(session))
}

func (a *App) labelManagerForSession(session state.Session) backend.LabelManager {
	return a.labelManagerForTarget(a.fallbackWatchTargetForSession(session))
}

func (a *App) prManagerForSession(session state.Session) backend.PullRequestManager {
	return a.prManagerForTarget(a.fallbackWatchTargetForSession(session))
}

func (a *App) issueProjectForTarget(target state.WatchTarget) string {
	return target.EffectiveProjectRef()
}

func (a *App) issueProjectForSession(session state.Session) string {
	target := a.fallbackWatchTargetForSession(session)
	return target.EffectiveProjectRef()
}

func (a *App) watchTargetByRepo(repo string) (state.WatchTarget, bool) {
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return state.WatchTarget{}, false
	}
	return findWatchTargetByRepo(targets, repo)
}

func (a *App) loadPullRequestForSession(ctx context.Context, session state.Session) (*ghcli.PullRequest, error) {
	prManager := a.prManagerForSession(session)
	if session.PullRequestNumber > 0 {
		return prManager.GetPullRequestDetails(ctx, session.Repo, session.PullRequestNumber)
	}
	if strings.TrimSpace(session.Branch) == "" {
		return nil, nil
	}
	pr, err := prManager.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(session))
	if err != nil || pr == nil {
		return pr, err
	}
	return prManager.GetPullRequestDetails(ctx, session.Repo, pr.Number)
}

func (a *App) reconcileStaleRunningSession(ctx context.Context, session *state.Session, issueCache scanIssueDetailsCache, reason string, commentOnRecovery bool) (bool, error) {
	issue, err := a.loadIssueDetailsForScan(ctx, issueCache, session.Repo, session.IssueNumber)
	if err != nil {
		if ghcli.IsIssueUnavailableError(err) {
			a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
			resetStaleAutoRestartState(session)
			return true, nil
		}
		return false, err
	}

	pr, err := a.loadPullRequestForSession(ctx, *session)
	if err != nil {
		return false, err
	}

	nowText := a.clock().Format(time.RFC3339)
	recover := func(nextStatus state.SessionStatus) {
		previousStatus := session.Status
		session.Status = nextStatus
		session.ProcessID = 0
		session.LastHeartbeatAt = ""
		session.EndedAt = nowText
		session.UpdatedAt = nowText
		session.RecoveredAt = nowText
		session.LastError = ""
		resetStaleAutoRestartState(session)
		a.emitSessionTransition(previousStatus, *session, "stale_github_reconciliation")
	}

	if pr != nil {
		switch {
		case strings.EqualFold(strings.TrimSpace(pr.State), "OPEN"):
			recover(state.SessionStatusSuccess)
			updatePullRequestMaintenanceSnapshot(session, *pr)
			session.LastMaintainedAt = nowText
			session.LastMaintenanceError = ""
			a.logger.Info("stale running session recovered to pr maintenance", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "reason", reason, "pr", pr.Number)
			if commentOnRecovery {
				body := ghcli.FormatProgressComment(ghcli.ProgressComment{
					Stage:      "Implementation In Progress",
					Emoji:      "🔄",
					Percent:    70,
					ETAMinutes: 10,
					Items: []string{
						fmt.Sprintf("The previous local session on `%s` stalled (%s).", session.Branch, reason),
						fmt.Sprintf("An existing PR #%d was found, so Vigilante recovered this issue into PR maintenance.", pr.Number),
						"Next step: keep the PR merge-ready instead of redispatching a new implementation session.",
					},
					Tagline: "Fall seven times, stand up eight.",
				})
				if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "progress", "stalled_recovery"); err != nil {
					session.LastError = err.Error()
					session.UpdatedAt = a.clock().Format(time.RFC3339)
					a.logger.Error("stalled session recovery comment failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
				}
			}
			return true, nil
		case pr.MergedAt != nil:
			recover(state.SessionStatusSuccess)
			updatePullRequestMaintenanceSnapshot(session, *pr)
			session.LastMaintainedAt = nowText
			session.LastMaintenanceError = ""
			a.logger.Info("stale running session reconciled to merged pull request", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "pr", pr.Number)
			return true, nil
		default:
			recover(state.SessionStatusClosed)
			updatePullRequestTrackingFromLookup(session, *pr)
			session.MonitoringStoppedAt = nowText
			session.LastMaintainedAt = nowText
			session.LastMaintenanceError = ""
			a.logger.Info("stale running session reconciled to closed pull request", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "pr", pr.Number, "state", pr.State)
			return true, nil
		}
	}

	if strings.EqualFold(strings.TrimSpace(issue.State), "closed") || ghcli.HasAnyLabel(issue.Labels, labelDone) {
		recover(state.SessionStatusClosed)
		session.MonitoringStoppedAt = nowText
		session.LastMaintenanceError = ""
		a.logger.Info("stale running session reconciled to closed issue", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "issue_state", issue.State)
		return true, nil
	}

	return false, nil
}

func (a *App) emitSessionTransition(previous state.SessionStatus, session state.Session, source string) {
	if previous == session.Status {
		return
	}
	properties := map[string]any{
		"feature_area":     "issue_session",
		"invocation":       "daemon",
		"previous_status":  string(previous),
		"status":           string(session.Status),
		"provider":         strings.TrimSpace(session.Provider),
		"blocked_stage":    strings.TrimSpace(session.BlockedStage),
		"blocked_kind":     strings.TrimSpace(session.BlockedReason.Kind),
		"source":           strings.TrimSpace(source),
		"has_pull_request": session.PullRequestNumber > 0,
	}
	switch session.Status {
	case state.SessionStatusRunning:
		properties["transition"] = "started"
	case state.SessionStatusBlocked:
		properties["transition"] = "blocked"
	case state.SessionStatusResuming:
		properties["transition"] = "resuming"
	case state.SessionStatusSuccess:
		properties["transition"] = "succeeded"
	case state.SessionStatusIncomplete:
		properties["transition"] = "incomplete"
	case state.SessionStatusFailed:
		properties["transition"] = "failed"
	case state.SessionStatusClosed:
		properties["transition"] = "closed"
	}
	telemetry.CaptureWorkflowEvent("issue_session_transition", properties)
}

func (a *App) emitCommentEvent(commentType string, source string) {
	telemetry.CaptureWorkflowEvent("github_issue_comment_emitted", map[string]any{
		"feature_area": "github_issue_comments",
		"invocation":   "daemon",
		"comment_type": strings.TrimSpace(commentType),
		"source":       strings.TrimSpace(source),
	})
}

func (a *App) emitLabelSyncEvent(added []string, removed []string) {
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	telemetry.CaptureWorkflowEvent("github_issue_labels_synced", map[string]any{
		"feature_area":   "github_issue_labels",
		"invocation":     "daemon",
		"added_labels":   append([]string(nil), added...),
		"removed_labels": append([]string(nil), removed...),
		"add_count":      len(added),
		"remove_count":   len(removed),
	})
}

func (a *App) emitGitHubRateLimitEvent(state string, snapshot ghcli.RateLimitSnapshot) {
	telemetry.CaptureWorkflowEvent("github_rate_limit_state_changed", map[string]any{
		"feature_area":   "github_rate_limit",
		"invocation":     "daemon",
		"state":          strings.TrimSpace(state),
		"core_remaining": snapshot.Core.Remaining,
		"core_limit":     snapshot.Core.Limit,
		"core_reset_at":  snapshot.Core.ResetAt.Format(time.RFC3339),
		"graphql_limit":  snapshot.GraphQL.Limit,
		"graphql_remain": snapshot.GraphQL.Remaining,
		"search_limit":   snapshot.Search.Limit,
		"search_remain":  snapshot.Search.Remaining,
		"healthy_cutoff": githubCoreLowQuotaThreshold,
	})
}

func (a *App) commentOnIssue(ctx context.Context, repo string, issue int, body string, commentType string, source string) error {
	ctx = a.withIssueAccessLogContext(ctx, "", repo, issue, "", "")
	tracker := a.issueTracker
	project := repo
	if target, ok := a.watchTargetByRepo(repo); ok {
		tracker = a.issueTrackerForTarget(target)
		project = target.EffectiveProjectRef()
	}
	if err := tracker.CommentOnWorkItem(ctx, project, issue, body); err != nil {
		return err
	}
	a.emitCommentEvent(commentType, source)
	return nil
}

func normalizeBlockedFingerprintPart(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}

func blockedCommentFingerprint(stage string, reason state.BlockedReason) string {
	return strings.Join([]string{
		normalizeBlockedFingerprintPart(stage),
		normalizeBlockedFingerprintPart(reason.Kind),
		normalizeBlockedFingerprintPart(reason.Operation),
		normalizeBlockedFingerprintPart(reason.Summary),
		normalizeBlockedFingerprintPart(reason.Detail),
	}, "|")
}

func hasBlockedCommentFingerprint(stage string, reason state.BlockedReason) bool {
	return normalizeBlockedFingerprintPart(stage) != "" ||
		normalizeBlockedFingerprintPart(reason.Kind) != "" ||
		normalizeBlockedFingerprintPart(reason.Operation) != "" ||
		normalizeBlockedFingerprintPart(reason.Summary) != "" ||
		normalizeBlockedFingerprintPart(reason.Detail) != ""
}

func carryBlockedCommentState(session *state.Session, previous state.Session) {
	session.LastBlockedCommentFingerprint = previous.LastBlockedCommentFingerprint
	session.LastBlockedCommentedAt = previous.LastBlockedCommentedAt
}

func clearBlockedCommentState(session *state.Session) {
	session.LastBlockedCommentFingerprint = ""
	session.LastBlockedCommentedAt = ""
}

func (a *App) commentBlockedIssue(ctx context.Context, session *state.Session, body string, source string) error {
	if session == nil {
		return nil
	}
	fingerprint := blockedCommentFingerprint(session.BlockedStage, session.BlockedReason)
	if hasBlockedCommentFingerprint(session.BlockedStage, session.BlockedReason) && fingerprint == session.LastBlockedCommentFingerprint {
		a.logger.Info("blocked comment suppressed", "repo", session.Repo, "issue", session.IssueNumber, "stage", session.BlockedStage, "fingerprint", fingerprint, "source", source)
		return nil
	}
	if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "blocked", source); err != nil {
		return err
	}
	if hasBlockedCommentFingerprint(session.BlockedStage, session.BlockedReason) {
		session.LastBlockedCommentFingerprint = fingerprint
		session.LastBlockedCommentedAt = a.clock().Format(time.RFC3339)
	}
	return nil
}

func (a *App) withIssueAccessLogContext(ctx context.Context, executionContext string, repo string, issue int, branch string, worktreePath string) context.Context {
	return environment.WithAccessLogContext(ctx, environment.AccessLogContext{
		ExecutionContext: executionContext,
		Repo:             strings.TrimSpace(repo),
		IssueNumber:      issue,
		Branch:           strings.TrimSpace(branch),
		WorktreePath:     strings.TrimSpace(worktreePath),
		CorrelationID:    accessLogCorrelationID(executionContext, repo, issue),
	})
}

func (a *App) withWatchTargetAccessLogContext(ctx context.Context, executionContext string, target state.WatchTarget) context.Context {
	return environment.WithAccessLogContext(ctx, environment.AccessLogContext{
		ExecutionContext: executionContext,
		Repo:             strings.TrimSpace(target.Repo),
		Branch:           strings.TrimSpace(target.Branch),
		CorrelationID:    accessLogCorrelationID(executionContext, target.Repo, 0),
	})
}

func withSessionAccessLogContext(ctx context.Context, executionContext string, session state.Session) context.Context {
	return environment.WithAccessLogContext(ctx, environment.AccessLogContext{
		ExecutionContext: executionContext,
		Repo:             strings.TrimSpace(session.Repo),
		IssueNumber:      session.IssueNumber,
		Branch:           strings.TrimSpace(session.Branch),
		WorktreePath:     strings.TrimSpace(session.WorktreePath),
		CorrelationID:    accessLogCorrelationID(executionContext, session.Repo, session.IssueNumber),
	})
}

func accessLogCorrelationID(executionContext string, repo string, issue int) string {
	executionContext = strings.TrimSpace(executionContext)
	repo = strings.TrimSpace(repo)
	if executionContext == "" {
		return ""
	}
	switch {
	case repo == "" && issue <= 0:
		return executionContext
	case issue > 0:
		return fmt.Sprintf("%s:%s#%d", executionContext, repo, issue)
	default:
		return fmt.Sprintf("%s:%s", executionContext, repo)
	}
}

func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printUsage(a.stderr)
		return 1
	}

	if err := a.runCommand(ctx, args); err != nil {
		var exitErr commandExitError
		if errors.As(err, &exitErr) {
			return exitErr.code
		}
		fmt.Fprintln(a.stderr, "error:", err)
		return 1
	}

	return 0
}

func (a *App) runCommand(ctx context.Context, args []string) error {
	if len(args) == 1 && isHelpToken(args[0]) {
		a.printUsage(a.stdout)
		return nil
	}
	if isSupportedProxyTool(args[0]) {
		return a.runProxyCommand(ctx, args[0], args[1:])
	}

	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(a.stdout, a.version)
		if len(args) > 1 && (args[1] == "--verbose" || args[1] == "-v") {
			fmt.Fprintf(a.stdout, "commit: %s\n", build.CommitHash())
		}
		return nil
	case "commit":
		return a.runCommitCommand(ctx, args[1:])
	case "start":
		return a.runStartCommand(ctx, args[1:])
	case "clone":
		return a.runCloneCommand(ctx, args[1:])
	case "setup":
		fs := flag.NewFlagSet("setup", flag.ContinueOnError)
		configureFlagSet(fs, func(w io.Writer) {
			fmt.Fprintln(w, "usage: vigilante setup [--provider value]")
			fmt.Fprintln(w)
			fmt.Fprintln(w, "Prepare the machine for autonomous execution.")
			fmt.Fprintln(w)
			fs.SetOutput(w)
			fs.PrintDefaults()
		})
		selectedProvider := fs.String("provider", provider.DefaultID, "coding agent provider")
		if err := parseFlagSet(fs, args[1:], a.stdout); err != nil {
			if errors.Is(err, errHelpHandled) {
				return nil
			}
			return err
		}
		return a.SetupWithProvider(ctx, *selectedProvider)
	case "watch":
		fs := flag.NewFlagSet("watch", flag.ContinueOnError)
		configureFlagSet(fs, func(w io.Writer) {
			fmt.Fprintln(w, "usage: vigilante watch [--label value] [--assignee value] [--max-parallel value] [--provider value] [--issue-tracker value] [--issue-tracker-stage value] [--branch value | --track-default-branch] [--fork [--fork-owner value]] [--sandbox [--sandbox-image value]] [--agent-profile name] <path>")
			fmt.Fprintln(w)
			fmt.Fprintln(w, "Register a local repository for issue monitoring.")
			fmt.Fprintln(w)
			fs.SetOutput(w)
			fs.PrintDefaults()
		})
		var labels stringListFlag
		fs.Var(&labels, "label", "allow only issues with this label; repeatable")
		assignee := fs.String("assignee", "", "issue assignee filter (defaults to me)")
		maxParallel := fs.Int("max-parallel", 0, "maximum concurrent issue sessions for this repository (0 = unlimited)")
		selectedProvider := fs.String("provider", "", "coding agent provider")
		issueBackend := fs.String("issue-tracker", "", "issue tracker backend (github or linear)")
		issueStage := fs.String("issue-tracker-stage", "", "issue tracker stage filter; Linear defaults to Todo")
		branch := fs.String("branch", "", "pin the watched repository to a specific base branch")
		trackDefaultBranch := fs.Bool("track-default-branch", false, "track the repository default branch automatically")
		forkMode := fs.Bool("fork", false, "push implementation branches to a GitHub fork and open PRs back to the watched repository")
		forkOwner := fs.String("fork-owner", "", "GitHub owner that should host the fork (defaults to the authenticated gh user)")
		sandboxMode := fs.Bool("sandbox", false, "run coding-agent sessions inside isolated Docker containers")
		sandboxImage := fs.String("sandbox-image", "", "Docker image for sandbox containers (defaults to vigilante-sandbox:latest)")
		agentProfile := fs.String("agent-profile", "", "agent profile from config.json agent_profiles that sets the coding agent command, args, and env for this repository (pass an empty value to clear; restart the daemon after editing profiles)")
		if err := parseFlagSet(fs, args[1:], a.stdout); err != nil {
			if errors.Is(err, errHelpHandled) {
				return nil
			}
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: vigilante watch [--label value] [--assignee value] [--max-parallel value] [--provider value] [--issue-tracker value] [--issue-tracker-stage value] [--branch value | --track-default-branch] [--fork [--fork-owner value]] [--sandbox [--sandbox-image value]] [--agent-profile name] <path>")
		}
		parsedMaxParallel := unsetMaxParallel
		branchOptions := watchBranchOptions{}
		sbxOptions := watchSandboxOptions{sandboxImage: strings.TrimSpace(*sandboxImage)}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "max-parallel":
				parsedMaxParallel = *maxParallel
			case "branch":
				branchOptions.branchFlagSet = true
			case "track-default-branch":
				branchOptions.trackDefaultFlagSet = true
			case "fork":
				branchOptions.forkFlagSet = true
			case "fork-owner":
				branchOptions.forkFlagSet = true
			case "sandbox":
				sbxOptions.sandboxFlagSet = true
				sbxOptions.sandboxMode = *sandboxMode
			case "agent-profile":
				sbxOptions.agentProfileFlagSet = true
				sbxOptions.agentProfile = strings.TrimSpace(*agentProfile)
			}
		})
		branchOptions.pinnedBranch = strings.TrimSpace(*branch)
		branchOptions.trackDefaultBranch = *trackDefaultBranch
		branchOptions.forkMode = *forkMode || strings.TrimSpace(*forkOwner) != ""
		branchOptions.forkOwner = strings.TrimSpace(*forkOwner)
		if branchOptions.branchFlagSet && branchOptions.trackDefaultFlagSet {
			return errors.New("watch accepts either --branch or --track-default-branch, not both")
		}
		if branchOptions.forkOwner != "" && !branchOptions.forkMode {
			return errors.New("watch requires --fork when --fork-owner is set")
		}
		return a.watchWithOptions(ctx, fs.Arg(0), labels, *assignee, parsedMaxParallel, *selectedProvider, watchIssueOptions{
			issueBackend: *issueBackend,
			issueStage:   *issueStage,
		}, branchOptions, sbxOptions)
	case "unwatch":
		if len(args) != 2 {
			return errors.New("usage: vigilante unwatch <path>")
		}
		return a.Unwatch(args[1])
	case "list":
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		configureFlagSet(fs, func(w io.Writer) {
			fmt.Fprintln(w, "usage: vigilante list [--blocked | --running]")
			fmt.Fprintln(w)
			fmt.Fprintln(w, "Show watched repositories or active session state.")
			fmt.Fprintln(w)
			fs.SetOutput(w)
			fs.PrintDefaults()
		})
		blockedOnly := fs.Bool("blocked", false, "show blocked sessions instead of watch targets")
		runningOnly := fs.Bool("running", false, "show running sessions instead of watch targets")
		if err := parseFlagSet(fs, args[1:], a.stdout); err != nil {
			if errors.Is(err, errHelpHandled) {
				return nil
			}
			return err
		}
		if *blockedOnly && *runningOnly {
			return errors.New("usage: vigilante list [--blocked | --running]")
		}
		return a.List(*blockedOnly, *runningOnly)
	case "status":
		return a.runStatusCommand(ctx, args[1:])
	case "logs":
		return a.runLogsCommand(ctx, args[1:])
	case "state":
		return a.runStateCommand(ctx, args[1:])
	case "cleanup":
		return a.runCleanupCommand(ctx, args[1:])
	case "redispatch":
		return a.runRedispatchCommand(ctx, args[1:])
	case "recreate":
		return a.runRecreateCommand(ctx, args[1:])
	case "resume":
		return a.runResumeCommand(ctx, args[1:])
	case "service":
		return a.runServiceCommand(ctx, args[1:])
	case "daemon":
		return a.runDaemonCommand(ctx, args[1:])
	case "completion":
		return a.runCompletionCommand(args[1:])
	case "report":
		return a.runReportCommand(ctx, args[1:])
	case "issue":
		return a.runIssueCommand(ctx, args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

type commandExitError struct {
	code int
}

func (e commandExitError) Error() string {
	return fmt.Sprintf("command exited with status %d", e.code)
}

func isSupportedProxyTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "gh", "git", "docker":
		return true
	default:
		return false
	}
}

func (a *App) runProxyCommand(ctx context.Context, tool string, args []string) error {
	sanitizedArgs, sanitizedStdin, err := ghcli.SanitizeProxyInvocation(tool, args, a.stdin)
	if err != nil {
		return err
	}
	exitCode, err := a.proxyExec(ctx, sanitizedStdin, a.stdout, a.stderr, tool, sanitizedArgs...)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return commandExitError{code: exitCode}
	}
	return nil
}

func runProxyBinary(ctx context.Context, stdin io.Reader, stdout io.Writer, stderr io.Writer, name string, args ...string) (int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), nil
		}
		return 0, err
	}
	return 0, nil
}

func (a *App) runCommitCommand(ctx context.Context, args []string) error {
	if len(args) == 1 && isHelpToken(args[0]) {
		fmt.Fprintln(a.stdout, "usage: vigilante commit [git-commit-flags...]")
		fmt.Fprintln(a.stdout)
		fmt.Fprintln(a.stdout, "Create a commit preserving the user's git author, committer,")
		fmt.Fprintln(a.stdout, "and signing configuration. Agent attribution is stripped from")
		fmt.Fprintln(a.stdout, "the commit message automatically.")
		return nil
	}
	sanitizedArgs, sanitizedStdin, err := ghcli.SanitizeProxyInvocation("git", append([]string{"commit"}, args...), a.stdin)
	if err != nil {
		return err
	}
	exitCode, err := a.proxyExec(ctx, sanitizedStdin, a.stdout, a.stderr, "git", sanitizedArgs...)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return commandExitError{code: exitCode}
	}
	return nil
}

func (a *App) runCloneCommand(ctx context.Context, args []string) error {
	if len(args) == 1 && isHelpToken(args[0]) {
		fmt.Fprintln(a.stdout, "usage: vigilante clone [--fork] [git-clone-flags...] [--] <repo> [<path>]")
		fmt.Fprintln(a.stdout)
		fmt.Fprintln(a.stdout, "Clone a repository using git, then automatically register the")
		fmt.Fprintln(a.stdout, "resulting local path as a Vigilante watch target.")
		fmt.Fprintln(a.stdout)
		fmt.Fprintln(a.stdout, "  --fork    Create a GitHub fork under the authenticated user's account,")
		fmt.Fprintln(a.stdout, "            clone the fork locally, and register with fork metadata so")
		fmt.Fprintln(a.stdout, "            Vigilante can open upstream PRs automatically.")
		return nil
	}
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	forkMode, gitArgs := extractCloneForkFlag(args)

	if forkMode {
		return a.runCloneFork(ctx, gitArgs)
	}

	var cloneStderr bytes.Buffer
	stderr := io.MultiWriter(a.stderr, &cloneStderr)
	exitCode, err := a.proxyExec(ctx, a.stdin, a.stdout, stderr, "git", append([]string{"clone"}, gitArgs...)...)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return commandExitError{code: exitCode}
	}

	clonePath, err := resolveCloneTargetPath(gitArgs, cloneStderr.String())
	if err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed: %w", err)
	}

	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed for %s: load watch targets: %w", clonePath, err)
	}
	alreadyWatched := findWatchTargetByPath(targets, clonePath).Path != ""
	if err := a.watchWithOptions(ctx, clonePath, nil, "", unsetMaxParallel, "", watchIssueOptions{}, watchBranchOptions{}, watchSandboxOptions{}); err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed for %s: %w", clonePath, err)
	}
	if alreadyWatched {
		fmt.Fprintf(a.stdout, "watch target already existed for cloned repository: %s\n", clonePath)
	} else {
		fmt.Fprintf(a.stdout, "added cloned repository to watch targets: %s\n", clonePath)
	}
	return nil
}

func (a *App) runCloneFork(ctx context.Context, args []string) error {
	parsed, err := parseCloneArgs(args)
	if err != nil {
		return fmt.Errorf("--fork requires a repository argument: %w", err)
	}
	upstreamRepo := parsed.repo

	// Resolve the upstream repo slug from the URL/SSH form.
	upstreamSlug := inferRepoSlugFromURL(upstreamRepo)
	if upstreamSlug == "" {
		return fmt.Errorf("could not determine GitHub repository slug from %q", upstreamRepo)
	}

	// Get the authenticated user.
	authOwner, err := forkmode.AuthenticatedOwner(ctx, a.env.Runner)
	if err != nil {
		return fmt.Errorf("--fork requires GitHub authentication: %w", err)
	}

	// Create the fork deterministically.
	upstreamName := upstreamSlug[strings.LastIndex(upstreamSlug, "/")+1:]
	forkRepo := authOwner + "/" + upstreamName
	fmt.Fprintf(a.stdout, "forking %s into %s...\n", upstreamSlug, forkRepo)
	if err := forkmode.EnsureFork(ctx, a.env.Runner, upstreamSlug, forkRepo, authOwner, authOwner); err != nil {
		return fmt.Errorf("fork creation failed: %w", err)
	}
	fmt.Fprintf(a.stdout, "fork ready: %s\n", forkRepo)

	// Build the clone URL using the fork repo.
	forkCloneURL := "https://github.com/" + forkRepo + ".git"

	// Replace the upstream repo argument with the fork URL in git clone args.
	forkGitArgs := replaceCloneRepoArg(args, upstreamRepo, forkCloneURL)

	// Clone the fork.
	var cloneStderr bytes.Buffer
	stderr := io.MultiWriter(a.stderr, &cloneStderr)
	exitCode, err := a.proxyExec(ctx, a.stdin, a.stdout, stderr, "git", append([]string{"clone"}, forkGitArgs...)...)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return commandExitError{code: exitCode}
	}

	clonePath, err := resolveCloneTargetPath(forkGitArgs, cloneStderr.String())
	if err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed: %w", err)
	}

	// Add the upstream remote so users can fetch from the parent.
	upstreamURL := "https://github.com/" + upstreamSlug + ".git"
	if _, err := a.env.Runner.Run(ctx, clonePath, "git", "remote", "add", "upstream", upstreamURL); err != nil {
		fmt.Fprintf(a.stderr, "warning: could not add upstream remote: %v\n", err)
	}

	// Register the watch target with fork metadata.
	branchOptions := watchBranchOptions{
		forkMode:    true,
		forkFlagSet: true,
		forkOwner:   authOwner,
	}
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed for %s: load watch targets: %w", clonePath, err)
	}
	alreadyWatched := findWatchTargetByPath(targets, clonePath).Path != ""
	if err := a.watchWithOptions(ctx, clonePath, nil, "", unsetMaxParallel, "", watchIssueOptions{}, branchOptions, watchSandboxOptions{}); err != nil {
		return fmt.Errorf("clone succeeded but automatic watch-target registration failed for %s: %w", clonePath, err)
	}

	// Set the upstream repo metadata on the watch target.
	targets, err = a.state.LoadWatchTargets()
	if err == nil {
		for i, t := range targets {
			if t.Path == clonePath || (clonePath != "" && t.Path != "" && t.Path == clonePath) {
				targets[i].UpstreamRepo = upstreamSlug
				break
			}
		}
		_ = a.state.SaveWatchTargets(targets)
	}

	if alreadyWatched {
		fmt.Fprintf(a.stdout, "watch target already existed for cloned fork: %s\n", clonePath)
	} else {
		fmt.Fprintf(a.stdout, "added cloned fork to watch targets: %s (fork of %s)\n", clonePath, upstreamSlug)
	}
	return nil
}

// extractCloneForkFlag removes --fork from the argument list and returns
// whether it was present along with the remaining arguments.
func extractCloneForkFlag(args []string) (bool, []string) {
	forkMode := false
	var remaining []string
	for _, arg := range args {
		if arg == "--fork" {
			forkMode = true
			continue
		}
		remaining = append(remaining, arg)
	}
	return forkMode, remaining
}

// inferRepoSlugFromURL extracts an "owner/repo" slug from a GitHub URL or
// SSH address.  Returns "" if the input does not look like a GitHub repo.
func inferRepoSlugFromURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimRight(trimmed, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")

	// SSH: git@github.com:owner/repo
	if idx := strings.Index(trimmed, "github.com:"); idx >= 0 {
		return trimmed[idx+len("github.com:"):]
	}
	// HTTPS: https://github.com/owner/repo
	if idx := strings.Index(trimmed, "github.com/"); idx >= 0 {
		return trimmed[idx+len("github.com/"):]
	}
	// Already a slug: owner/repo
	parts := strings.Split(trimmed, "/")
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" && !strings.Contains(trimmed, ":") && !strings.Contains(trimmed, ".") {
		return trimmed
	}
	return ""
}

// replaceCloneRepoArg replaces the repository positional argument in a
// clone args list.
func replaceCloneRepoArg(args []string, oldRepo string, newRepo string) []string {
	result := make([]string, len(args))
	copy(result, args)
	for i, arg := range result {
		if arg == oldRepo {
			result[i] = newRepo
			return result
		}
	}
	return result
}

func (a *App) runResumeCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante resume --repo <owner/name> --issue <n>")
		fmt.Fprintln(w, "   or: vigilante resume --all-blocked")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Resume blocked sessions after the underlying problem is fixed.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	repo := fs.String("repo", "", "repository slug")
	issue := fs.Int("issue", 0, "issue number")
	allBlocked := fs.Bool("all-blocked", false, "resume all blocked sessions")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if *allBlocked {
		if *repo != "" || *issue != 0 {
			return errors.New("usage: vigilante resume --all-blocked")
		}
		return a.ResumeAllBlocked(ctx)
	}
	if *repo == "" || *issue <= 0 {
		return errors.New("usage: vigilante resume --repo <owner/name> --issue <n>")
	}
	return a.ResumeSession(ctx, *repo, *issue, "cli")
}

func (a *App) runRedispatchCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("redispatch", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante redispatch --repo <owner/name> --issue <n>")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Restart one watched issue in a fresh local worktree.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	repo := fs.String("repo", "", "repository slug")
	issue := fs.Int("issue", 0, "issue number")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if *repo == "" || *issue <= 0 {
		return errors.New("usage: vigilante redispatch --repo <owner/name> --issue <n>")
	}
	return a.RedispatchSession(ctx, *repo, *issue, "cli")
}

func (a *App) runCleanupCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante cleanup --repo <owner/name> [--issue <n>]")
		fmt.Fprintln(w, "   or: vigilante cleanup --all")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Clean up running sessions and their worktrees.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	repo := fs.String("repo", "", "repository slug")
	issue := fs.Int("issue", 0, "issue number")
	all := fs.Bool("all", false, "clean up all running sessions")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}

	switch {
	case *all && (*repo != "" || *issue != 0):
		return errors.New("usage: vigilante cleanup --all")
	case *all:
		return a.CleanupAllRunningSessions(ctx, "cli")
	case *repo == "" && *issue == 0:
		return errors.New("usage: vigilante cleanup --repo <owner/name> [--issue <n>]")
	case *repo == "":
		return errors.New("usage: vigilante cleanup --repo <owner/name> --issue <n>")
	case *issue < 0:
		return errors.New("issue number must be positive")
	case *issue == 0:
		return a.CleanupRepoRunningSessions(ctx, *repo, "cli")
	default:
		return a.CleanupSession(ctx, *repo, *issue, "cli")
	}
}

func (a *App) runStartCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante start <repo-folder> --issue <n> [--provider value] [--sandbox] [--agent-profile name]")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Run a one-off issue implementation session against a local repository.")
		fmt.Fprintln(w, "The repository does not need to be watched.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	issue := fs.Int("issue", 0, "issue number to implement")
	selectedProvider := fs.String("provider", "", "coding agent provider")
	sandboxMode := fs.Bool("sandbox", false, "run this one-off session inside an isolated Docker container")
	agentProfile := fs.String("agent-profile", "", "agent profile from config.json agent_profiles that sets the coding agent command, args, and env for this session")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: vigilante start <repo-folder> --issue <n> [--provider value] [--sandbox] [--agent-profile name]")
	}
	if *issue <= 0 {
		return errors.New("usage: vigilante start <repo-folder> --issue <n> [--provider value] [--sandbox] [--agent-profile name]")
	}
	return a.StartOneOffSessionWithProfile(ctx, fs.Arg(0), *issue, strings.TrimSpace(*selectedProvider), *sandboxMode, strings.TrimSpace(*agentProfile))
}

// StartOneOffSession runs a one-off issue implementation session for a local
// repository that is not necessarily in the watchlist. The repository is not
// added to the watchlist as a side effect.
func (a *App) StartOneOffSession(ctx context.Context, rawPath string, issueNumber int, providerID string, sandboxRequested bool) error {
	return a.StartOneOffSessionWithProfile(ctx, rawPath, issueNumber, providerID, sandboxRequested, "")
}

// StartOneOffSessionWithProfile is StartOneOffSession with the coding agent
// launched under the named agent profile from config.json. An empty profile
// name runs the default invocation.
func (a *App) StartOneOffSessionWithProfile(ctx context.Context, rawPath string, issueNumber int, providerID string, sandboxRequested bool, agentProfile string) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	if err := a.requireAgentProfile(agentProfile); err != nil {
		return err
	}

	repoPath, err := ExpandPath(rawPath)
	if err != nil {
		return err
	}

	info, err := repo.Discover(ctx, a.env.Runner, repoPath)
	if err != nil {
		return err
	}

	if providerID != "" {
		resolvedProvider, err := provider.Resolve(providerID)
		if err != nil {
			return err
		}
		providerID = resolvedProvider.ID()
	} else {
		providerID = provider.DefaultID
	}

	// Build a transient watch target from the discovered repository info.
	// This target is never persisted to the watchlist.
	target := state.WatchTarget{
		Path:           info.Path,
		Repo:           info.Repo,
		BranchMode:     state.BranchModeAuto,
		Branch:         info.Branch,
		Classification: info.Classification,
		Provider:       providerID,
		MaxParallel:    1,
		SandboxMode:    sandboxRequested,
		AgentProfile:   agentProfile,
	}

	if err := a.ensureIssueTrackerReady(ctx, target.EffectiveIssueBackend()); err != nil {
		return err
	}

	issueTracker := a.issueTrackerForTarget(target)
	details, err := issueTracker.GetWorkItemDetails(ctx, target.EffectiveProjectRef(), issueNumber)
	if err != nil {
		return fmt.Errorf("issue #%d could not be resolved for %s: %w", issueNumber, info.Repo, err)
	}
	if details.State != "open" && details.State != "OPEN" {
		return fmt.Errorf("issue #%d is not open (state: %s)", issueNumber, details.State)
	}

	issueLabels := make([]string, 0, len(details.Labels))
	for _, l := range details.Labels {
		issueLabels = append(issueLabels, l.Name)
	}
	ghIssue := ghcli.Issue{
		Number: issueNumber,
		Title:  details.Title,
		URL:    details.URL,
		Labels: labelsToBackendLabels(issueLabels),
	}

	selectedProvider, selectedModel, err := resolveIssueProvider(target, ghIssue)
	if err != nil {
		return err
	}

	target, err = a.prepareExecutionTarget(ctx, target)
	if err != nil {
		return err
	}

	enableSandbox := target.SandboxMode || a.isSandboxEnabled()
	if enableSandbox {
		if err := a.initSandbox(ctx, true); err != nil {
			return err
		}
		defer a.shutdownSandbox(ctx)
	}

	existing, found, err := a.state.GetSession(info.Repo, issueNumber)
	if err != nil {
		return err
	}
	if found && existing.Status == state.SessionStatusRunning {
		return fmt.Errorf("a session is already running for %s#%d", info.Repo, issueNumber)
	}

	wt, err := a.createIssueWorktree(ctx, target, ghIssue.Number, ghIssue.Title, existing, found)
	if err != nil {
		return err
	}

	now := a.clock().Format(time.RFC3339)
	session := state.Session{
		RepoPath:           target.Path,
		Repo:               target.Repo,
		Provider:           selectedProvider,
		Model:              selectedModel,
		AgentProfile:       target.AgentProfile,
		IssueBackend:       target.EffectiveIssueBackend(),
		GitBackend:         target.EffectiveGitBackend(),
		PRBackend:          target.EffectivePRBackend(),
		IssueNumber:        ghIssue.Number,
		IssueTitle:         ghIssue.Title,
		IssueURL:           ghIssue.URL,
		BaseBranch:         target.Branch,
		Branch:             wt.Branch,
		WorktreePath:       wt.Path,
		WorktreeLease:      wt.Lease,
		ForkMode:           target.ForkMode,
		ForkOwner:          target.ForkOwner,
		UpstreamRepo:       target.UpstreamRepo,
		PushRemote:         target.EffectivePushRemote(),
		PushRepo:           target.PushRepo,
		ReusedRemoteBranch: wt.ReusedRemoteBranch,
		Status:             state.SessionStatusRunning,
		ProcessID:          os.Getpid(),
		StartedAt:          now,
		LastHeartbeatAt:    now,
		UpdatedAt:          now,
	}
	if enableSandbox {
		session.SandboxMode = true
	}
	if err := a.state.PutSession(session); err != nil {
		a.releaseUnrecordedWorktree(ctx, info.Repo, target.Path, wt, err)
		return err
	}

	a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, nil)

	fmt.Fprintf(a.stdout, "starting one-off session for %s issue #%d in %s\n", info.Repo, issueNumber, wt.Path)
	fmt.Fprintf(a.stdout, "note: this is a one-off session — the repository was not added to watched targets\n")

	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		_ = a.streamSessionLog(streamCtx, info.Repo, issueNumber)
	}()

	// Run the session synchronously so the CLI blocks until completion.
	var result state.Session
	if session.SandboxMode && a.sandboxManager != nil {
		result = a.runSandboxSession(ctx, target, ghIssue, session)
	} else {
		result = issuerunner.RunIssueSession(ctx, a.env, a.state, issueTracker, target, ghIssue, session)
	}
	stopStream()
	<-streamDone

	if err := a.state.PutSession(result); err != nil {
		a.logger.Error("start session result save failed", "repo", info.Repo, "issue", issueNumber, "err", err)
		return fmt.Errorf("session completed with status %s but result could not be saved: %w", result.Status, err)
	}

	a.syncSessionIssueLabelsBestEffort(ctx, &result, nil, nil, nil)

	switch result.Status {
	case state.SessionStatusSuccess:
		fmt.Fprintf(a.stdout, "session completed successfully for %s issue #%d\n", info.Repo, issueNumber)
		return nil
	case state.SessionStatusIncomplete:
		fmt.Fprintf(a.stdout, "session incomplete for %s issue #%d: %s (no PR created)\n", info.Repo, issueNumber, result.IncompleteReason)
		return fmt.Errorf("session incomplete: %s", result.IncompleteReason)
	case state.SessionStatusBlocked:
		fmt.Fprintf(a.stdout, "session blocked for %s issue #%d: %s\n", info.Repo, issueNumber, result.ResumeHint)
		return fmt.Errorf("session blocked: %s", result.BlockedReason.Summary)
	default:
		fmt.Fprintf(a.stdout, "session ended with status %s for %s issue #%d\n", result.Status, info.Repo, issueNumber)
		if result.LastError != "" {
			return fmt.Errorf("session failed: %s", result.LastError)
		}
		return fmt.Errorf("session ended with status %s", result.Status)
	}
}

func labelsToBackendLabels(names []string) []ghcli.Label {
	labels := make([]ghcli.Label, 0, len(names))
	for _, name := range names {
		labels = append(labels, ghcli.Label{Name: name})
	}
	return labels
}

func (a *App) runRecreateCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recreate", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante recreate [--repo <owner/name>] --issue <n>")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Recreate a stuck issue as a fresh duplicate, close the original as not planned,")
		fmt.Fprintln(w, "and clean up stale PR/branch/session artifacts.")
		fmt.Fprintln(w, "When --repo is omitted, the repository is inferred from the current watched checkout.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	repo := fs.String("repo", "", "repository slug")
	issue := fs.Int("issue", 0, "issue number")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if *issue <= 0 {
		return errors.New("usage: vigilante recreate --repo <owner/name> --issue <n>")
	}
	if *repo == "" {
		resolved, err := a.resolveRepoSlugFromCWD(ctx)
		if err != nil {
			return err
		}
		*repo = resolved
	}
	return a.RecreateSession(ctx, *repo, *issue, "cli")
}

func (a *App) resolveRepoSlugFromCWD(ctx context.Context) (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("could not determine the current directory; supply --repo <owner/name>: %w", err)
	}
	repoSlug, err := repo.DiscoverSlug(ctx, a.env.Runner, wd)
	if err != nil {
		return "", fmt.Errorf("no repository could be inferred from the current directory; supply --repo <owner/name>: %w", err)
	}
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return "", fmt.Errorf("load watch targets: %w", err)
	}
	for _, target := range targets {
		if strings.EqualFold(target.Repo, repoSlug) {
			return target.Repo, nil
		}
	}
	return "", fmt.Errorf("repository %s inferred from the current directory is not watched by Vigilante; add it with vigilante watch or supply --repo", repoSlug)
}

func (a *App) runDaemonCommand(ctx context.Context, args []string) error {
	if len(args) == 0 || isHelpToken(args[0]) {
		a.printDaemonUsage(a.stdout)
		return nil
	}
	if args[0] != "run" {
		return errors.New("usage: vigilante daemon run [--once]")
	}

	fs := flag.NewFlagSet("daemon run", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante daemon run [--once] [--interval duration]")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Run the watcher loop in the foreground.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	once := fs.Bool("once", false, "run a single scan")
	interval := fs.Duration("interval", defaultScanInterval, "scan interval")
	if err := parseFlagSet(fs, args[1:], a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}

	return a.DaemonRun(ctx, *interval, *once)
}

func (a *App) runServiceCommand(ctx context.Context, args []string) error {
	if len(args) == 0 || isHelpToken(args[0]) {
		a.printServiceUsage(a.stdout)
		return nil
	}
	if len(args) != 1 {
		return errors.New("usage: vigilante service <start|stop|restart>")
	}
	switch args[0] {
	case "start":
		return a.StartService(ctx)
	case "stop":
		return a.StopService(ctx)
	case "restart":
		return a.RestartService(ctx)
	}
	return errors.New("usage: vigilante service <start|stop|restart>")
}

func (a *App) runCompletionCommand(args []string) error {
	fs := flag.NewFlagSet("completion", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante completion <bash|fish|zsh>")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Generate a shell completion script.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: vigilante completion <bash|fish|zsh>")
	}

	script, err := completionScript(fs.Arg(0))
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(a.stdout, script)
	return err
}

func (a *App) runLogsCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante logs [--access [-w]] [--repo <owner/name>] [--issue <n>] [-f]")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "List daemon, access, and session log files or show a specific log.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	accessFlag := fs.Bool("access", false, "show the structured access log")
	watchFlag := fs.Bool("w", false, "follow the access log and show new entries as they arrive")
	fs.BoolVar(watchFlag, "watch", false, "follow the access log and show new entries as they arrive")
	followFlag := fs.Bool("f", false, "follow the session log in real-time")
	fs.BoolVar(followFlag, "follow", false, "follow the session log in real-time")
	repoFlag := fs.String("repo", "", "repository slug")
	issueFlag := fs.Int("issue", 0, "issue number")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if *watchFlag && !*accessFlag {
		return errors.New("-w is only supported with --access")
	}
	if *followFlag && (*repoFlag == "" || *issueFlag <= 0) {
		return errors.New("-f requires --repo and --issue")
	}
	if *followFlag && *accessFlag {
		return errors.New("-f cannot be combined with --access")
	}
	if *accessFlag {
		if *repoFlag != "" || *issueFlag > 0 {
			return errors.New("--access cannot be combined with --repo or --issue")
		}
		if *watchFlag {
			return a.watchAccessLog(ctx, a.state.AccessLogPath())
		}
		content, err := os.ReadFile(a.state.AccessLogPath())
		if err != nil {
			return errors.New("no access log found")
		}
		return renderAccessLogLines(a.stdout, content)
	}

	if *repoFlag != "" && *issueFlag > 0 {
		path := a.state.SessionLogPath(*repoFlag, *issueFlag)
		if *followFlag {
			return a.watchSessionLog(ctx, path)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("no log found for %s#%d", *repoFlag, *issueFlag)
		}
		_, err = fmt.Fprint(a.stdout, string(content))
		return err
	}

	entries, err := os.ReadDir(a.state.LogsDir())
	if err != nil {
		fmt.Fprintln(a.stdout, "no logs found")
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		fmt.Fprintf(a.stdout, "%-50s %8d bytes  %s\n",
			entry.Name(),
			info.Size(),
			info.ModTime().Format("2006-01-02 15:04"),
		)
	}
	return nil
}

// Status renders the live dashboard on a terminal, or the plain-text view
// when stdout is not a terminal.
func (a *App) Status(ctx context.Context) error {
	return a.StatusWithOptions(ctx, false)
}

// StatusWithOptions renders the status view, refreshing the plain-text view
// about once per second when watch is set. The dashboard is always live, so
// watch has no effect on it.
func (a *App) StatusWithOptions(ctx context.Context, watch bool) error {
	return a.statusWithOptions(ctx, watch, false)
}

func (a *App) statusWithOptions(ctx context.Context, watch, plain bool) error {
	if a.statusUsesDashboard(plain) {
		return a.statusDashboard(ctx)
	}
	if watch {
		return a.statusWatch(ctx, time.Second)
	}
	return a.statusExpanded(ctx)
}

func (a *App) runStatusCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, statusCommandUsage)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Show service, watch target, and session status.")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "On a terminal this renders a live dashboard; piped or redirected output is plain text.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	watch := fs.Bool("w", false, "refresh the plain-text view about once per second (the dashboard is always live)")
	fs.BoolVar(watch, "watch", false, "refresh the plain-text view about once per second (the dashboard is always live)")
	plain := fs.Bool("plain", false, "print the plain-text view instead of the live dashboard")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(statusCommandUsage)
	}
	return a.statusWithOptions(ctx, *watch, *plain)
}

func (a *App) statusServiceSection(ctx context.Context) (serviceStatusInfo, error) {
	status, err := service.ServiceStatus(ctx, a.env)
	if err != nil {
		return serviceStatusInfo{}, err
	}
	return serviceStatusInfo{
		State:         status.State,
		Manager:       status.Manager,
		Service:       status.Service,
		FilePath:      status.FilePath,
		Installed:     status.Installed,
		Running:       status.Running,
		DaemonVersion: status.DaemonVersion,
		DaemonCommit:  status.DaemonCommit,
	}, nil
}

func (a *App) StartService(ctx context.Context) error {
	started, err := service.Start(ctx, a.env)
	if err != nil {
		return err
	}
	if !started {
		fmt.Fprintln(a.stdout, "vigilante service is already running")
		return nil
	}
	fmt.Fprintln(a.stdout, "vigilante service started")
	return nil
}

func (a *App) StopService(ctx context.Context) error {
	stopped, err := service.Stop(ctx, a.env)
	if err != nil {
		return err
	}
	if !stopped {
		fmt.Fprintln(a.stdout, "vigilante service is already stopped")
		return nil
	}
	fmt.Fprintln(a.stdout, "vigilante service stopped")
	return nil
}

func (a *App) RestartService(ctx context.Context) error {
	if err := service.Restart(ctx, a.env); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "service restart requested")
	return nil
}

func (a *App) Setup(ctx context.Context) error {
	return a.SetupWithProvider(ctx, provider.DefaultID)
}

func (a *App) SetupWithProvider(ctx context.Context, providerID string) error {
	a.logger.Info("setup start install_daemon=true")
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	selectedProvider, err := provider.Resolve(providerID)
	if err != nil {
		return err
	}
	if err := a.ensureTooling(ctx, selectedProvider); err != nil {
		return err
	}
	if err := a.installBundledSkills(); err != nil {
		return err
	}
	if err := service.Install(ctx, a.env, a.state, selectedProvider); err != nil {
		return err
	}
	a.logger.Info("setup complete install_daemon=true")
	fmt.Fprintln(a.stdout, "setup complete")
	return nil
}

func (a *App) installBundledSkills() error {
	for _, runtimeHome := range []struct {
		runtime string
		home    string
	}{
		{runtime: skill.RuntimeCodex, home: a.state.CodexHome()},
		{runtime: skill.RuntimeClaude, home: a.state.ClaudeHome()},
		{runtime: skill.RuntimeGemini, home: a.state.GeminiHome()},
		{runtime: skill.RuntimeOpenCode, home: a.state.OpenCodeHome()},
	} {
		if err := skill.EnsureInstalled(runtimeHome.runtime, runtimeHome.home); err != nil {
			return err
		}
	}
	return a.installAgentProfileSkills()
}

// installAgentProfileSkills installs the bundled skills into every config
// directory an agent profile points a provider at, so sessions launched under
// a profile still resolve the /vigilante-* skills. An unusable profile is
// reported and skipped rather than failing the others.
func (a *App) installAgentProfileSkills() error {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		return err
	}
	a.reportAgentProfileErrors(config)
	names := make([]string, 0, len(config.AgentProfiles))
	for name := range config.AgentProfiles {
		names = append(names, name)
	}
	sort.Strings(names)
	installed := map[string]bool{}
	for _, name := range names {
		profile, err := config.AgentProfile(name)
		if err != nil {
			continue
		}
		for _, providerID := range provider.RegisteredIDs() {
			dir := provider.ProfileConfigDir(providerID, profile.Providers[providerID])
			// A relative directory is rejected when a session resolves the
			// profile; do not install into wherever setup happens to run.
			if dir == "" || !filepath.IsAbs(dir) || installed[providerID+"\x00"+dir] {
				continue
			}
			installed[providerID+"\x00"+dir] = true
			if err := skill.EnsureInstalled(providerID, dir); err != nil {
				return fmt.Errorf("install skills for agent profile %q into %s: %w", name, dir, err)
			}
		}
	}
	return nil
}

// reportAgentProfileErrors logs every unusable agent profile in config and
// prints it to stderr.
func (a *App) reportAgentProfileErrors(config state.ServiceConfig) {
	for _, err := range config.AgentProfileErrors() {
		a.logger.Error("agent profile invalid", "err", err)
		fmt.Fprintln(a.stderr, "config error:", err)
	}
}

// checkAgentProfiles validates config.json and the agent profiles at daemon
// start. An unreadable or malformed config.json is returned so the daemon does
// not run on silently defaulted settings. Individual profile problems are
// reported but never returned: targets that do not use a broken profile keep
// running, and a target that does is blocked when its session starts.
func (a *App) checkAgentProfiles() error {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		a.logger.Error("service config unreadable", "err", err)
		fmt.Fprintln(a.stderr, "config error:", err)
		return err
	}
	a.reportAgentProfileErrors(config)
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return nil
	}
	for _, target := range targets {
		name, auto, err := config.EffectiveAgentProfile(target)
		a.logger.Info("watch target agent profile selection", "repo", target.Repo, "agent_profile", name, "auto", auto)
		if err != nil {
			a.logger.Warn("watch target agent profile unavailable; its sessions will be blocked until it is fixed", "repo", target.Repo, "agent_profile", name, "err", err)
			fmt.Fprintf(a.stderr, "warning: %s: %v; sessions for this repository will be blocked until it is fixed\n", target.Repo, err)
		}
	}
	return nil
}

// requireAgentProfile fails when name is set but does not resolve to a usable
// agent profile in config.json.
func (a *App) requireAgentProfile(name string) error {
	if name == "" {
		return nil
	}
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		return err
	}
	_, err = config.AgentProfile(name)
	return err
}

func (a *App) Watch(ctx context.Context, rawPath string, labels []string, assignee string, maxParallel int) error {
	return a.WatchWithProvider(ctx, rawPath, labels, assignee, maxParallel, "")
}

func (a *App) WatchWithProvider(ctx context.Context, rawPath string, labels []string, assignee string, maxParallel int, providerID string) error {
	return a.watchWithOptions(ctx, rawPath, labels, assignee, maxParallel, providerID, watchIssueOptions{}, watchBranchOptions{}, watchSandboxOptions{})
}

func (a *App) watchWithOptions(ctx context.Context, rawPath string, labels []string, assignee string, maxParallel int, providerID string, issueOptions watchIssueOptions, branchOptions watchBranchOptions, sandboxOptions watchSandboxOptions) error {
	a.logger.Info("watch start", "raw_path", rawPath, "assignee", assignee, "max_parallel", maxParallel)
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	if maxParallel < 0 && maxParallel != unsetMaxParallel {
		return errors.New("max parallel must be at least 0")
	}
	if branchOptions.branchFlagSet && branchOptions.pinnedBranch == "" {
		return errors.New("branch cannot be empty")
	}
	if err := a.requireAgentProfile(sandboxOptions.agentProfile); err != nil {
		return err
	}
	if strings.TrimSpace(providerID) != "" {
		resolvedProvider, err := provider.Resolve(providerID)
		if err != nil {
			return err
		}
		providerID = resolvedProvider.ID()
	}
	issueBackend := strings.TrimSpace(strings.ToLower(issueOptions.issueBackend))
	if issueBackend != "" {
		if a.issueTrackerForBackend(issueBackend) == nil {
			return fmt.Errorf("unsupported issue tracker %q", issueBackend)
		}
	}
	issueStage := strings.TrimSpace(issueOptions.issueStage)

	repoPath, err := ExpandPath(rawPath)
	if err != nil {
		return err
	}

	info, err := repo.Discover(ctx, a.env.Runner, repoPath)
	if err != nil {
		return err
	}

	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return err
	}
	existingTarget := findWatchTargetByPath(targets, info.Path)
	effectiveIssueBackend := existingTarget.EffectiveIssueBackend()
	if issueBackend != "" {
		effectiveIssueBackend = issueBackend
	}
	effectiveIssueStage := existingTarget.IssueStage
	if issueStage != "" {
		effectiveIssueStage = issueStage
	}
	if existingTarget.Path == "" && effectiveIssueBackend == string(backend.BackendLinear) && strings.TrimSpace(effectiveIssueStage) == "" {
		effectiveIssueStage = "Todo"
	}
	if err := a.ensureIssueTrackerReady(ctx, effectiveIssueBackend); err != nil {
		return err
	}

	labels = normalizeLabels(labels)

	updated := false
	for i, target := range targets {
		if target.Path == info.Path {
			targets[i].Repo = info.Repo
			targets[i].Classification = info.Classification
			if strings.TrimSpace(targets[i].Provider) == "" {
				targets[i].Provider = provider.DefaultID
			}
			if providerID != "" {
				targets[i].Provider = providerID
			}
			if issueBackend != "" {
				if targets[i].IssueBackend != issueBackend {
					targets[i].ResolvedAssigneeLogin = ""
				}
				targets[i].IssueBackend = issueBackend
			}
			if issueStage != "" {
				targets[i].IssueStage = issueStage
			}
			if targets[i].EffectiveIssueBackend() == string(backend.BackendLinear) && strings.TrimSpace(targets[i].IssueStage) == "" {
				targets[i].IssueStage = "Todo"
			}
			targets[i].Labels = labels
			if assignee != "" {
				if targets[i].Assignee != assignee {
					targets[i].ResolvedAssigneeLogin = ""
				}
				targets[i].Assignee = assignee
			} else if targets[i].Assignee == "" {
				targets[i].Assignee = defaultAssigneeFilter
			}
			if maxParallel >= 0 {
				targets[i].MaxParallel = maxParallel
			}
			if branchOptions.forkFlagSet {
				targets[i].ForkMode = branchOptions.forkMode
				targets[i].ForkOwner = branchOptions.forkOwner
				if !branchOptions.forkMode {
					targets[i].PushRemote = ""
					targets[i].PushRepo = ""
				}
			}
			switch {
			case branchOptions.branchFlagSet:
				targets[i].BranchMode = state.BranchModePinned
				targets[i].Branch = branchOptions.pinnedBranch
				resolvedBranch, err := repo.ResolveBranch(ctx, a.env.Runner, info.Path, string(targets[i].EffectiveBranchMode()), targets[i].Branch)
				if err != nil {
					return err
				}
				targets[i].Branch = resolvedBranch
			case branchOptions.trackDefaultFlagSet:
				targets[i].BranchMode = state.BranchModeAuto
				resolvedBranch, err := repo.ResolveBranch(ctx, a.env.Runner, info.Path, string(targets[i].EffectiveBranchMode()), targets[i].Branch)
				if err != nil {
					return err
				}
				targets[i].Branch = resolvedBranch
			case targets[i].EffectiveBranchMode() == state.BranchModeAuto:
				resolvedBranch, err := repo.ResolveBranch(ctx, a.env.Runner, info.Path, string(targets[i].EffectiveBranchMode()), targets[i].Branch)
				if err != nil {
					return err
				}
				targets[i].Branch = resolvedBranch
			}
			if sandboxOptions.sandboxFlagSet {
				targets[i].SandboxMode = sandboxOptions.sandboxMode
			}
			if sandboxOptions.sandboxImage != "" {
				targets[i].SandboxImage = sandboxOptions.sandboxImage
			}
			if sandboxOptions.agentProfileFlagSet {
				targets[i].AgentProfile = sandboxOptions.agentProfile
			}
			updated = true
			break
		}
	}

	if !updated {
		target := state.WatchTarget{
			Path:           info.Path,
			Repo:           info.Repo,
			BranchMode:     state.BranchModeAuto,
			Branch:         info.Branch,
			ForkMode:       branchOptions.forkMode,
			ForkOwner:      branchOptions.forkOwner,
			Classification: info.Classification,
			Provider:       provider.DefaultID,
			Labels:         labels,
			Assignee:       assigneeOrDefault(assignee),
			MaxParallel:    configuredMaxParallel(maxParallel),
			AddedAt:        a.clock().Format(time.RFC3339),
			IssueBackend:   effectiveIssueBackend,
			IssueStage:     effectiveIssueStage,
			SandboxMode:    sandboxOptions.sandboxMode,
			SandboxImage:   sandboxOptions.sandboxImage,
			AgentProfile:   sandboxOptions.agentProfile,
		}
		if providerID != "" {
			target.Provider = providerID
		}
		if branchOptions.branchFlagSet {
			target.BranchMode = state.BranchModePinned
			target.Branch = branchOptions.pinnedBranch
			resolvedBranch, err := repo.ResolveBranch(ctx, a.env.Runner, info.Path, string(target.EffectiveBranchMode()), target.Branch)
			if err != nil {
				return err
			}
			target.Branch = resolvedBranch
		}
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].Path < targets[j].Path
	})
	if err := a.state.SaveWatchTargets(targets); err != nil {
		return err
	}

	if updated {
		updatedTarget := findWatchTargetByPath(targets, info.Path)
		a.logger.Info("watch updated", "path", info.Path, "repo", info.Repo, "branch", updatedTarget.Branch, "branch_mode", updatedTarget.EffectiveBranchMode(), "assignee", assigneeOrDefault(findWatchTargetAssignee(targets, info.Path)), "max_parallel", findWatchTargetMaxParallel(targets, info.Path))
		fmt.Fprintln(a.stdout, "updated", info.Path)
	} else {
		addedTarget := findWatchTargetByPath(targets, info.Path)
		a.logger.Info("watch added", "path", info.Path, "repo", info.Repo, "branch", addedTarget.Branch, "branch_mode", addedTarget.EffectiveBranchMode(), "assignee", assigneeOrDefault(assignee), "max_parallel", configuredMaxParallel(maxParallel))
		fmt.Fprintln(a.stdout, "watching", info.Path)
	}
	a.printWatchRuntimeGuidance(ctx)
	return nil
}

func (a *App) printWatchRuntimeGuidance(ctx context.Context) {
	status, err := service.ServiceStatus(ctx, a.env)
	if err != nil {
		fmt.Fprintf(a.stdout, "service status unavailable: %v\n", err)
		fmt.Fprintln(a.stdout, "next step: run `vigilante setup` to install the managed service, or `vigilante daemon run` to process the watchlist in the foreground.")
		return
	}

	switch {
	case status.Running:
		fmt.Fprintln(a.stdout, "managed service is running; this watch target will be picked up automatically.")
	case status.Installed:
		fmt.Fprintln(a.stdout, "managed service is installed but not running.")
		fmt.Fprintln(a.stdout, "next step: run `vigilante service restart` to resume automatic processing, or `vigilante daemon run` to process the watchlist in the foreground.")
	default:
		fmt.Fprintln(a.stdout, "managed service is not installed.")
		fmt.Fprintln(a.stdout, "next step: run `vigilante setup` to install it, or `vigilante daemon run` to process the watchlist in the foreground.")
	}
}

func (a *App) prepareExecutionTarget(ctx context.Context, target state.WatchTarget) (state.WatchTarget, error) {
	if !target.ForkMode {
		target.PushRemote = target.EffectivePushRemote()
		if strings.TrimSpace(target.PushRepo) == "" {
			target.PushRepo = target.Repo
		}
		return target, nil
	}
	return forkmode.PrepareTarget(ctx, a.env.Runner, target)
}

func (a *App) Unwatch(rawPath string) error {
	a.logger.Info("unwatch start", "raw_path", rawPath)
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	path, err := ExpandPath(rawPath)
	if err != nil {
		return err
	}

	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return err
	}

	filtered := targets[:0]
	removed := false
	for _, target := range targets {
		if target.Path == path {
			removed = true
			continue
		}
		filtered = append(filtered, target)
	}
	if !removed {
		return fmt.Errorf("watch target not found for %s", path)
	}
	if err := a.state.SaveWatchTargets(filtered); err != nil {
		return err
	}
	a.logger.Info("unwatch removed", "path", path)
	fmt.Fprintln(a.stdout, "removed", path)
	return nil
}

func (a *App) List(blockedOnly bool, runningOnly bool) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	if blockedOnly {
		return a.listBlockedSessions()
	}
	if runningOnly {
		return a.listRunningSessions()
	}
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		fmt.Fprintln(a.stdout, "no watch targets configured")
		return nil
	}
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	config, configErr := a.state.LoadServiceConfig()
	type listedTarget struct {
		state.WatchTarget
		EffectiveAgentProfile string             `json:"effective_agent_profile,omitempty"`
		AgentProfileSource    agentProfileSource `json:"agent_profile_source,omitempty"`
	}
	rows := make([]listedTarget, len(targets))
	for i, target := range targets {
		rows[i].WatchTarget = target
		profile := resolveWatchTargetProfile(target, config, configErr)
		if profile.Source != agentProfileSourceDefault {
			rows[i].EffectiveAgentProfile = profile.Name
			rows[i].AgentProfileSource = profile.Source
		}
	}
	return enc.Encode(rows)
}

func (a *App) DaemonRun(ctx context.Context, interval time.Duration, once bool) (runErr error) {
	if interval <= 0 {
		return errors.New("interval must be positive")
	}
	startedAt := time.Now().UTC()
	a.logger.Info("daemon run start", "once", once, "interval", interval, "version", a.version, "commit", build.CommitHash())
	telemetry.CaptureWorkflowEvent("daemon_execution_started", map[string]any{
		"feature_area":     "daemon",
		"invocation":       "daemon",
		"mode":             daemonMode(once),
		"interval_seconds": int(interval / time.Second),
	})
	defer func() {
		result := "success"
		if runErr != nil {
			result = "failure"
		}
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.Canceled) {
			result = "failure"
		}
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			result = "canceled"
		}
		telemetry.CaptureWorkflowEvent("daemon_execution_completed", map[string]any{
			"feature_area":     "daemon",
			"invocation":       "daemon",
			"mode":             daemonMode(once),
			"interval_seconds": int(interval / time.Second),
			"duration_ms":      time.Since(startedAt).Milliseconds(),
			"result":           result,
		})
	}()

	// Bring an already-oversized logs directory back within budget before doing
	// any work, so upgrading operators do not need a manual cleanup step.
	a.sweepLogsDir()

	if err := a.checkAgentProfiles(); err != nil {
		return err
	}

	// Initialize sandbox manager if sandbox mode is enabled.
	if err := a.initSandboxIfEnabled(ctx); err != nil {
		a.logger.Warn("sandbox initialization skipped", "err", err)
	}
	defer a.shutdownSandbox(ctx)

	if once {
		if err := a.ScanOnce(ctx); err != nil {
			return err
		}
		a.waitForSessions()
		return nil
	}

	for {
		if err := a.ScanOnce(ctx); err != nil {
			a.logger.Error("scan error", "err", err)
			fmt.Fprintln(a.stderr, "scan error:", err)
		}

		a.sweepLogsDir()

		if err := waitForNextScan(ctx, interval); err != nil {
			return err
		}
	}
}

func daemonMode(once bool) string {
	if once {
		return "once"
	}
	return "continuous"
}

func (a *App) ScanOnce(ctx context.Context) error {
	ctx = environment.WithAccessLogContext(ctx, environment.AccessLogContext{
		ExecutionContext: "scan",
		CorrelationID:    accessLogCorrelationID("scan", "all", 0),
	})
	a.logger.Info("scan start")
	locked, err := a.state.TryWithScanLock(func() (scanErr error) {
		if err := a.state.EnsureLayout(); err != nil {
			return err
		}
		resolvedAssignees := make(map[string]string)

		targets, err := a.state.LoadWatchTargets()
		if err != nil {
			return err
		}
		// No process-wide session lock: every write below goes through the
		// snapshot, which only touches rows this scan changed and leaves rows
		// another writer changed alone. Session results that land while the
		// scan is talking to GitHub are persisted by their own goroutine.
		snap, sessions, err := a.state.LoadSessionSnapshot(true)
		if err != nil {
			return err
		}
		issueDetailsCache := make(scanIssueDetailsCache)
		a.seedScanIssueDetailsCache(issueDetailsCache, sessions)
		sessions, throttled, err := a.enforceGitHubRateLimit(ctx, sessions)
		if err != nil {
			return err
		}
		if throttled {
			if _, err := a.commitSessions(snap, sessions, "rate_limit"); err != nil {
				return err
			}
			fmt.Fprintln(a.stdout, "scan paused: GitHub REST core quota is below the low-quota threshold")
			a.logger.Info("scan paused by github rate limit")
			return nil
		}
		ctx, finishPolling := a.prepareCommentPolling(ctx, sessions)
		defer func() {
			if scanErr != nil && sessions == nil {
				return
			}
			finishPolling(sessions)
			_, commitErr := a.commitSessions(snap, sessions, "scan_end")
			scanErr = errors.Join(scanErr, commitErr)
		}()
		a.runCommentSweeps(ctx, targets, sessions)
		sessions, err = a.processGitHubCleanupRequests(ctx, sessions)
		if err != nil {
			return err
		}
		sessions, err = a.processGitHubRecreateRequests(ctx, sessions)
		if err != nil {
			return err
		}
		sessions, err = a.recoverStalledSessions(ctx, sessions, issueDetailsCache)
		if err != nil {
			return err
		}
		sessions, err = a.cleanupClosedIssueSessions(ctx, sessions, issueDetailsCache)
		if err != nil {
			return err
		}
		a.reconcileFailedPolling(ctx, sessions, issueDetailsCache)
		sessions, err = a.rerunIncompleteSessions(ctx, sessions, issueDetailsCache)
		if err != nil {
			return err
		}
		sessions, err = a.processGitHubResumeRequests(ctx, sessions, issueDetailsCache)
		if err != nil {
			return err
		}
		sessions, err = a.cleanupInactiveBlockedSessions(ctx, sessions)
		if err != nil {
			return err
		}
		sessions, maintenanceDue := a.maintainPullRequests(sessions)
		a.persistScanIssueDetailsCache(sessions, issueDetailsCache)
		if sessions, err = a.commitSessions(snap, sessions, "maintenance"); err != nil {
			return err
		}
		a.launchDuePullRequestMaintenance(ctx, sessions, maintenanceDue, issueDetailsCache)
		startedCount := 0

		for i := range targets {
			target := &targets[i]
			targetCtx := a.withWatchTargetAccessLogContext(ctx, "scan", *target)
			target.Assignee = assigneeOrDefault(target.Assignee)
			if strings.TrimSpace(target.Provider) == "" {
				target.Provider = provider.DefaultID
			}
			target.MaxParallel = configuredMaxParallel(target.MaxParallel)
			target.Classification = repo.Classify(target.Path)
			if target.EffectiveBranchMode() == state.BranchModeAuto {
				resolvedBranch, err := repo.ResolveBranch(targetCtx, a.env.Runner, target.Path, string(target.EffectiveBranchMode()), target.Branch)
				if err != nil {
					target.LastScanAt = a.clock().Format(time.RFC3339)
					a.logger.Error("scan repo branch resolution failed", "repo", target.Repo, "path", target.Path, "err", err)
					fmt.Fprintf(a.stdout, "repo: %s scan failed: %s\n", target.Repo, summarizeText(err.Error()))
					continue
				}
				if target.Branch != resolvedBranch {
					a.logger.Info("watch branch refreshed", "repo", target.Repo, "path", target.Path, "old", target.Branch, "new", resolvedBranch, "mode", target.EffectiveBranchMode())
					target.Branch = resolvedBranch
				}
			}
			var started int
			sessions, started, err = a.processGitHubIterationRequestsForTarget(targetCtx, *target, snap, sessions, issueDetailsCache)
			if err != nil {
				return err
			}
			startedCount += started
			a.logger.Info("scan repo classified", "repo", target.Repo, "shape", target.Classification.Shape, "hints", len(target.Classification.ProcessHints.WorkspaceConfigFiles))
			a.logger.Info("scan repo start", "repo", target.Repo, "path", target.Path, "max_parallel", target.MaxParallel)
			issueTracker := a.issueTrackerForTarget(*target)
			projectRef := a.issueProjectForTarget(*target)
			intakeCtx := environment.WithAccessLogContext(targetCtx, environment.AccessLogContext{Operation: environment.OperationIntake})
			resolvedAssignee, err := a.resolveWatchTargetAssignee(intakeCtx, target, issueTracker, resolvedAssignees)
			if err != nil {
				target.LastScanAt = a.clock().Format(time.RFC3339)
				a.logger.Error("scan repo issues failed", "repo", target.Repo, "err", err)
				fmt.Fprintf(a.stdout, "repo: %s scan failed: %s\n", target.Repo, summarizeText(err.Error()))
				continue
			}
			issues, err := issueTracker.ListOpenWorkItems(intakeCtx, projectRef, resolvedAssignee)
			target.LastScanAt = a.clock().Format(time.RFC3339)
			if err != nil {
				a.logger.Error("scan repo issues failed", "repo", target.Repo, "err", err)
				fmt.Fprintf(a.stdout, "repo: %s scan failed: %s\n", target.Repo, summarizeText(err.Error()))
				continue
			}
			a.logger.Info("scan repo issues", "repo", target.Repo, "open_issues", len(issues))

			activeCount := ghcli.ActiveSessionCount(sessions, *target)
			eligibleIssues := ghcli.SelectIssues(issues, sessions, *target, len(issues))
			availableSlots := len(issues)
			if target.MaxParallel > 0 {
				availableSlots = target.MaxParallel - activeCount
				if availableSlots < 0 {
					availableSlots = 0
				}
			}
			nextIssues := ghcli.SelectIssues(issues, sessions, *target, availableSlots)
			for _, queued := range eligibleIssues[len(nextIssues):] {
				a.syncQueuedIssueLabelsBestEffort(ctx, target.Repo, queued.Number)
			}
			if len(nextIssues) == 0 {
				a.logger.Info("scan repo no eligible issues", "repo", target.Repo)
				fmt.Fprintf(a.stdout, "repo: %s no eligible issues (%d open)\n", target.Repo, len(issues))
				continue
			}
			for _, next := range nextIssues {
				a.logger.Info("scan repo selected issue", "repo", target.Repo, "issue", next.Number, "title", next.Title)

				selectedProvider, selectedModel, providerErr := resolveIssueProvider(*target, next)
				if providerErr != nil {
					a.logger.Info("scan repo issue provider conflict", "repo", target.Repo, "issue", next.Number, "err", providerErr)
					fmt.Fprintf(a.stdout, "repo: %s skipped issue #%d: %s\n", target.Repo, next.Number, summarizeText(providerErr.Error()))
					continue
				}
				if selectedProvider != target.Provider {
					a.logger.Info("scan repo issue provider override", "repo", target.Repo, "issue", next.Number, "provider", selectedProvider)
				}
				a.logger.Info("scan repo issue skill", "repo", target.Repo, "issue", next.Number, "skill", skill.IssueImplementationSkill(*target), "shape", target.Classification.Shape)
				issueCtx := a.withIssueAccessLogContext(targetCtx, "scan", target.Repo, next.Number, target.Branch, "")
				resolvedBranch, err := repo.ResolveBranch(issueCtx, a.env.Runner, target.Path, string(target.EffectiveBranchMode()), target.Branch)
				if err != nil {
					session := blockedIssueSessionForDispatchFailure(*target, next, selectedProvider, err, a.clock())
					previous, _ := findSession(sessions, target.Repo, next.Number)
					a.commentDispatchFailure(ctx, previous, &session, "dispatch")
					a.logger.Info("scan repo dispatch blocked", "repo", target.Repo, "issue", next.Number, "err", err)
					sessions = upsertSession(sessions, session)
					committed, commitErr := a.commitSessions(snap, sessions, "dispatch")
					if commitErr != nil {
						return commitErr
					}
					sessions = committed
					a.emitSessionTransition(previous.Status, session, "dispatch")
					a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, issueDetailsCache)
					fmt.Fprintf(a.stdout, "repo: %s blocked issue #%d: %s\n", target.Repo, next.Number, summarizeText(err.Error()))
					continue
				}
				target.Branch = resolvedBranch
				preparedTarget, err := a.prepareExecutionTarget(issueCtx, *target)
				if err != nil {
					session := blockedIssueSessionForDispatchFailure(*target, next, selectedProvider, err, a.clock())
					previous, _ := findSession(sessions, target.Repo, next.Number)
					a.commentDispatchFailure(ctx, previous, &session, "dispatch")
					a.logger.Info("scan repo dispatch blocked", "repo", target.Repo, "issue", next.Number, "err", err)
					sessions = upsertSession(sessions, session)
					committed, commitErr := a.commitSessions(snap, sessions, "dispatch")
					if commitErr != nil {
						return commitErr
					}
					sessions = committed
					a.emitSessionTransition(previous.Status, session, "dispatch")
					a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, issueDetailsCache)
					fmt.Fprintf(a.stdout, "repo: %s blocked issue #%d: %s\n", target.Repo, next.Number, summarizeText(err.Error()))
					continue
				}
				*target = preparedTarget

				previousSession, hasPrevious := findSession(sessions, target.Repo, next.Number)
				wt, err := a.createIssueWorktree(issueCtx, preparedTarget, next.Number, next.Title, previousSession, hasPrevious)
				if err != nil {
					session := blockedIssueSessionForDispatchFailure(*target, next, selectedProvider, err, a.clock())
					previous, _ := findSession(sessions, target.Repo, next.Number)
					a.commentDispatchFailure(ctx, previous, &session, "dispatch")
					a.logger.Info("scan repo dispatch blocked", "repo", target.Repo, "issue", next.Number, "err", err)
					sessions = upsertSession(sessions, session)
					committed, commitErr := a.commitSessions(snap, sessions, "dispatch")
					if commitErr != nil {
						return commitErr
					}
					sessions = committed
					a.emitSessionTransition(previous.Status, session, "dispatch")
					a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, issueDetailsCache)
					fmt.Fprintf(a.stdout, "repo: %s blocked issue #%d: %s\n", target.Repo, next.Number, summarizeText(err.Error()))
					continue
				}
				a.logger.Info("scan repo worktree ready", "repo", target.Repo, "issue", next.Number, "path", wt.Path, "branch", wt.Branch, "reused_remote", wt.ReusedRemoteBranch != "")

				diffSummary := ""
				if strings.TrimSpace(wt.ReusedRemoteBranch) != "" {
					diffSummary, err = summarizeIssueBranchDiff(issueCtx, a.env.Runner, target.Path, target.Branch, wt.Branch)
					if err != nil {
						if cleanupErr := worktree.CleanupAllocationArtifacts(issueCtx, a.env.Runner, target.Path, wt.Path, wt.Lease, []string{wt.Branch}); cleanupErr != nil {
							a.logger.Error("reused remote issue branch cleanup failed", "repo", target.Repo, "issue", next.Number, "branch", wt.Branch, "worktree", wt.Path, "err", cleanupErr)
						}
						session := blockedIssueSessionForDispatchFailure(*target, next, selectedProvider, fmt.Errorf("analyze reused remote issue branch %q against %q: %w", wt.Branch, target.Branch, err), a.clock())
						session.Branch = wt.Branch
						session.BaseBranch = target.Branch
						session.WorktreePath = wt.Path
						session.WorktreeLease = wt.Lease
						session.ReusedRemoteBranch = wt.ReusedRemoteBranch
						a.logger.Info("scan repo dispatch blocked", "repo", target.Repo, "issue", next.Number, "branch", wt.Branch, "err", err)
						sessions = upsertSession(sessions, session)
						committed, commitErr := a.commitSessions(snap, sessions, "dispatch")
						if commitErr != nil {
							return commitErr
						}
						sessions = committed
						a.emitSessionTransition("", session, "dispatch")
						fmt.Fprintf(a.stdout, "repo: %s blocked issue #%d: %s\n", target.Repo, next.Number, summarizeText(session.LastError))
						continue
					}
					a.logger.Info("scan repo reused remote issue branch", "repo", target.Repo, "issue", next.Number, "branch", wt.Branch, "base", target.Branch, "diff", summarizeText(diffSummary))
				}

				session := state.Session{
					RepoPath:           target.Path,
					Repo:               target.Repo,
					Provider:           selectedProvider,
					Model:              selectedModel,
					IssueBackend:       target.EffectiveIssueBackend(),
					GitBackend:         target.EffectiveGitBackend(),
					PRBackend:          target.EffectivePRBackend(),
					IssueNumber:        next.Number,
					IssueTitle:         next.Title,
					IssueURL:           next.URL,
					BaseBranch:         target.Branch,
					Branch:             wt.Branch,
					WorktreePath:       wt.Path,
					WorktreeLease:      wt.Lease,
					ForkMode:           target.ForkMode,
					ForkOwner:          target.ForkOwner,
					UpstreamRepo:       target.UpstreamRepo,
					PushRemote:         target.EffectivePushRemote(),
					PushRepo:           target.PushRepo,
					ReusedRemoteBranch: wt.ReusedRemoteBranch,
					BranchDiffSummary:  diffSummary,
					Status:             state.SessionStatusRunning,
					ProcessID:          os.Getpid(),
					StartedAt:          a.clock().Format(time.RFC3339),
					LastHeartbeatAt:    a.clock().Format(time.RFC3339),
					UpdatedAt:          a.clock().Format(time.RFC3339),
				}
				if previous, ok := findSession(sessions, target.Repo, next.Number); ok {
					carryStaleAutoRestartState(&session, previous)
					carryBlockedCommentState(&session, previous)
				}
				sessions = upsertSession(sessions, session)
				committed, commitErr := a.commitSessions(snap, sessions, "dispatch")
				if commitErr != nil {
					a.releaseUnrecordedWorktree(ctx, target.Repo, target.Path, wt, commitErr)
					return commitErr
				}
				sessions = committed
				a.emitSessionTransition("", session, "dispatch")
				a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, issueDetailsCache)
				startedCount++
				fmt.Fprintf(a.stdout, "repo: %s started issue #%d in %s\n", target.Repo, next.Number, wt.Path)

				a.launchIssueSession(ctx, *target, next, session)
			}
		}

		fmt.Fprintf(a.stdout, "scanned %d watch target(s), started %d issue session(s)\n", len(targets), startedCount)
		a.logger.Info("scan complete", "targets", len(targets), "started", startedCount)

		a.scanPackageHardeningForTargets(ctx, targets)

		return a.state.SaveWatchTargets(targets)
	})
	if err != nil {
		return err
	}
	if !locked {
		a.logger.Info("scan skipped; another daemon process holds the scan lock")
		fmt.Fprintln(a.stdout, "scan skipped: another vigilante daemon is already scanning")
		return nil
	}
	return nil
}

func (a *App) resolveWatchTargetAssignee(ctx context.Context, target *state.WatchTarget, issueTracker backend.IssueTracker, resolvedAssignees map[string]string) (string, error) {
	if target.Assignee != "me" || issueTracker.ID() != backend.BackendGitHub {
		return issueTracker.ResolveAssignee(ctx, target.Assignee)
	}

	if login := strings.TrimSpace(target.ResolvedAssigneeLogin); login != "" {
		a.logger.Info("watch assignee cache reused", "repo", target.Repo, "assignee", target.Assignee, "login", login)
		resolvedAssignees[target.Assignee] = login
		return login, nil
	}

	if login := strings.TrimSpace(resolvedAssignees[target.Assignee]); login != "" {
		target.ResolvedAssigneeLogin = login
		a.logger.Info("watch assignee cache hydrated", "repo", target.Repo, "assignee", target.Assignee, "login", login)
		return login, nil
	}

	login, err := issueTracker.ResolveAssignee(ctx, target.Assignee)
	if err != nil {
		return "", err
	}
	login = strings.TrimSpace(login)
	target.ResolvedAssigneeLogin = login
	resolvedAssignees[target.Assignee] = login
	a.logger.Info("watch assignee cache refreshed", "repo", target.Repo, "assignee", target.Assignee, "login", login)
	return login, nil
}

func (a *App) recoverStalledSessions(ctx context.Context, sessions []state.Session, issueCache scanIssueDetailsCache) ([]state.Session, error) {
	threshold := stalledSessionThreshold()
	restartDelay := defaultStaleAutoRestartDelay

	for i := range sessions {
		session := &sessions[i]
		if session.Status != state.SessionStatusRunning {
			continue
		}
		if sessionProcessAlive(session.ProcessID) {
			clearStaleAutoRestartPending(session)
			continue
		}

		stale, reason := isStalledSession(*session, a.clock(), threshold)
		if !stale {
			clearStaleAutoRestartPending(session)
			continue
		}

		recovered, err := a.reconcileStaleRunningSession(ctx, session, issueCache, reason, true)
		if err != nil {
			a.recordSessionFailure(session, "issue_execution", "github stale-session reconciliation", err)
			a.logger.Error("stalled session github reconciliation failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
			continue
		}
		if recovered {
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, issueCache)
			continue
		}

		now := a.clock()
		pendingSince, hasPending := staleAutoRestartPendingSince(*session)
		if !hasPending {
			session.StaleAutoRestartPendingSince = now.Format(time.RFC3339)
			session.UpdatedAt = now.Format(time.RFC3339)
			a.logger.Info("stalled session auto restart pending", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "reason", reason, "pending_since", session.StaleAutoRestartPendingSince, "delay", restartDelay)
			continue
		}
		if now.Sub(pendingSince) < restartDelay {
			a.logger.Info("stalled session auto restart waiting", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "reason", reason, "pending_since", pendingSince.Format(time.RFC3339), "delay", restartDelay)
			continue
		}
		if session.StaleAutoRestartAttempts >= staleAutoRestartAttemptLimit {
			nowText := now.Format(time.RFC3339)
			previousStatus := session.Status
			session.Status = state.SessionStatusFailed
			session.ProcessID = 0
			session.LastHeartbeatAt = ""
			session.EndedAt = nowText
			session.UpdatedAt = nowText
			session.LastError = fmt.Sprintf("automatic stale-session restart limit reached after %d attempts; manual intervention required", staleAutoRestartAttemptLimit)
			session.StaleAutoRestartStoppedAt = nowText
			clearStaleAutoRestartPending(session)
			a.emitSessionTransition(previousStatus, *session, "stalled_auto_restart_limit")
			a.logger.Info("stalled session auto restart limit reached", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "attempts", session.StaleAutoRestartAttempts, "reason", reason)
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "Manual Intervention Required",
				Emoji:      "🧯",
				Percent:    85,
				ETAMinutes: 5,
				Items: []string{
					fmt.Sprintf("The local session on `%s` is still stale (%s).", session.Branch, reason),
					fmt.Sprintf("Vigilante already used all %d automatic stale-session restart attempts for this issue.", staleAutoRestartAttemptLimit),
					fmt.Sprintf("Next step: inspect the local state and run `vigilante redispatch --repo %s --issue %d` when it is safe to try again.", session.Repo, session.IssueNumber),
				},
				Tagline: "No loops without consent.",
			})
			if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "blocked", "stalled_auto_restart_limit"); err != nil {
				session.LastError = err.Error()
				session.UpdatedAt = a.clock().Format(time.RFC3339)
				a.logger.Error("stalled session auto restart limit comment failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
			}
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
			continue
		}

		if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, []string{session.Branch}); err != nil {
			session.LastError = fmt.Sprintf("stalled session detected (%s) but cleanup failed: %v", reason, err)
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			session.CleanupError = err.Error()
			a.logger.Error("stalled session cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "reason", reason, "err", err)
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "Blocked",
				Emoji:      "🛠️",
				Percent:    65,
				ETAMinutes: 15,
				Items: []string{
					fmt.Sprintf("The local session on `%s` stalled (%s).", session.Branch, reason),
					fmt.Sprintf("Automatic cleanup failed: `%s`.", summarizeMaintenanceError(err)),
					"Next step: resolve the cleanup problem before redispatching the issue.",
				},
				Tagline: "The gem cannot be polished without friction.",
			})
			if commentErr := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "blocked", "stalled_recovery"); commentErr != nil {
				session.LastError = commentErr.Error()
				session.UpdatedAt = a.clock().Format(time.RFC3339)
				a.logger.Error("stalled session cleanup comment failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", commentErr)
			}
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
			continue
		}

		nowText := now.Format(time.RFC3339)
		previousStatus := session.Status
		session.Status = state.SessionStatusFailed
		session.ProcessID = 0
		session.LastHeartbeatAt = ""
		session.StaleAutoRestartAttempts++
		session.StaleAutoRestartStoppedAt = ""
		clearStaleAutoRestartPending(session)
		session.CleanupCompletedAt = nowText
		session.CleanupError = ""
		session.EndedAt = nowText
		session.UpdatedAt = nowText
		session.LastError = fmt.Sprintf("automatic stale-session restart attempt %d/%d triggered: %s", session.StaleAutoRestartAttempts, staleAutoRestartAttemptLimit, reason)
		a.emitSessionTransition(previousStatus, *session, "stalled_auto_restart")
		a.logger.Info("stalled session auto restart triggered", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "attempt", session.StaleAutoRestartAttempts, "reason", staleAutoRestartAttemptLimit)
		body := ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Implementation In Progress",
			Emoji:      "♻️",
			Percent:    25,
			ETAMinutes: 15,
			Items: []string{
				fmt.Sprintf("The previous local session on `%s` stalled (%s).", session.Branch, reason),
				fmt.Sprintf("Vigilante cleaned up the abandoned worktree and started automatic restart attempt %d/%d.", session.StaleAutoRestartAttempts, staleAutoRestartAttemptLimit),
				"Next step: launch a fresh implementation session in a new worktree now.",
			},
			Tagline: "Try again, but keep count.",
		})
		if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "progress", "stalled_auto_restart"); err != nil {
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			a.logger.Error("stalled session auto restart comment failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		}
		a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
	}

	return sessions, nil
}

func (a *App) enforceGitHubRateLimit(ctx context.Context, sessions []state.Session) ([]state.Session, bool, error) {
	now := a.clock()
	cachedSnapshot, cachedActive, resumed := a.currentGitHubRateLimitState(now)
	if resumed {
		a.logger.Info("github rate limit pause expired; refreshing snapshot")
	}

	snapshot, err := a.rateLimiter.GetRateLimitSnapshot(ctx)
	if err != nil {
		a.logger.Error("github rate limit fetch failed", "err", err)
		if cachedActive {
			a.logger.Info("github rate limit pause active", "core_remaining", cachedSnapshot.Core.Remaining, "reset_at", cachedSnapshot.Core.ResetAt.Format(time.RFC3339))
			return a.notifyGitHubLowQuotaSessions(ctx, sessions, cachedSnapshot), true, nil
		}
		return a.clearExpiredGitHubResumeState(sessions, now), false, nil
	}
	if snapshot.Core.Remaining > githubCoreLowQuotaThreshold {
		if cachedActive {
			a.clearGitHubRateLimitState(false)
			a.logger.Info("github rate limit pause cleared by live snapshot", "core_remaining", snapshot.Core.Remaining, "reset_at", snapshot.Core.ResetAt.Format(time.RFC3339))
		}
		return a.clearExpiredGitHubResumeState(sessions, now), false, nil
	}

	if cachedActive {
		a.refreshGitHubRateLimitState(snapshot)
		a.logger.Info("github rate limit pause active", "core_remaining", snapshot.Core.Remaining, "reset_at", snapshot.Core.ResetAt.Format(time.RFC3339))
	} else {
		a.setGitHubRateLimitState(snapshot)
		a.logger.Info("github rate limit pause entered", "core_remaining", snapshot.Core.Remaining, "reset_at", snapshot.Core.ResetAt.Format(time.RFC3339))
	}
	return a.notifyGitHubLowQuotaSessions(ctx, sessions, snapshot), true, nil
}

func (a *App) currentGitHubRateLimitState(now time.Time) (ghcli.RateLimitSnapshot, bool, bool) {
	a.githubRateLimitMu.Lock()
	defer a.githubRateLimitMu.Unlock()

	if !a.githubRateLimitState.Active {
		return ghcli.RateLimitSnapshot{}, false, false
	}
	if !a.githubRateLimitState.ResetAt.IsZero() && now.Before(a.githubRateLimitState.ResetAt) {
		return a.githubRateLimitState.Snapshot, true, false
	}

	snapshot := a.githubRateLimitState.Snapshot
	a.githubRateLimitState = githubRateLimitState{}
	a.emitGitHubRateLimitEvent("resumed", snapshot)
	return ghcli.RateLimitSnapshot{}, false, true
}

func (a *App) setGitHubRateLimitState(snapshot ghcli.RateLimitSnapshot) {
	a.githubRateLimitMu.Lock()
	a.githubRateLimitState = githubRateLimitState{
		Active:   true,
		ResetAt:  snapshot.Core.ResetAt,
		Snapshot: snapshot,
	}
	a.githubRateLimitMu.Unlock()
	a.emitGitHubRateLimitEvent("paused", snapshot)
}

func (a *App) refreshGitHubRateLimitState(snapshot ghcli.RateLimitSnapshot) {
	a.githubRateLimitMu.Lock()
	a.githubRateLimitState = githubRateLimitState{
		Active:   true,
		ResetAt:  snapshot.Core.ResetAt,
		Snapshot: snapshot,
	}
	a.githubRateLimitMu.Unlock()
}

func (a *App) clearGitHubRateLimitState(emit bool) {
	a.githubRateLimitMu.Lock()
	snapshot := a.githubRateLimitState.Snapshot
	wasActive := a.githubRateLimitState.Active
	a.githubRateLimitState = githubRateLimitState{}
	a.githubRateLimitMu.Unlock()

	if emit && wasActive {
		a.emitGitHubRateLimitEvent("resumed", snapshot)
	}
}

// notifyGitHubLowQuotaSessions records the delay locally. Posting a GitHub
// notice here used to spend the last requests and retry failed writes each scan.
func (a *App) notifyGitHubLowQuotaSessions(_ context.Context, sessions []state.Session, snapshot ghcli.RateLimitSnapshot) []state.Session {
	resetAt := snapshot.Core.ResetAt.Format(time.RFC3339)
	for i := range sessions {
		if !sessionAffectedByGitHubRateLimitPause(sessions[i]) {
			continue
		}
		sessions[i].ResumeAfter = resetAt
		sessions[i].LastGitHubDelayResetAt = resetAt
	}
	return sessions
}

func (a *App) clearExpiredGitHubResumeState(sessions []state.Session, now time.Time) []state.Session {
	for i := range sessions {
		session := &sessions[i]
		if strings.TrimSpace(session.ResumeAfter) == "" {
			continue
		}
		resumeAfter, err := time.Parse(time.RFC3339, session.ResumeAfter)
		if err != nil || now.Before(resumeAfter) {
			continue
		}
		session.ResumeAfter = ""
	}
	return sessions
}

func sessionAffectedByGitHubRateLimitPause(session state.Session) bool {
	if session.IssueNumber <= 0 {
		return false
	}
	if strings.TrimSpace(session.Repo) == "" || session.CleanupCompletedAt != "" || session.MonitoringStoppedAt != "" {
		return false
	}
	switch session.Status {
	case state.SessionStatusRunning, state.SessionStatusResuming:
		return true
	case state.SessionStatusSuccess:
		return session.PullRequestNumber > 0 && !strings.EqualFold(strings.TrimSpace(session.PullRequestState), "closed") && !strings.EqualFold(strings.TrimSpace(session.PullRequestState), "merged")
	default:
		return false
	}
}

// maintainPullRequests marks every session due for pull request maintenance as
// in flight and returns their keys. It does not start the work: the caller must
// commit the marked sessions first and then call launchDuePullRequestMaintenance.
// The background result is only applied while the stored row still carries the
// flag, so a goroutine started before the flag is persisted can finish first,
// see the flag unset, and drop its result.
func (a *App) maintainPullRequests(sessions []state.Session) ([]state.Session, map[string]bool) {
	due := make(map[string]bool)
	for i := range sessions {
		session := &sessions[i]
		if session.Status != state.SessionStatusSuccess || session.CleanupCompletedAt != "" || session.MonitoringStoppedAt != "" {
			continue
		}
		if session.PullRequestMaintenanceInFlight {
			continue
		}
		if shouldDelaySuccessfulSessionPoll(*session, a.clock()) {
			continue
		}
		session.PullRequestMaintenanceInFlight = true
		session.UpdatedAt = a.clock().Format(time.RFC3339)
		due[sessionKey(session.Repo, session.IssueNumber)] = true
	}
	return sessions, due
}

// launchDuePullRequestMaintenance starts maintenance for the sessions
// maintainPullRequests marked, once that mark is committed. A session whose
// committed copy lost the flag, because another writer changed it first, is
// skipped rather than started without a row to report back to.
func (a *App) launchDuePullRequestMaintenance(ctx context.Context, sessions []state.Session, due map[string]bool, issueCache scanIssueDetailsCache) {
	for _, session := range sessions {
		key := sessionKey(session.Repo, session.IssueNumber)
		if !due[key] || !session.PullRequestMaintenanceInFlight {
			continue
		}
		a.launchPullRequestMaintenance(ctx, session, issueCache[key])
	}
}

func (a *App) cleanupClosedIssueSessions(ctx context.Context, sessions []state.Session, issueCache scanIssueDetailsCache) ([]state.Session, error) {
	for i := range sessions {
		session := &sessions[i]
		if session.Status == state.SessionStatusRunning || session.Status == state.SessionStatusResuming || session.PullRequestMaintenanceInFlight {
			continue
		}
		if session.Status == state.SessionStatusClosed {
			a.closeIssueSession(ctx, session, nil, issueCache)
			continue
		}
		if session.MonitoringStoppedAt != "" || !commentPollDue(ctx, *session) {
			continue
		}
		if session.Status == state.SessionStatusSuccess && shouldDelaySuccessfulSessionPoll(*session, a.clock()) {
			continue
		}
		issue, err := a.loadSessionIssueDetails(ctx, issueCache, session)
		if err != nil {
			if ghcli.IsIssueUnavailableError(err) {
				a.closeIssueSession(ctx, session, nil, issueCache)
			} else if !errors.Is(err, errIssueLookupBackoff) {
				session.LastMaintenanceError = err.Error()
				a.logger.Error("issue lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(issue.State), "closed") {
			a.closeIssueSession(ctx, session, issue, issueCache)
		}
	}
	return sessions, nil
}

// closeIssueSession retires polling before attempting cleanup. Later scans retry
// only local cleanup, including closed sessions saved by older versions.
func (a *App) closeIssueSession(ctx context.Context, session *state.Session, issue *ghcli.IssueDetails, cache scanIssueDetailsCache) {
	if session.Status == state.SessionStatusRunning || session.Status == state.SessionStatusResuming || session.PullRequestMaintenanceInFlight {
		return
	}
	ctx = withSessionAccessLogContext(ctx, "maintenance", *session)
	newlyClosed := session.Status != state.SessionStatusClosed
	session.Status = state.SessionStatusClosed
	if newlyClosed {
		session.MonitoringStoppedAt = a.clock().Format(time.RFC3339)
		session.UpdatedAt = a.clock().Format(time.RFC3339)
		if issue != nil {
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, issue, cache)
		}
	}
	if session.CleanupCompletedAt != "" || (session.CleanupAttempts >= maxAutomaticCleanupAttempts && session.BlockedStage == "automatic_worktree_cleanup" && session.MonitoringStoppedAt != "") {
		return
	}
	if session.CleanupAttempts < maxAutomaticCleanupAttempts {
		if err := a.cleanupSessionArtifacts(ctx, session, "issue_closed"); err == nil {
			a.logger.Info("cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "source", "issue_closed")
			return
		} else {
			session.CleanupAttempts++
			a.logger.Error("cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "source", "issue_closed", "err", err)
		}
	}
	if session.CleanupAttempts >= maxAutomaticCleanupAttempts {
		if err := a.stopAutomaticCleanupAfterLimit(ctx, session); err != nil {
			a.logger.Error("cleanup retry limit notification failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
		}
	}
}

func (a *App) cleanupSessionArtifacts(ctx context.Context, session *state.Session, source string) error {
	ctx = withSessionAccessLogContext(ctx, "maintenance", *session)
	now := a.clock().Format(time.RFC3339)
	session.LastCleanupSource = source
	if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, []string{session.Branch}); err != nil {
		session.CleanupError = err.Error()
		session.UpdatedAt = now
		return err
	}

	session.CleanupCompletedAt = now
	session.CleanupAttempts = 0
	session.CleanupError = ""
	if session.BlockedStage == "automatic_worktree_cleanup" {
		session.BlockedStage = ""
		session.BlockedReason = state.BlockedReason{}
	}
	session.LastMaintenanceError = ""
	session.UpdatedAt = now
	return nil
}

func (a *App) stopAutomaticCleanupAfterLimit(ctx context.Context, session *state.Session) error {
	cleanupErr := session.CleanupError
	session.BlockedStage = "automatic_worktree_cleanup"
	session.BlockedReason = state.BlockedReason{
		Kind:      "dirty_worktree",
		Operation: "git worktree remove",
		Summary:   fmt.Sprintf("automatic worktree cleanup failed after %d attempts", session.CleanupAttempts),
		Detail:    cleanupErr,
	}
	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Manual Git Repair Required",
		Emoji:      "🛠️",
		Percent:    100,
		ETAMinutes: 5,
		Items: []string{
			fmt.Sprintf("Automatic cleanup for issue #%d on branch `%s` failed after %d attempts. Worktree: `%s`.", session.IssueNumber, session.Branch, session.CleanupAttempts, session.WorktreePath),
			fmt.Sprintf("Git error:\n```text\n%s\n```", cleanupErr),
			manualCleanupInstructions(*session),
		},
		Tagline: "Automatic retries stopped; the evidence remains.",
	})
	if err := a.commentBlockedIssue(ctx, session, body, "automatic_cleanup_limit"); err != nil {
		return err
	}

	now := a.clock().Format(time.RFC3339)
	previousStatus := session.Status
	session.Status = state.SessionStatusClosed
	session.MonitoringStoppedAt = now
	session.ProcessID = 0
	session.LastHeartbeatAt = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.LastMaintenanceError = ""
	session.LastError = session.BlockedReason.Summary
	a.emitSessionTransition(previousStatus, *session, "automatic_cleanup_limit")
	a.logger.Error("automatic cleanup retry limit reached", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "worktree", session.WorktreePath, "attempts", session.CleanupAttempts, "err", cleanupErr)
	a.syncSessionIssueLabelsBestEffort(ctx, session, nil, &ghcli.IssueDetails{}, nil)
	return nil
}

func (a *App) launchIssueSession(ctx context.Context, target state.WatchTarget, issue ghcli.Issue, session state.Session) {
	runCtx, cancel := context.WithCancel(ctx)
	key := sessionKey(session.Repo, session.IssueNumber)
	a.cancelMu.Lock()
	a.cancels[key] = cancel
	a.cancelMu.Unlock()

	a.sessionWG.Add(1)
	go func() {
		defer a.sessionWG.Done()
		defer a.clearSessionCancel(key)

		var result state.Session
		if session.SandboxMode && a.sandboxManager != nil {
			result = a.runSandboxSession(runCtx, target, issue, session)
		} else {
			result = issuerunner.RunIssueSession(runCtx, a.env, a.state, a.issueTrackerForTarget(target), target, issue, session)
		}

		a.recordIssueSessionResult(ctx, target, issue, result)
	}()
}

// errSessionResultStale marks a session result that must not be written
// because the stored session moved on (a newer run, or a cleanup).
var errSessionResultStale = errors.New("session result stale")

// sessionResultSupersedes reports whether result may replace existing, with
// the reason it may not when it may not.
func sessionResultSupersedes(existing state.Session, result state.Session) (string, bool) {
	if existing.StartedAt != "" && existing.StartedAt != result.StartedAt {
		return "superseded", false
	}
	if existing.LastCleanupSource != "" {
		return "cleaned_up", false
	}
	return "", true
}

// recordIssueSessionResult persists the outcome of an issue session as soon
// as it ends, in its own transaction, so it never waits on a scan that may be
// in the middle of GitHub calls. The GitHub side effects run outside the
// transaction; the write re-checks that nothing superseded the run meanwhile.
func (a *App) recordIssueSessionResult(ctx context.Context, target state.WatchTarget, issue ghcli.Issue, result state.Session) {
	previous, hadPrevious, err := a.state.GetSession(target.Repo, issue.Number)
	if err != nil {
		a.logger.Error("session result load failed", "repo", target.Repo, "issue", issue.Number, "err", err)
		return
	}
	if hadPrevious {
		if reason, ok := sessionResultSupersedes(previous, result); !ok {
			a.logIgnoredSessionResult(reason, target.Repo, issue.Number, result, previous)
			return
		}
	}
	if shouldCommentStartupFailure(result) {
		a.commentDispatchFailure(ctx, previous, &result, "issue_startup")
	}
	if hadPrevious {
		a.emitSessionTransition(previous.Status, result, "issue_execution")
	}
	var latest state.Session
	err = a.state.UpdateSession(target.Repo, issue.Number, func(existing *state.Session) error {
		latest = *existing
		if _, ok := sessionResultSupersedes(*existing, result); !ok {
			return errSessionResultStale
		}
		*existing = result
		return nil
	})
	switch {
	case errors.Is(err, state.ErrSessionNotFound):
		err = a.state.PutSession(result)
	case errors.Is(err, errSessionResultStale):
		reason, _ := sessionResultSupersedes(latest, result)
		a.logIgnoredSessionResult(reason, target.Repo, issue.Number, result, latest)
		return
	}
	if err != nil {
		a.logger.Error("session result save failed", "repo", target.Repo, "issue", issue.Number, "err", err)
		return
	}
	a.syncSessionIssueLabelsBestEffort(ctx, &result, nil, nil, nil)
	a.logger.Info("scan repo session finished", "repo", target.Repo, "issue", issue.Number, "status", result.Status)

	// Run deterministic package hardening on the worktree after a
	// successful session push, using the local diff rather than
	// querying GitHub for all open PRs.
	if result.Status == state.SessionStatusSuccess {
		a.runPostPushPackageHardening(ctx, result)
	}
}

func (a *App) logIgnoredSessionResult(reason string, repo string, issue int, result state.Session, existing state.Session) {
	switch reason {
	case "superseded":
		a.logger.Info("session result ignored for superseded run", "repo", repo, "issue", issue, "started_at", result.StartedAt, "latest_started_at", existing.StartedAt)
	default:
		a.logger.Info("session result ignored after cleanup", "repo", repo, "issue", issue, "source", existing.LastCleanupSource)
	}
}

func (a *App) launchPullRequestMaintenance(ctx context.Context, session state.Session, seededIssueDetails scanIssueDetailsCacheEntry) {
	a.sessionWG.Add(1)
	go func() {
		defer a.sessionWG.Done()

		issueCache := make(scanIssueDetailsCache)
		if seededIssueDetails.details != nil {
			issueCache[sessionKey(session.Repo, session.IssueNumber)] = seededIssueDetails
		}
		result := session
		pr, issueDetails, _ := a.runPullRequestMaintenance(ctx, &result, issueCache)

		cachedResult := []state.Session{result}
		a.persistScanIssueDetailsCache(cachedResult, issueCache)
		result = cachedResult[0]

		// One transaction decides whether the maintenance result still
		// applies and writes it; nothing else waits on a scan in progress.
		applied := false
		errStale := errors.New("maintenance result stale")
		saveErr := a.state.UpdateSession(session.Repo, session.IssueNumber, func(latest *state.Session) error {
			if !latest.PullRequestMaintenanceInFlight {
				return errStale
			}
			if latest.Status != state.SessionStatusSuccess || latest.CleanupCompletedAt != "" || latest.MonitoringStoppedAt != "" {
				latest.PullRequestMaintenanceInFlight = false
				latest.UpdatedAt = a.clock().Format(time.RFC3339)
				return nil
			}
			result.PullRequestMaintenanceInFlight = false
			result.NextCommentPollAt = latest.NextCommentPollAt
			*latest = result
			applied = true
			return nil
		})
		if errors.Is(saveErr, errStale) || errors.Is(saveErr, state.ErrSessionNotFound) {
			return
		}
		if saveErr != nil {
			a.logger.Error("pr maintenance result save failed", "repo", session.Repo, "issue", session.IssueNumber, "err", saveErr)
			return
		}
		if !applied {
			return
		}

		if issueDetails == nil {
			issueDetails = issueCache[sessionKey(result.Repo, result.IssueNumber)].details
		}
		a.syncSessionIssueLabelsBestEffort(ctx, &result, pr, issueDetails, issueCache)
	}()
}

func (a *App) runPullRequestMaintenance(ctx context.Context, session *state.Session, issueCache scanIssueDetailsCache) (*ghcli.PullRequest, *ghcli.IssueDetails, error) {
	sessionCtx := withSessionAccessLogContext(ctx, "maintenance", *session)
	prManager := a.prManagerForSession(*session)

	pr, err := prManager.FindPullRequestForBranch(sessionCtx, session.Repo, pullRequestHeadSelector(*session))
	if err != nil {
		session.LastMaintenanceError = err.Error()
		session.UpdatedAt = a.clock().Format(time.RFC3339)
		a.logger.Error("pr lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		return nil, nil, err
	}
	if pr == nil {
		return nil, nil, nil
	}

	updatePullRequestTrackingFromLookup(session, *pr)
	a.ensurePullRequestIssueLink(sessionCtx, session, *pr)
	if pr.MergedAt == nil {
		if pr.State != "OPEN" {
			if err := a.cleanupSessionArtifacts(sessionCtx, session, "pull_request_closed"); err != nil {
				a.logger.Error("cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch, "worktree", session.WorktreePath, "state", pr.State, "err", err)
				return pr, nil, err
			}
			a.logger.Info("cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch, "worktree", session.WorktreePath, "state", pr.State)
			return pr, nil, nil
		}

		detailedPR, issueDetails, err := a.maintainOpenPullRequest(sessionCtx, session, *pr, issueCache)
		if err != nil {
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			a.logger.Error("pr maintenance failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch, "err", err)
			if !errors.Is(err, environment.ErrGitHubDeferred) && shouldCommentMaintenanceFailure(*session, err) {
				blocked := classifyBlockedReason("pr_maintenance", "git fetch origin main", err)
				previousStatus := session.Status
				markSessionBlocked(session, "pr_maintenance", blocked, a.clock())
				a.emitSessionTransition(previousStatus, *session, "pr_maintenance")
				body := ghcli.FormatProgressComment(ghcli.ProgressComment{
					Stage:      "Blocked",
					Emoji:      "🧱",
					Percent:    85,
					ETAMinutes: 15,
					Items: []string{
						maintenanceBlockedMessage(blocked, pr.Number, session.Branch),
						blocking.CauseLine(blocked),
						fmt.Sprintf("Next step: fix the blocker, then run `%s` or request resume from GitHub.", session.ResumeHint),
					},
					Tagline: "Difficulties strengthen the mind, as labor does the body.",
				})
				if commentErr := a.commentBlockedIssue(sessionCtx, session, body, "pr_maintenance"); commentErr != nil {
					a.logger.Error("pr maintenance failure comment failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", commentErr)
				}
				session.LastMaintenanceError = err.Error()
			}
			return pr, nil, err
		}
		return detailedPR, issueDetails, nil
	}

	session.PullRequestMergedAt = pr.MergedAt.UTC().Format(time.RFC3339)
	if err := a.cleanupSessionArtifacts(sessionCtx, session, "pull_request_merged"); err != nil {
		a.logger.Error("cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", session.PullRequestNumber, "branch", session.Branch, "worktree", session.WorktreePath, "merged_at", session.PullRequestMergedAt, "err", err)
		return pr, nil, err
	}

	a.logger.Info("cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "pr", session.PullRequestNumber, "branch", session.Branch, "worktree", session.WorktreePath, "source", "pull_request_merged", "merged_at", session.PullRequestMergedAt)
	return pr, nil, nil
}

func (a *App) waitForSessions() {
	a.sessionWG.Wait()
}

func (a *App) maintainOpenPullRequest(ctx context.Context, session *state.Session, pr ghcli.PullRequest, issueCache scanIssueDetailsCache) (*ghcli.PullRequest, *ghcli.IssueDetails, error) {
	ctx = withSessionAccessLogContext(ctx, "maintenance", *session)
	previousMaintenanceError := session.LastMaintenanceError
	session.LastMaintenanceError = ""
	fallbackTarget := a.fallbackWatchTargetForSession(*session)
	baseBranch := strings.TrimSpace(pr.BaseRefName)
	if baseBranch == "" {
		baseBranch = effectiveSessionBaseBranch(*session, fallbackTarget)
	}
	if baseBranch == "" {
		return nil, nil, errors.New("pull request base branch is unavailable")
	}
	session.PullRequestBaseBranch = baseBranch

	if _, err := a.env.Runner.Run(ctx, session.WorktreePath, "git", "fetch", "origin", baseBranch); err != nil {
		return nil, nil, err
	}

	statusOutput, err := a.env.Runner.Run(ctx, session.WorktreePath, "git", "status", "--porcelain")
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(statusOutput) != "" {
		return nil, nil, errors.New("worktree is not clean before PR maintenance")
	}

	details, err := a.prManager.GetPullRequestDetails(ctx, session.Repo, pr.Number)
	if err != nil {
		return nil, nil, err
	}
	var issueDetails *ghcli.IssueDetails
	loadIssueDetails := func() (*ghcli.IssueDetails, error) {
		if issueDetails != nil {
			return issueDetails, nil
		}
		loaded, err := a.loadIssueDetailsForScan(ctx, issueCache, session.Repo, session.IssueNumber)
		if err != nil {
			return nil, err
		}
		issueDetails = loaded
		return issueDetails, nil
	}
	previousFingerprint := strings.TrimSpace(session.PullRequestStatusFingerprint)
	currentFingerprint := updatePullRequestMaintenanceSnapshot(session, *details)
	if pullRequestNeedsConflictResolution(*details) {
		if shouldSkipConflictResolutionDispatch(pr.Number, previousMaintenanceError, previousFingerprint, currentFingerprint) {
			now := a.clock().Format(time.RFC3339)
			session.LastMaintainedAt = now
			session.UpdatedAt = now
			session.LastMaintenanceError = previousMaintenanceError
			return details, issueDetails, nil
		}
		loadedIssueDetails, err := loadIssueDetails()
		if err != nil {
			return nil, issueDetails, err
		}
		return details, issueDetails, a.dispatchConflictResolution(ctx, session, *details, loadedIssueDetails)
	}

	baseRef := "origin/" + baseBranch
	rebaseOutput, err := a.env.Runner.Run(ctx, session.WorktreePath, "git", "rebase", baseRef)
	rebased := rebaseChangedHistory(rebaseOutput)
	if err != nil {
		if !isRebaseConflict(rebaseOutput, err) {
			return nil, issueDetails, err
		}
		details.MergeStateStatus = fallbackText(details.MergeStateStatus, "DIRTY")
		details.Mergeable = fallbackText(details.Mergeable, "CONFLICTING")
		currentFingerprint = updatePullRequestMaintenanceSnapshot(session, *details)
		if shouldSkipConflictResolutionDispatch(pr.Number, previousMaintenanceError, previousFingerprint, currentFingerprint) {
			now := a.clock().Format(time.RFC3339)
			session.LastMaintainedAt = now
			session.UpdatedAt = now
			session.LastMaintenanceError = previousMaintenanceError
			return details, issueDetails, nil
		}
		loadedIssueDetails, err := loadIssueDetails()
		if err != nil {
			return nil, issueDetails, err
		}
		return details, issueDetails, a.dispatchConflictResolution(ctx, session, *details, loadedIssueDetails)
	}

	session.LastMaintainedAt = a.clock().Format(time.RFC3339)
	session.UpdatedAt = session.LastMaintainedAt
	if !rebased {
		return details, issueDetails, a.maintainPullRequestChecks(ctx, session, *details, issueDetails, issueCache)
	}

	if _, err := a.env.Runner.Run(ctx, session.WorktreePath, "go", "test", "./..."); err != nil {
		return nil, issueDetails, err
	}
	if _, err := a.env.Runner.Run(ctx, session.WorktreePath, "git", "push", "--force-with-lease", "origin", "HEAD:"+session.Branch); err != nil {
		return nil, issueDetails, err
	}

	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Validation Passed",
		Emoji:      "✅",
		Percent:    90,
		ETAMinutes: 5,
		Items: []string{
			fmt.Sprintf("Rebased PR #%d onto the latest `origin/%s`.", pr.Number, baseBranch),
			"Reran `go test ./...` after the rebase.",
			fmt.Sprintf("Pushed the updated branch `%s`.", session.Branch),
		},
		Tagline: "Success is where preparation and opportunity meet.",
	})
	return details, issueDetails, a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "validation", "pr_maintenance")
}

func (a *App) dispatchConflictResolution(ctx context.Context, session *state.Session, pr ghcli.PullRequest, issueDetails *ghcli.IssueDetails) error {
	if issueDetails == nil {
		var err error
		issueDetails, err = a.issueTrackerForSession(*session).GetWorkItemDetails(ctx, a.issueProjectForSession(*session), session.IssueNumber)
		if err != nil {
			return err
		}
	}
	session.IssueBody = strings.TrimSpace(issueDetails.Body)
	if strings.TrimSpace(issueDetails.Title) != "" {
		session.IssueTitle = issueDetails.Title
	}
	if strings.TrimSpace(issueDetails.URL) != "" {
		session.IssueURL = issueDetails.URL
	}

	baseBranch := pullRequestBaseBranch(*session)
	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Conflict Resolution Started",
		Emoji:      "⚔️",
		Percent:    78,
		ETAMinutes: 12,
		Items: []string{
			fmt.Sprintf("Vigilante routed PR #%d into the dedicated conflict-resolution workflow.", pr.Number),
			fmt.Sprintf("GitHub state: mergeable=%s, mergeStateStatus=%s. Base branch: `origin/%s`.", fallbackText(pr.Mergeable, "UNKNOWN"), fallbackText(pr.MergeStateStatus, "UNKNOWN"), baseBranch),
			"Next step: resolve the rebase commit by commit while preserving the original issue specification and branch intent.",
		},
		Tagline: "Keep the spec intact while the history moves.",
	})
	if commentErr := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "progress", "conflict_resolution"); commentErr != nil {
		a.logger.Error("pr conflict comment failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", commentErr)
	}

	target := watchTargetForSession(*session, a.fallbackWatchTargetForSession(*session))
	if err := a.prepareSessionAgentProfile(ctx, target, session); err != nil {
		return err
	}
	if conflictErr := issuerunner.RunConflictResolutionSession(ctx, a.env, a.state, a.issueTrackerForTarget(target), target, *session, pr); conflictErr != nil {
		return conflictErr
	}

	now := a.clock().Format(time.RFC3339)
	session.LastMaintainedAt = now
	session.UpdatedAt = now
	session.LastMaintenanceError = fmt.Sprintf("conflict resolution dispatched for PR #%d; waiting for updated branch state", pr.Number)
	return nil
}

func (a *App) maintainPullRequestChecks(ctx context.Context, session *state.Session, pr ghcli.PullRequest, issueDetails *ghcli.IssueDetails, issueCache scanIssueDetailsCache) error {
	updatePullRequestMaintenanceSnapshot(session, pr)
	if err := a.handleFailingPullRequestChecks(ctx, session, pr); err != nil {
		return err
	}
	if requiredChecksState(pr.StatusCheckRollup) == "failing" {
		return nil
	}
	if requiredChecksState(pr.StatusCheckRollup) == "passing" {
		if err := a.tryCreateUpstreamPR(ctx, session, pr); err != nil {
			a.logger.Error("upstream PR creation failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", err)
			session.UpstreamPRError = err.Error()
		}
	}
	return a.tryAutoSquashMerge(ctx, session, pr, issueDetails, issueCache)
}

// tryCreateUpstreamPR creates a pull request against the parent repository
// when a fork-mode session has all required checks passing.  It is a no-op
// for non-fork sessions or when the upstream PR already exists.
func (a *App) tryCreateUpstreamPR(ctx context.Context, session *state.Session, pr ghcli.PullRequest) error {
	if !session.ForkMode {
		return nil
	}
	upstreamRepo := strings.TrimSpace(session.UpstreamRepo)
	if upstreamRepo == "" {
		return nil
	}
	if session.UpstreamPRNumber > 0 {
		return nil
	}

	headSelector := pullRequestHeadSelector(*session)
	if headSelector == "" {
		return fmt.Errorf("cannot determine head selector for upstream PR")
	}

	// Prevent duplicate: check if an upstream PR already exists for this head.
	existingPR, err := a.prManager.FindPullRequestForBranch(ctx, upstreamRepo, headSelector)
	if err != nil {
		return fmt.Errorf("check existing upstream PR: %w", err)
	}
	if existingPR != nil {
		session.UpstreamPRNumber = existingPR.Number
		session.UpstreamPRURL = strings.TrimSpace(existingPR.URL)
		session.UpstreamPRError = ""
		a.logger.Info("upstream PR already exists", "repo", upstreamRepo, "pr", existingPR.Number, "url", existingPR.URL)
		return nil
	}

	// Create the upstream PR using the fork branch as the head.
	baseBranch := pullRequestBaseBranch(*session)
	if baseBranch == "" {
		baseBranch = "main"
	}
	title := strings.TrimSpace(pr.Title)
	if title == "" {
		title = fmt.Sprintf("PR #%d from fork", pr.Number)
	}
	body := strings.TrimSpace(pr.Body)
	if body == "" {
		body = fmt.Sprintf("Automated upstream PR from fork PR %s#%d.", session.Repo, pr.Number)
	}

	output, err := a.env.Runner.Run(ctx, "", "gh", "pr", "create",
		"--repo", upstreamRepo,
		"--head", headSelector,
		"--base", baseBranch,
		"--title", title,
		"--body", body,
	)
	if err != nil {
		return fmt.Errorf("create upstream PR: %w", err)
	}

	// Parse the PR URL from the output to extract the number.
	prURL := strings.TrimSpace(output)
	session.UpstreamPRURL = prURL
	session.UpstreamPRError = ""

	// Try to find the created PR to get the number.
	upstreamPR, findErr := a.prManager.FindPullRequestForBranch(ctx, upstreamRepo, headSelector)
	if findErr == nil && upstreamPR != nil {
		session.UpstreamPRNumber = upstreamPR.Number
		session.UpstreamPRURL = strings.TrimSpace(upstreamPR.URL)
	}

	a.logger.Info("upstream PR created", "repo", upstreamRepo, "issue", session.IssueNumber, "url", prURL)

	commentBody := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Upstream PR Created",
		Emoji:      "🚀",
		Percent:    95,
		ETAMinutes: 3,
		Items: []string{
			fmt.Sprintf("Fork PR #%d passed all required checks.", pr.Number),
			fmt.Sprintf("Opened upstream PR against `%s`: %s", upstreamRepo, prURL),
			"Waiting for upstream review and merge.",
		},
		Tagline: "From fork to upstream — the contribution circle is complete.",
	})
	if commentErr := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, commentBody, "progress", "upstream_pr"); commentErr != nil {
		a.logger.Error("upstream PR comment failed", "repo", session.Repo, "issue", session.IssueNumber, "err", commentErr)
	}
	return nil
}

func (a *App) tryAutoSquashMerge(ctx context.Context, session *state.Session, pr ghcli.PullRequest, issueDetails *ghcli.IssueDetails, issueCache scanIssueDetailsCache) error {
	checkState := requiredChecksState(pr.StatusCheckRollup)
	enabled, err := a.automergeEnabled(ctx, session, pr, issueDetails, issueCache)
	if err != nil {
		return err
	}
	if !enabled {
		if checkState == "pending" {
			session.LastMaintenanceError = fmt.Sprintf("pr maintenance waiting for required checks on PR #%d", pr.Number)
		} else if checkState == "passing" {
			session.LastCIRemediationFingerprint = ""
			session.LastCIRemediationAttemptedAt = ""
			session.CIRemediationAttempts = nil
		}
		return nil
	}

	waitReason := automergeWaitReason(pr)
	if waitReason != "" {
		session.LastMaintenanceError = waitReason
		a.logger.Info("automerge waiting", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch, "reason", waitReason)
		return nil
	}

	if reason := a.iterationBlocksAutomerge(ctx, session); reason != "" {
		session.LastMaintenanceError = reason
		a.logger.Info("automerge waiting", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch, "reason", reason)
		return nil
	}

	if err := a.prManager.MergePullRequest(ctx, session.Repo, pr.Number); err != nil {
		return fmt.Errorf("squash automerge pr #%d: %w", pr.Number, err)
	}

	a.logger.Info("automerge merged", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "branch", session.Branch)
	return nil
}

func (a *App) automergeEnabled(ctx context.Context, session *state.Session, pr ghcli.PullRequest, issue *ghcli.IssueDetails, issueCache scanIssueDetailsCache) (bool, error) {
	if ghcli.HasAnyLabel(pr.Labels, automergeLabels...) {
		return true, nil
	}
	if strings.TrimSpace(session.Repo) == "" || session.IssueNumber <= 0 {
		return false, nil
	}

	if issue == nil {
		var err error
		issue, err = a.loadIssueDetailsForScan(ctx, issueCache, session.Repo, session.IssueNumber)
		if err != nil {
			if ghcli.IsIssueUnavailableError(err) {
				a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
				return false, nil
			}
			a.logger.Error("issue automerge label lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", err)
			return false, nil
		}
	}
	return ghcli.HasAnyLabel(issue.Labels, automergeLabels...), nil
}

// iterationBlocksAutomerge returns a non-empty wait reason when a pending or
// active iteration should prevent the PR from being automerged.  It checks
// two conditions:
//  1. The session has IterationInProgress set (belt-and-suspenders).
//  2. There is an unclaimed iteration comment on the issue that has not yet
//     been processed by processGitHubIterationRequestsForTarget.
func (a *App) iterationBlocksAutomerge(ctx context.Context, session *state.Session) string {
	if session.IterationInProgress {
		return fmt.Sprintf("automerge blocked: iteration is in progress for issue #%d", session.IssueNumber)
	}
	// With comment commands disabled no iteration comment is ever claimed, so
	// checking for one would only block automerge on a stale request.
	if !commentCommandsEnabled || session.IssueNumber <= 0 || strings.TrimSpace(session.Repo) == "" {
		return ""
	}
	comments, err := a.issueTrackerForSession(*session).ListWorkItemCommentsForPolling(ctx, a.issueProjectForSession(*session), session.IssueNumber, "automerge_iteration_check", a.logger)
	if err != nil {
		a.logger.Error("automerge iteration comment check failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
		return fmt.Sprintf("automerge blocked: unable to verify pending iterations for issue #%d", session.IssueNumber)
	}
	pending := ghcli.FindIterationComment(comments, session.LastIterationCommentID, session.LastIterationCommentAt)
	if pending != nil {
		return fmt.Sprintf("automerge blocked: pending iteration comment (ID %d) on issue #%d", pending.ID, session.IssueNumber)
	}
	return ""
}

func shouldDelaySuccessfulSessionPoll(session state.Session, now time.Time) bool {
	if session.PullRequestNumber <= 0 {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(session.PullRequestState)) {
	case "CLOSED", "MERGED":
		return false
	}
	if strings.TrimSpace(session.LastMaintainedAt) == "" {
		return false
	}
	lastMaintainedAt, err := time.Parse(time.RFC3339, session.LastMaintainedAt)
	if err != nil {
		return false
	}
	return now.Sub(lastMaintainedAt) < defaultSuccessfulSessionPollInterval
}

func (a *App) stopMonitoringUnavailableIssueSession(ctx context.Context, session *state.Session, source string, issueErr error) {
	now := a.clock().Format(time.RFC3339)
	previousStatus := session.Status
	if session.Status != state.SessionStatusRunning && session.Status != state.SessionStatusResuming {
		if session.Status != state.SessionStatusClosed {
			a.closeIssueSession(ctx, session, nil, nil)
		}
	} else if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, []string{session.Branch}); err != nil {
		session.CleanupError = err.Error()
		a.logger.Error("issue unavailable cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "source", source, "err", err)
	} else {
		session.CleanupCompletedAt = now
		session.CleanupError = ""
	}
	session.Status = state.SessionStatusClosed
	session.MonitoringStoppedAt = now
	session.ProcessID = 0
	session.LastHeartbeatAt = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.LastMaintenanceError = ""
	session.LastError = fmt.Sprintf("issue is no longer available on GitHub; monitoring stopped: %s", summarizeMaintenanceError(issueErr))
	a.emitSessionTransition(previousStatus, *session, source)
	a.logger.Info("issue monitoring stopped", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "source", source, "err", issueErr)
}

func (a *App) handleFailingPullRequestChecks(ctx context.Context, session *state.Session, pr ghcli.PullRequest) error {
	checkState := requiredChecksState(pr.StatusCheckRollup)
	switch checkState {
	case "pending":
		if !ghcli.HasAnyLabel(pr.Labels, "automerge") {
			session.LastMaintenanceError = fmt.Sprintf("pr maintenance waiting for required checks on PR #%d", pr.Number)
		}
		return nil
	case "passing":
		session.LastCIRemediationFingerprint = ""
		session.LastCIRemediationAttemptedAt = ""
		session.CIRemediationAttempts = nil
		return nil
	}

	failingChecks := failingStatusChecks(pr.StatusCheckRollup)
	if len(failingChecks) == 0 {
		return nil
	}
	fingerprint := ciFailureFingerprint(pr.Number, pr.HeadRefOID, failingChecks)
	if fingerprint == session.LastCIRemediationFingerprint {
		if ciRemediationMadeNoProgress(*session, a.clock()) {
			blocked := state.BlockedReason{
				Kind:      "unknown_operator_action_required",
				Operation: "ci remediation",
				Summary:   fmt.Sprintf("CI remediation for PR #%d produced no new check observation within %s", pr.Number, ciRemediationNoProgressTimeout),
				Detail:    formatCIRemediationHistory(session.CIRemediationAttempts, failingChecks),
			}
			markSessionBlocked(session, "ci_remediation", blocked, a.clock())
			session.LastMaintenanceError = blocked.Summary
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "CI Needs Manual Review",
				Emoji:      "🧱",
				Percent:    94,
				ETAMinutes: 10,
				Items: []string{
					fmt.Sprintf("PR #%d did not produce a new head or check run within %s of remediation.", pr.Number, ciRemediationNoProgressTimeout),
					fmt.Sprintf("Unchanged observation %s; failing checks: %s", ciObservationLabel(pr.HeadRefOID), formatFailingChecksSummary(failingChecks)),
					fmt.Sprintf("Next step: inspect the branch `%s`, then run `%s` or request resume from GitHub.", session.Branch, session.ResumeHint),
				},
				Tagline: "No-progress loops need a human checkpoint.",
			})
			a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, body, "ci remediation no progress")
			return nil
		}
		session.LastMaintenanceError = fmt.Sprintf("ci remediation already dispatched for PR #%d observation %s; waiting for updated checks", pr.Number, ciObservationLabel(pr.HeadRefOID))
		return nil
	}
	if len(session.CIRemediationAttempts) >= maxConsecutiveCIRemediationAttempts {
		blocked := state.BlockedReason{
			Kind:      "unknown_operator_action_required",
			Operation: "ci remediation",
			Summary:   fmt.Sprintf("CI remediation stopped after %d consecutive attempts for PR #%d", len(session.CIRemediationAttempts), pr.Number),
			Detail:    formatCIRemediationHistory(session.CIRemediationAttempts, failingChecks),
		}
		markSessionBlocked(session, "ci_remediation", blocked, a.clock())
		session.LastMaintenanceError = blocked.Summary
		body := ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "CI Needs Manual Review",
			Emoji:      "🧱",
			Percent:    94,
			ETAMinutes: 10,
			Items: []string{
				fmt.Sprintf("PR #%d exhausted %d consecutive CI remediation attempts.", pr.Number, len(session.CIRemediationAttempts)),
				fmt.Sprintf("Current observation %s; failing checks: %s", ciObservationLabel(pr.HeadRefOID), formatFailingChecksSummary(failingChecks)),
				fmt.Sprintf("Next step: inspect the branch `%s`, apply a manual fix, then run `%s` or request resume from GitHub.", session.Branch, session.ResumeHint),
			},
			Tagline: "Bound the loop, preserve the evidence.",
		})
		a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, body, "ci remediation blocked")
		return nil
	}

	startBody := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "CI Remediation Started",
		Emoji:      "🛠️",
		Percent:    80,
		ETAMinutes: 12,
		Items: []string{
			fmt.Sprintf("Vigilante detected failing required checks on PR #%d and is launching a focused remediation pass.", pr.Number),
			fmt.Sprintf("Failing checks: %s", formatFailingChecksSummary(failingChecks)),
			"Next step: investigate the failure, apply the smallest fix that restores CI, and push to the existing PR branch.",
		},
		Tagline: "Tight loop, targeted repair.",
	})
	a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, startBody, "ci remediation start")

	target := watchTargetForSession(*session, a.fallbackWatchTargetForSession(*session))
	attemptedAt := a.clock().Format(time.RFC3339)
	session.LastCIRemediationFingerprint = fingerprint
	session.LastCIRemediationAttemptedAt = attemptedAt
	session.CIRemediationAttempts = append(session.CIRemediationAttempts, state.CIAttempt{
		Observation: fingerprint,
		HeadSHA:     strings.TrimSpace(pr.HeadRefOID),
		Checks:      formatFailingChecksSummary(failingChecks),
		AttemptedAt: attemptedAt,
	})
	if err := a.prepareSessionAgentProfile(ctx, target, session); err != nil {
		return err
	}
	if err := issuerunner.RunCIRemediationSession(ctx, a.env, a.state, a.issueTrackerForTarget(target), target, *session, pr, failingChecks); err != nil {
		blocked := classifyBlockedReason("ci_remediation", "coding agent remediation", err)
		markSessionBlocked(session, "ci_remediation", blocked, a.clock())
		session.LastMaintenanceError = err.Error()
		return nil
	}

	session.LastMaintenanceError = fmt.Sprintf("ci remediation attempt %d dispatched for PR #%d observation %s; waiting for updated checks", len(session.CIRemediationAttempts), pr.Number, ciObservationLabel(pr.HeadRefOID))
	return nil
}

func (a *App) listBlockedSessions() error {
	sessions, err := a.state.ListSessions()
	if err != nil {
		return err
	}
	count := 0
	for _, session := range sessions {
		if session.Status != state.SessionStatusBlocked {
			continue
		}
		count++
		fmt.Fprintf(a.stdout, "%s issue #%d  %s\n", session.Repo, session.IssueNumber, blockedStateLabel(session))
		fmt.Fprintf(a.stdout, "  cause: %s\n", fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"))
		if session.BlockedReason.Summary != "" {
			fmt.Fprintf(a.stdout, "  summary: %s\n", session.BlockedReason.Summary)
		}
		if session.BlockedReason.Operation != "" {
			fmt.Fprintf(a.stdout, "  failed op: %s\n", session.BlockedReason.Operation)
		}
		if session.BlockedAt != "" {
			fmt.Fprintf(a.stdout, "  blocked at: %s\n", session.BlockedAt)
		}
		if session.ResumeHint != "" {
			fmt.Fprintf(a.stdout, "  resume: %s\n", session.ResumeHint)
		}
		fmt.Fprintln(a.stdout, `  github resume: comment "@vigilanteai resume" or add label "resume"`)
	}
	if count == 0 {
		fmt.Fprintln(a.stdout, "no blocked sessions")
	}
	return nil
}

func (a *App) listRunningSessions() error {
	sessions, err := a.state.ListSessions()
	if err != nil {
		return err
	}
	count := 0
	for _, session := range sessions {
		if session.Status != state.SessionStatusRunning {
			continue
		}
		count++
		fmt.Fprintf(a.stdout, "%s issue #%d  running\n", session.Repo, session.IssueNumber)
		fmt.Fprintf(a.stdout, "  branch: %s\n", session.Branch)
		fmt.Fprintf(a.stdout, "  worktree: %s\n", session.WorktreePath)
		if lease := session.WorktreeLease; lease != nil {
			fmt.Fprintf(a.stdout, "  worktree lease: %s %s (holder %s)\n", lease.Backend, lease.ID, lease.Holder)
		}
		if session.StartedAt != "" {
			fmt.Fprintf(a.stdout, "  started at: %s\n", session.StartedAt)
		}
	}
	if count == 0 {
		fmt.Fprintln(a.stdout, "no running sessions")
	}
	return nil
}

// collectSessionComments fetches issue comments and, when the session has an
// associated open PR, also fetches PR timeline comments and PR review comments.
// All surfaces are merged and deduplicated by comment ID so that the same
// command is never processed twice regardless of where it was posted.
func (a *App) collectSessionComments(ctx context.Context, session state.Session, purpose string) (result []ghcli.IssueComment, pollErr error) {
	if !commentCommandsEnabled {
		return nil, nil
	}
	ctx = withSessionAccessLogContext(ctx, "", session)
	if !commentPollDue(ctx, session) {
		return nil, nil
	}
	complete := true
	defer func() {
		if pollErr == nil && complete {
			if schedule, ok := ctx.Value(pollingContextKey{}).(*pollingSchedule); ok {
				schedule.mu.Lock()
				schedule.completed[sessionKey(session.Repo, session.IssueNumber)] = true
				schedule.mu.Unlock()
			}
		}
	}()

	if comments, covered := sweptSessionComments(ctx, session); covered {
		// The repository sweep already read every surface for this scan.
		return comments, nil
	}

	issueTracker := a.issueTrackerForSession(session)
	project := a.issueProjectForSession(session)

	issueComments, err := issueTracker.ListWorkItemCommentsForPolling(ctx, project, session.IssueNumber, purpose, a.logger)
	if err != nil {
		return nil, err
	}

	if session.PullRequestNumber == 0 || session.PullRequestState != "OPEN" {
		return issueComments, nil
	}

	prMgr := a.prManagerForSession(session)

	prComments, err := prMgr.ListPullRequestCommentsForPolling(ctx, session.Repo, session.PullRequestNumber, purpose+"_pr", a.logger)
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("pr comment poll failed, continuing with issue comments only", "repo", session.Repo, "pr", session.PullRequestNumber, "purpose", purpose, "err", err)
		}
		complete = false
		if errors.Is(err, environment.ErrGitHubDeferred) {
			return nil, err
		}
		return issueComments, nil
	}

	reviewComments, err := prMgr.ListPullRequestReviewCommentsForPolling(ctx, session.Repo, session.PullRequestNumber, purpose+"_pr_review", a.logger)
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("pr review comment poll failed, continuing with issue+pr comments", "repo", session.Repo, "pr", session.PullRequestNumber, "purpose", purpose, "err", err)
		}
		complete = false
		if errors.Is(err, environment.ErrGitHubDeferred) {
			return nil, err
		}
		return ghcli.MergeCommentSurfaces(issueComments, prComments), nil
	}

	return ghcli.MergeCommentSurfaces(issueComments, prComments, reviewComments), nil
}

func (a *App) processGitHubCleanupRequests(ctx context.Context, sessions []state.Session) ([]state.Session, error) {
	for i := range sessions {
		session := &sessions[i]
		if !commentPollDue(ctx, *session) {
			continue
		}
		if session.Status == state.SessionStatusClosed {
			continue
		}

		comments, err := a.collectSessionComments(ctx, *session, "cleanup")
		if err != nil {
			a.logger.Error("cleanup comment lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			continue
		}
		comment := ghcli.FindCleanupComment(comments, session.LastCleanupCommentID)
		if comment == nil {
			continue
		}
		if err := a.issueTrackerForSession(*session).AddCommentReaction(ctx, a.issueProjectForSession(*session), comment.ID, "+1"); err != nil {
			a.logger.Error("cleanup reaction failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			continue
		}
		session.LastCleanupCommentID = comment.ID
		session.LastCleanupCommentAt = comment.CreatedAt.UTC().Format(time.RFC3339)

		if session.Status != state.SessionStatusRunning {
			session.LastCleanupSource = "comment"
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "Cleanup Checked",
				Emoji:      "🧭",
				Percent:    100,
				ETAMinutes: 1,
				Items: []string{
					"Received `@vigilanteai cleanup` for this issue.",
					"No running Vigilante session matched the request, so there was nothing active to clean up.",
					"Next step: run `vigilante list --running` locally if dispatch still looks blocked.",
				},
				Tagline: "Trust, but verify.",
			})
			if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "cleanup", "github_comment"); err != nil {
				a.logger.Error("cleanup no-op comment failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
				session.LastError = err.Error()
				session.UpdatedAt = a.clock().Format(time.RFC3339)
			}
			continue
		}

		cleanupErr := a.cleanupRunningSession(ctx, session, "comment")
		body := cleanupResultComment(*session, cleanupErr)
		if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "cleanup", "github_comment"); err != nil {
			a.logger.Error("cleanup result comment failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
		}
		a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
	}
	return sessions, nil
}

func (a *App) processGitHubRecreateRequests(ctx context.Context, sessions []state.Session) ([]state.Session, error) {
	for i := range sessions {
		session := &sessions[i]
		if !commentPollDue(ctx, *session) {
			continue
		}
		if session.Status == state.SessionStatusClosed {
			continue
		}

		comments, err := a.collectSessionComments(ctx, *session, "recreate")
		if err != nil {
			a.logger.Error("recreate comment lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			continue
		}
		comment := ghcli.FindRecreateComment(comments, session.LastRecreateCommentID)
		if comment == nil {
			continue
		}
		if err := a.issueTrackerForSession(*session).AddCommentReaction(ctx, a.issueProjectForSession(*session), comment.ID, "eyes"); err != nil {
			a.logger.Error("recreate reaction failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			continue
		}
		session.LastRecreateCommentID = comment.ID
		session.LastRecreateCommentAt = comment.CreatedAt.UTC().Format(time.RFC3339)

		// Unlock the session mutex before calling RecreateSession, which acquires it.
		// Instead, perform the recreate inline to avoid deadlock.
		repo := session.Repo
		issueNumber := session.IssueNumber

		// Use a goroutine-free approach: call the core logic directly.
		recreateErr := a.recreateSessionInline(ctx, session, sessions, "comment")

		if recreateErr != nil {
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "Recreate Failed",
				Emoji:      "❌",
				Percent:    100,
				ETAMinutes: 1,
				Items: []string{
					"Received `@vigilanteai recreate` for this issue.",
					fmt.Sprintf("Error: %s.", recreateErr),
					"The issue was not recreated. Please check the error and try again.",
				},
				Tagline: "Better luck next time.",
			})
			if err := a.commentOnIssue(ctx, repo, issueNumber, body, "recreate", "github_comment"); err != nil {
				a.logger.Error("recreate failure comment failed", "repo", repo, "issue", issueNumber, "err", err)
			}
		}
	}
	return sessions, nil
}

func (a *App) recreateSessionInline(ctx context.Context, session *state.Session, sessions []state.Session, source string) error {
	repoSlug := session.Repo
	issue := session.IssueNumber
	target := a.fallbackWatchTargetForSession(*session)

	details, err := a.issueTrackerForTarget(target).GetWorkItemDetails(ctx, a.issueProjectForTarget(target), issue)
	if err != nil {
		return fmt.Errorf("get issue details: %w", err)
	}

	var labelNames []string
	for _, label := range details.Labels {
		if strings.HasPrefix(label.Name, "vigilante:") {
			continue
		}
		labelNames = append(labelNames, label.Name)
	}
	var assigneeLogins []string
	for _, assignee := range details.Assignees {
		assigneeLogins = append(assigneeLogins, assignee.Login)
	}

	newBody := details.Body + fmt.Sprintf("\n\n---\n_Recreated from #%d by Vigilante._", issue)
	created, err := a.issueTrackerForTarget(target).CreateWorkItem(ctx, a.issueProjectForTarget(target), details.Title, newBody, labelNames, assigneeLogins)
	if err != nil {
		return fmt.Errorf("create replacement issue: %w", err)
	}

	crossLinkBody := fmt.Sprintf("## ♻️ Issue Recreated\n\nThis issue has been recreated as #%d.\n\nThe original issue is being closed as `not planned` and stale artifacts are being cleaned up.\n\nSource: `%s`.", created.Number, source)
	a.commentOnIssueBestEffort(ctx, repoSlug, issue, crossLinkBody, "recreate cross-link")

	if err := a.issueTrackerForTarget(target).CloseWorkItem(ctx, a.issueProjectForTarget(target), issue); err != nil {
		return fmt.Errorf("close original issue: %w", err)
	}

	a.cancelRunningSession(session.Repo, session.IssueNumber)

	var cleanupErrors []string

	if session.PullRequestNumber > 0 {
		if err := a.prManager.ClosePullRequest(ctx, repoSlug, session.PullRequestNumber); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Sprintf("close PR #%d: %s", session.PullRequestNumber, err))
		}
	}

	if session.Branch != "" {
		if err := a.prManager.DeleteRemoteBranch(ctx, session.RepoPath, effectivePushRemoteForSession(*session), session.Branch); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Sprintf("delete remote branch %s: %s", session.Branch, err))
		}
	}

	branches := worktree.IssueBranchCandidates(session.IssueNumber, session.IssueTitle)
	if session.Branch != "" && !containsString(branches, session.Branch) {
		branches = append(branches, session.Branch)
	}
	if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, branches); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Sprintf("local cleanup: %s", err))
	}

	now := a.clock().Format(time.RFC3339)
	session.Status = state.SessionStatusClosed
	session.ProcessID = 0
	session.LastHeartbeatAt = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.CleanupCompletedAt = now
	session.LastCleanupSource = "recreate_" + source
	session.LastRecreateSource = source
	session.RecreatedAsIssue = created.Number
	session.RecreatedAsIssueURL = created.URL
	session.LastError = fmt.Sprintf("recreated as #%d via %s", created.Number, source)

	body := recreateResultComment(issue, created.Number, created.URL, source, cleanupErrors)
	if err := a.commentOnIssue(ctx, repoSlug, issue, body, "recreate", "github_comment"); err != nil {
		a.logger.Error("recreate result comment failed", "repo", repoSlug, "issue", issue, "err", err)
	}

	a.logger.Info("recreate completed", "repo", repoSlug, "old_issue", issue, "new_issue", created.Number, "source", source)
	return nil
}

func (a *App) processGitHubResumeRequests(ctx context.Context, sessions []state.Session, issueCache scanIssueDetailsCache) ([]state.Session, error) {
	for i := range sessions {
		session := &sessions[i]
		if !commentPollDue(ctx, *session) {
			continue
		}
		if session.Status != state.SessionStatusBlocked {
			continue
		}

		details, err := a.loadSessionIssueDetails(ctx, issueCache, session)
		if err != nil {
			if errors.Is(err, errIssueLookupBackoff) {
				continue
			}
			if ghcli.IsIssueUnavailableError(err) {
				a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
				continue
			}
			a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), "gh issue view", err)
			a.logger.Error("resume issue details failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(details.State), "closed") {
			a.closeIssueSession(ctx, session, details, issueCache)
			continue
		}
		if ghcli.HasAnyLabel(details.Labels, "resume", "vigilante:resume") {
			labelRemovalFailed := false
			for _, label := range []string{"resume", "vigilante:resume"} {
				if ghcli.HasAnyLabel(details.Labels, label) {
					if err := a.labelManagerForSession(*session).RemoveWorkItemLabel(ctx, a.issueProjectForSession(*session), session.IssueNumber, label); err != nil {
						a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), "gh issue edit --remove-label", err)
						a.logger.Error("resume label removal failed", "repo", session.Repo, "issue", session.IssueNumber, "label", label, "err", err)
						labelRemovalFailed = true
						break
					}
					a.emitLabelSyncEvent(nil, []string{label})
				}
			}
			if labelRemovalFailed {
				continue
			}
			if err := a.resumeBlockedSession(ctx, session, "label"); err != nil {
				a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), fallbackText(session.BlockedReason.Operation, "resume"), err)
				a.logger.Error("resume by label failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			}
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
			continue
		}

		comments, err := a.collectSessionComments(ctx, *session, "resume")
		if err != nil {
			a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), "gh issue comments", err)
			a.logger.Error("resume comment lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			continue
		}
		comment := ghcli.FindResumeComment(comments, session.LastResumeCommentID)
		if comment == nil {
			continue
		}
		if err := a.issueTrackerForSession(*session).AddCommentReaction(ctx, a.issueProjectForSession(*session), comment.ID, "eyes"); err != nil {
			a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), "gh api issue comment reactions", err)
			a.logger.Error("resume reaction failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
			continue
		}
		session.LastResumeCommentID = comment.ID
		session.LastResumeCommentAt = comment.CreatedAt.UTC().Format(time.RFC3339)
		session.LastResumeSource = "comment"
		if err := a.resumeBlockedSession(ctx, session, "comment"); err != nil {
			a.recordSessionFailure(session, fallbackText(session.BlockedStage, "issue_execution"), fallbackText(session.BlockedReason.Operation, "resume"), err)
			a.logger.Error("resume by comment failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
		}
		a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
	}
	return sessions, nil
}

func (a *App) ResumeAllBlocked(ctx context.Context) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}
	resumed := 0
	for i := range sessions {
		if sessions[i].Status != state.SessionStatusBlocked {
			continue
		}
		if err := a.resumeBlockedSession(ctx, &sessions[i], "cli"); err != nil {
			return err
		}
		resumed++
	}
	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		return err
	}
	for _, session := range sessions {
		if session.Status == state.SessionStatusSuccess {
			a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, nil)
		}
	}
	fmt.Fprintf(a.stdout, "resumed %d blocked session(s)\n", resumed)
	return nil
}

func (a *App) CleanupAllRunningSessions(ctx context.Context, source string) error {
	return a.cleanupSessions(ctx, source, "cleaned up %d running session(s)\n", func(session state.Session) bool {
		return session.Status == state.SessionStatusRunning
	})
}

func (a *App) CleanupRepoRunningSessions(ctx context.Context, repo string, source string) error {
	return a.cleanupSessions(ctx, source, "cleaned up %d running session(s) in %s\n", func(session state.Session) bool {
		return session.Status == state.SessionStatusRunning && session.Repo == repo
	}, repo)
}

func (a *App) CleanupSession(ctx context.Context, repo string, issue int, source string) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}

	found := false
	var cleanedSession *state.Session
	for i := range sessions {
		if sessions[i].Repo != repo || sessions[i].IssueNumber != issue {
			continue
		}
		if sessions[i].Status == state.SessionStatusRunning {
			if err := a.cleanupRunningSession(ctx, &sessions[i], source); err != nil {
				return err
			}
		} else if sessions[i].CleanupAttempts >= maxAutomaticCleanupAttempts {
			if err := a.cleanupSessionArtifacts(ctx, &sessions[i], source); err != nil {
				a.logger.Error("manual cleanup retry failed", "repo", sessions[i].Repo, "issue", sessions[i].IssueNumber, "source", source, "branch", sessions[i].Branch, "worktree", sessions[i].WorktreePath, "err", err)
			}
		} else {
			continue
		}
		found = true
		cleanedSession = &sessions[i]
		break
	}
	if !found {
		if source == "cli" {
			a.commentOnIssueBestEffort(ctx, repo, issue, localCleanupNoopComment(), "local cleanup no-op")
		}
		return fmt.Errorf("running session not found for %s issue #%d", repo, issue)
	}
	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		return err
	}
	if cleanedSession != nil {
		a.syncSessionIssueLabelsBestEffort(ctx, cleanedSession, nil, nil, nil)
	}
	if source == "cli" && cleanedSession != nil {
		a.commentOnIssueBestEffort(ctx, repo, issue, localCleanupResultComment(*cleanedSession), "local cleanup result")
	}
	fmt.Fprintf(a.stdout, "cleaned up running session for %s issue #%d\n", repo, issue)
	return nil
}

func (a *App) rerunIncompleteSessions(ctx context.Context, sessions []state.Session, issueCache scanIssueDetailsCache) ([]state.Session, error) {
	rerunLimit, rerunBackoff := state.DefaultIncompleteRerunLimit, state.DefaultIncompleteRerunBackoff
	if config, err := a.state.LoadServiceConfig(); err == nil {
		rerunLimit, rerunBackoff = config.IncompleteRerunPolicy()
	}
	for i := range sessions {
		session := &sessions[i]
		if session.Status != state.SessionStatusIncomplete {
			continue
		}
		if session.CleanupCompletedAt != "" || session.MonitoringStoppedAt != "" {
			continue
		}
		if !issuerunner.IsRerunEligible(*session) {
			continue
		}
		if !worktree.OwnsWorktreePath(*session) || strings.TrimSpace(session.Branch) == "" {
			continue
		}
		if pr, err := a.loadPullRequestForSession(ctx, *session); err != nil {
			a.logger.Warn("incomplete session pull request reconciliation failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		} else if pr != nil && (strings.EqualFold(strings.TrimSpace(pr.State), "OPEN") || pr.MergedAt != nil) {
			previousStatus := session.Status
			now := a.clock().Format(time.RFC3339)
			session.Status = state.SessionStatusSuccess
			session.IncompleteReason = ""
			session.UpdatedAt = now
			session.RecoveredAt = now
			session.LastError = ""
			updatePullRequestMaintenanceSnapshot(session, *pr)
			if strings.EqualFold(strings.TrimSpace(pr.State), "OPEN") {
				session.LastMaintainedAt = now
				session.LastMaintenanceError = ""
			}
			a.emitSessionTransition(previousStatus, *session, "incomplete_github_reconciliation")
			a.logger.Info("incomplete session recovered to pull request tracking", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "pr", pr.Number, "state", pr.State)
			continue
		}
		if _, err := os.Stat(session.WorktreePath); err != nil {
			a.logger.Info("incomplete session worktree missing, skipping rerun", "repo", session.Repo, "issue", session.IssueNumber, "worktree", session.WorktreePath)
			continue
		}
		target, ok := a.watchTargetByRepo(session.Repo)
		if !ok {
			continue
		}
		action, due := issuerunner.RerunDecision(*session, a.clock(), rerunLimit, rerunBackoff)
		if action == issuerunner.RerunWait {
			a.logger.Info("incomplete session rerun waiting for backoff", "repo", session.Repo, "issue", session.IssueNumber, "reason", session.IncompleteReason, "attempt", session.IncompleteRerunCount+1, "due", due.Format(time.RFC3339))
			continue
		}
		details, err := a.loadIssueDetailsForScan(ctx, issueCache, session.Repo, session.IssueNumber)
		if err != nil {
			a.logger.Warn("incomplete session issue lookup failed, skipping rerun", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			continue
		}
		if issueDetailsHaveLabel(details, labelBlocked) {
			a.blockIncompleteSession(ctx, session, state.BlockedReason{
				Kind:      issuerunner.BlockedKindIssueLabel,
				Operation: "incomplete_rerun",
				Summary:   fmt.Sprintf("the issue carries the `%s` label", labelBlocked),
			}, "incomplete_rerun_label_blocked")
			continue
		}
		if action == issuerunner.RerunBlock {
			a.blockIncompleteSession(ctx, session, issuerunner.RerunLimitBlockedReason(rerunLimit), "incomplete_rerun_limit")
			continue
		}
		if strings.TrimSpace(session.StackedBaseBranch) == "" {
			session.StackedBaseBranch = issuerunner.ParseBaseBranchDirective(details.Body)
		}
		session.IncompleteRerunCount++
		a.logger.Info("rerunning incomplete session", "repo", session.Repo, "issue", session.IssueNumber, "reason", session.IncompleteReason, "attempt", session.IncompleteRerunCount, "limit", rerunLimit, "fingerprint", session.LastAttemptFingerprint, "base", issuerunner.ProgressBaseBranch(*session))

		previousStatus := session.Status
		now := a.clock().Format(time.RFC3339)
		session.Status = state.SessionStatusRunning
		session.StartedAt = now
		session.EndedAt = ""
		session.LastHeartbeatAt = now
		session.UpdatedAt = now
		session.ProcessID = os.Getpid()
		session.LastError = ""

		progressBase := sessionProgressBaseBranch(*session, target)
		diffSummary, err := summarizeIssueBranchDiff(ctx, a.env.Runner, session.RepoPath, progressBase, session.Branch)
		if err != nil && strings.TrimSpace(session.StackedBaseBranch) != "" {
			// A stacked base often exists only as a remote-tracking branch.
			if remoteSummary, remoteErr := summarizeIssueBranchDiff(ctx, a.env.Runner, session.RepoPath, "origin/"+progressBase, session.Branch); remoteErr == nil {
				diffSummary = strings.Replace(remoteSummary, "`origin/"+progressBase+"`", "`"+progressBase+"`", 1)
			}
		}
		session.BranchDiffSummary = diffSummary
		session.ReusedRemoteBranch = session.Branch
		session.ContinuationSource = continuationSourceIncompleteRerun

		a.emitSessionTransition(previousStatus, *session, "incomplete_rerun")

		ghIssue := ghcli.Issue{
			Number: session.IssueNumber,
			Title:  session.IssueTitle,
			URL:    session.IssueURL,
		}
		a.launchIssueSession(ctx, target, ghIssue, *session)
	}
	return sessions, nil
}

// blockIncompleteSession stops automatic reruns of an incomplete session,
// tells the issue why, and waits for an explicit resume.
func (a *App) blockIncompleteSession(ctx context.Context, session *state.Session, reason state.BlockedReason, transition string) {
	previousStatus := session.Status
	markSessionBlocked(session, "issue_execution", reason, a.clock())
	session.IncompleteReason = ""
	session.UpdatedAt = a.clock().Format(time.RFC3339)
	a.emitSessionTransition(previousStatus, *session, transition)
	a.logger.Info("incomplete session blocked", "repo", session.Repo, "issue", session.IssueNumber, "kind", reason.Kind, "reruns", session.IncompleteRerunCount, "fingerprint", session.LastAttemptFingerprint)
	a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, issuerunner.SessionBlockedComment(*session), "incomplete session blocked")
	a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
}

func issueDetailsHaveLabel(details *ghcli.IssueDetails, name string) bool {
	if details == nil {
		return false
	}
	for _, label := range details.Labels {
		if strings.EqualFold(strings.TrimSpace(label.Name), name) {
			return true
		}
	}
	return false
}

func (a *App) ResumeSession(ctx context.Context, repo string, issue int, source string) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}
	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}
	found := false
	for i := range sessions {
		if sessions[i].Repo != repo || sessions[i].IssueNumber != issue {
			continue
		}
		found = true
		if sessions[i].Status != state.SessionStatusBlocked {
			if source == "cli" {
				a.commentOnIssueBestEffort(ctx, repo, issue, localResumeNoopComment(), "local resume no-op")
			}
			return fmt.Errorf("issue #%d in %s is not blocked", issue, repo)
		}
		if err := a.resumeBlockedSession(ctx, &sessions[i], source); err != nil {
			return err
		}
		break
	}
	if !found {
		if source == "cli" {
			a.commentOnIssueBestEffort(ctx, repo, issue, localResumeNoopComment(), "local resume no-op")
		}
		return fmt.Errorf("blocked session not found for %s issue #%d", repo, issue)
	}
	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		return err
	}
	for _, session := range sessions {
		if session.Repo == repo && session.IssueNumber == issue {
			a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, nil)
			break
		}
	}
	fmt.Fprintf(a.stdout, "resume attempted for %s issue #%d\n", repo, issue)
	return nil
}

func (a *App) RedispatchSession(ctx context.Context, repoSlug string, issue int, source string) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return err
	}
	target, ok := findWatchTargetByRepo(targets, repoSlug)
	if !ok {
		return fmt.Errorf("watch target not found for %s", repoSlug)
	}
	target.Assignee = assigneeOrDefault(target.Assignee)
	if strings.TrimSpace(target.Provider) == "" {
		target.Provider = provider.DefaultID
	}
	target.MaxParallel = configuredMaxParallel(target.MaxParallel)
	target.Classification = repo.Classify(target.Path)

	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}

	for i := range sessions {
		if sessions[i].Repo != repoSlug || sessions[i].IssueNumber != issue {
			continue
		}
		if err := a.resetSessionForRedispatch(ctx, &sessions[i], source); err != nil {
			return err
		}
		break
	}

	issueTracker := a.issueTrackerForTarget(target)
	resolvedAssignee, err := a.resolveWatchTargetAssignee(ctx, &target, issueTracker, map[string]string{})
	if err != nil {
		return err
	}
	issues, err := issueTracker.ListOpenWorkItems(ctx, a.issueProjectForTarget(target), resolvedAssignee)
	if err != nil {
		return err
	}

	var selectedIssue *ghcli.Issue
	for i := range issues {
		if issues[i].Number == issue {
			selectedIssue = &issues[i]
			break
		}
	}
	if selectedIssue == nil || !issueMatchesSelectionFilters(*selectedIssue, target) {
		return fmt.Errorf("issue #%d is not open and eligible for redispatch in watched repo %s", issue, repoSlug)
	}

	activeCount := ghcli.ActiveSessionCount(sessions, target)
	if target.MaxParallel > 0 && activeCount >= target.MaxParallel {
		return fmt.Errorf("redispatch would exceed max parallel sessions for %s", repoSlug)
	}

	selectedProvider, selectedModel, err := resolveIssueProvider(target, *selectedIssue)
	if err != nil {
		return err
	}
	target, err = a.prepareExecutionTarget(ctx, target)
	if err != nil {
		return err
	}

	previousSession, hasPrevious := findSession(sessions, repoSlug, issue)
	wt, err := a.createIssueWorktree(ctx, target, selectedIssue.Number, selectedIssue.Title, previousSession, hasPrevious)
	if err != nil {
		return err
	}

	now := a.clock().Format(time.RFC3339)
	session := state.Session{
		RepoPath:           target.Path,
		Repo:               target.Repo,
		Provider:           selectedProvider,
		Model:              selectedModel,
		IssueBackend:       target.EffectiveIssueBackend(),
		GitBackend:         target.EffectiveGitBackend(),
		PRBackend:          target.EffectivePRBackend(),
		IssueNumber:        selectedIssue.Number,
		IssueTitle:         selectedIssue.Title,
		IssueURL:           selectedIssue.URL,
		BaseBranch:         target.Branch,
		Branch:             wt.Branch,
		WorktreePath:       wt.Path,
		WorktreeLease:      wt.Lease,
		ForkMode:           target.ForkMode,
		ForkOwner:          target.ForkOwner,
		UpstreamRepo:       target.UpstreamRepo,
		PushRemote:         target.EffectivePushRemote(),
		PushRepo:           target.PushRepo,
		ReusedRemoteBranch: wt.ReusedRemoteBranch,
		Status:             state.SessionStatusRunning,
		ProcessID:          os.Getpid(),
		StartedAt:          now,
		LastHeartbeatAt:    now,
		UpdatedAt:          now,
	}
	if previous, ok := findSession(sessions, repoSlug, issue); ok {
		if source == "cli" {
			resetStaleAutoRestartState(&session)
		} else {
			carryStaleAutoRestartState(&session, previous)
		}
		carryBlockedCommentState(&session, previous)
	}
	sessions = upsertSession(sessions, session)
	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		a.releaseUnrecordedWorktree(ctx, repoSlug, target.Path, wt, err)
		return err
	}
	a.emitSessionTransition("", session, source)
	a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, nil)

	if source == "cli" {
		a.commentOnIssueBestEffort(ctx, repoSlug, issue, localRedispatchStartedComment(session), "local redispatch result")
	}
	a.logger.Info("redispatch started", "repo", repoSlug, "issue", issue, "branch", wt.Branch, "worktree", wt.Path)
	fmt.Fprintf(a.stdout, "redispatched %s issue #%d in %s\n", repoSlug, issue, wt.Path)

	a.launchIssueSession(ctx, target, *selectedIssue, session)
	return nil
}

func (a *App) RecreateSession(ctx context.Context, repoSlug string, issue int, source string) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return err
	}
	target, ok := findWatchTargetByRepo(targets, repoSlug)
	if !ok {
		resolved, lookupErr := ghcli.FindAuthenticatedUserRepository(ctx, a.env.Runner, repoSlug)
		if lookupErr != nil {
			return fmt.Errorf("watch target not found for %s and user repo lookup failed: %w", repoSlug, lookupErr)
		}
		if resolved == "" {
			return fmt.Errorf("repo %s is not in watch targets and was not found in the authenticated user's GitHub repositories", repoSlug)
		}
		repoSlug = resolved
		target = state.WatchTarget{Repo: resolved}
	}

	details, err := a.issueTrackerForTarget(target).GetWorkItemDetails(ctx, a.issueProjectForTarget(target), issue)
	if err != nil {
		return fmt.Errorf("get issue details: %w", err)
	}

	// Collect labels to copy (skip vigilante lifecycle labels).
	var labelNames []string
	for _, label := range details.Labels {
		if strings.HasPrefix(label.Name, "vigilante:") {
			continue
		}
		labelNames = append(labelNames, label.Name)
	}
	var assigneeLogins []string
	for _, assignee := range details.Assignees {
		assigneeLogins = append(assigneeLogins, assignee.Login)
	}

	newBody := details.Body + fmt.Sprintf("\n\n---\n_Recreated from #%d by Vigilante._", issue)
	created, err := a.issueTrackerForTarget(target).CreateWorkItem(ctx, a.issueProjectForTarget(target), details.Title, newBody, labelNames, assigneeLogins)
	if err != nil {
		return fmt.Errorf("create replacement issue: %w", err)
	}

	// Cross-link on the old issue and close it.
	crossLinkBody := fmt.Sprintf("## ♻️ Issue Recreated\n\nThis issue has been recreated as #%d.\n\nThe original issue is being closed as `not planned` and stale artifacts are being cleaned up.\n\nSource: `%s`.", created.Number, source)
	a.commentOnIssueBestEffort(ctx, repoSlug, issue, crossLinkBody, "recreate cross-link")

	if err := a.issueTrackerForTarget(target).CloseWorkItem(ctx, a.issueProjectForTarget(target), issue); err != nil {
		return fmt.Errorf("close original issue: %w", err)
	}

	// Clean up the PR, remote branch, and local session artifacts.
	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}

	var cleanupErrors []string
	for i := range sessions {
		if sessions[i].Repo != repoSlug || sessions[i].IssueNumber != issue {
			continue
		}
		session := &sessions[i]

		// Cancel running process if any.
		a.cancelRunningSession(session.Repo, session.IssueNumber)

		// Close PR if one exists.
		if session.PullRequestNumber > 0 {
			if err := a.prManager.ClosePullRequest(ctx, repoSlug, session.PullRequestNumber); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Sprintf("close PR #%d: %s", session.PullRequestNumber, err))
			}
		}

		// Delete remote branch.
		if session.Branch != "" {
			if err := a.prManager.DeleteRemoteBranch(ctx, session.RepoPath, effectivePushRemoteForSession(*session), session.Branch); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Sprintf("delete remote branch %s: %s", session.Branch, err))
			}
		}

		// Clean up local worktree/branch artifacts.
		branches := worktree.IssueBranchCandidates(session.IssueNumber, session.IssueTitle)
		if session.Branch != "" && !containsString(branches, session.Branch) {
			branches = append(branches, session.Branch)
		}
		if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, branches); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Sprintf("local cleanup: %s", err))
		}

		now := a.clock().Format(time.RFC3339)
		session.Status = state.SessionStatusClosed
		session.ProcessID = 0
		session.LastHeartbeatAt = ""
		session.EndedAt = now
		session.UpdatedAt = now
		session.CleanupCompletedAt = now
		session.LastCleanupSource = "recreate_" + source
		session.LastRecreateSource = source
		session.RecreatedAsIssue = created.Number
		session.RecreatedAsIssueURL = created.URL
		session.LastError = fmt.Sprintf("recreated as #%d via %s", created.Number, source)
		break
	}

	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		return err
	}

	a.logger.Info("recreate completed", "repo", repoSlug, "old_issue", issue, "new_issue", created.Number, "source", source)

	if len(cleanupErrors) > 0 {
		fmt.Fprintf(a.stdout, "recreated %s issue #%d as #%d (%s) with partial cleanup errors: %s\n", repoSlug, issue, created.Number, created.URL, strings.Join(cleanupErrors, "; "))
	} else {
		fmt.Fprintf(a.stdout, "recreated %s issue #%d as #%d (%s)\n", repoSlug, issue, created.Number, created.URL)
	}

	return nil
}

func recreateResultComment(oldIssue int, newIssueNumber int, newIssueURL string, source string, cleanupErrors []string) string {
	items := []string{
		fmt.Sprintf("Created replacement issue #%d.", newIssueNumber),
		fmt.Sprintf("Closed original issue #%d as `not planned`.", oldIssue),
	}
	if len(cleanupErrors) > 0 {
		items = append(items, fmt.Sprintf("Partial cleanup errors: %s.", strings.Join(cleanupErrors, "; ")))
	} else {
		items = append(items, "Cleaned up stale PR, remote branch, and local session artifacts.")
	}
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Issue Recreated",
		Emoji:      "♻️",
		Percent:    100,
		ETAMinutes: 1,
		Items:      items,
		Tagline:    "Fresh start, clean slate.",
	})
}

func (a *App) cleanupSessions(ctx context.Context, source string, successFormat string, match func(state.Session) bool, args ...any) error {
	if err := a.state.EnsureLayout(); err != nil {
		return err
	}

	snap, sessions, err := a.state.LoadSessionSnapshot(false)
	if err != nil {
		return err
	}

	cleaned := 0
	for i := range sessions {
		if !match(sessions[i]) {
			continue
		}
		if err := a.cleanupRunningSession(ctx, &sessions[i], source); err != nil {
			return err
		}
		cleaned++
	}
	if cleaned == 0 {
		if len(args) == 2 {
			return fmt.Errorf("running session not found for %s issue #%d", args[0], args[1])
		}
		if len(args) == 1 {
			return fmt.Errorf("no running sessions found for %s", args[0])
		}
		return errors.New("no running sessions found")
	}
	if err := a.commitSessionsStrict(snap, sessions); err != nil {
		return err
	}
	for _, session := range sessions {
		if match(session) {
			a.syncSessionIssueLabelsBestEffort(ctx, &session, nil, nil, nil)
		}
	}
	fmt.Fprintf(a.stdout, successFormat, append([]any{cleaned}, args...)...)
	return nil
}

func (a *App) cleanupRunningSession(ctx context.Context, session *state.Session, source string) error {
	if session.Status != state.SessionStatusRunning {
		return nil
	}
	previousStatus := session.Status

	a.cancelRunningSession(session.Repo, session.IssueNumber)

	now := a.clock().Format(time.RFC3339)
	err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, []string{session.Branch})
	session.Status = state.SessionStatusFailed
	session.ProcessID = 0
	session.LastHeartbeatAt = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.LastCleanupSource = source
	session.LastError = fmt.Sprintf("cleanup requested via %s", source)
	if err != nil {
		session.CleanupError = err.Error()
		session.LastError = fmt.Sprintf("cleanup requested via %s; artifact cleanup failed: %s", source, err)
		a.emitSessionTransition(previousStatus, *session, "cleanup_"+source)
		a.logger.Error("running session cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "source", source, "branch", session.Branch, "worktree", session.WorktreePath, "err", err)
		return nil
	}
	session.CleanupCompletedAt = now
	session.CleanupError = ""
	a.emitSessionTransition(previousStatus, *session, "cleanup_"+source)
	a.logger.Info("running session cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "source", source, "branch", session.Branch, "worktree", session.WorktreePath)
	return nil
}

func (a *App) resetSessionForRedispatch(ctx context.Context, session *state.Session, source string) error {
	now := a.clock().Format(time.RFC3339)
	a.cancelRunningSession(session.Repo, session.IssueNumber)

	branches := worktree.IssueBranchCandidates(session.IssueNumber, session.IssueTitle)
	if session.Branch != "" && !containsString(branches, session.Branch) {
		branches = append(branches, session.Branch)
	}
	if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, branches); err != nil {
		session.LastCleanupSource = source
		session.CleanupError = err.Error()
		session.LastError = fmt.Sprintf("redispatch requested via %s; artifact cleanup failed: %s", source, err)
		session.UpdatedAt = now
		a.logger.Error("redispatch cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "source", source, "branch", session.Branch, "worktree", session.WorktreePath, "err", err)
		return err
	}

	session.Status = state.SessionStatusFailed
	session.PullRequestNumber = 0
	session.PullRequestURL = ""
	session.PullRequestState = ""
	session.PullRequestMergedAt = ""
	session.PullRequestHeadBranch = ""
	session.PullRequestBaseBranch = ""
	session.PullRequestMergeable = ""
	session.PullRequestMergeStateStatus = ""
	session.PullRequestReviewDecision = ""
	session.PullRequestChecksState = ""
	session.PullRequestStatusFingerprint = ""
	session.LastMaintainedAt = ""
	session.LastMaintenanceError = ""
	session.LastCIRemediationFingerprint = ""
	session.LastCIRemediationAttemptedAt = ""
	session.CIRemediationAttempts = nil
	session.BlockedAt = ""
	session.BlockedStage = ""
	session.BlockedReason = state.BlockedReason{}
	session.RetryPolicy = ""
	session.ResumeRequired = false
	session.ResumeHint = ""
	session.LastResumeSource = ""
	session.LastResumeCommentAt = ""
	session.LastResumeFailureFingerprint = ""
	session.LastResumeFailureCommentedAt = ""
	session.RecoveredAt = ""
	session.MonitoringStoppedAt = ""
	session.ProcessID = 0
	session.LastHeartbeatAt = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.CleanupCompletedAt = now
	session.CleanupError = ""
	session.LastCleanupSource = source
	session.LastError = fmt.Sprintf("redispatch requested via %s", source)
	if source == "cli" {
		resetStaleAutoRestartState(session)
	}
	a.logger.Info("redispatch cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "source", source, "branch", session.Branch, "worktree", session.WorktreePath)
	return nil
}

func clearStaleAutoRestartPending(session *state.Session) {
	session.StaleAutoRestartPendingSince = ""
}

func staleAutoRestartPendingSince(session state.Session) (time.Time, bool) {
	if strings.TrimSpace(session.StaleAutoRestartPendingSince) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, session.StaleAutoRestartPendingSince)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func carryStaleAutoRestartState(session *state.Session, previous state.Session) {
	session.StaleAutoRestartAttempts = previous.StaleAutoRestartAttempts
	session.StaleAutoRestartStoppedAt = ""
	clearStaleAutoRestartPending(session)
}

func resetStaleAutoRestartState(session *state.Session) {
	session.StaleAutoRestartAttempts = 0
	session.StaleAutoRestartStoppedAt = ""
	clearStaleAutoRestartPending(session)
}

// errSessionReblocked reports that a resumed session ran and was blocked again
// with a specific reason already recorded on the session.
var errSessionReblocked = errors.New("session blocked again after resume")

func (a *App) resumeBlockedSession(ctx context.Context, session *state.Session, source string) error {
	if session.Status != state.SessionStatusBlocked {
		return nil
	}
	previousStage := session.BlockedStage
	previousStatus := session.Status
	session.Status = state.SessionStatusResuming
	session.LastResumeSource = source
	session.UpdatedAt = a.clock().Format(time.RFC3339)
	a.emitSessionTransition(previousStatus, *session, source)

	if err := a.preflightResume(ctx, *session); err != nil {
		if session.BlockedReason.Kind != "agent_profile_unavailable" || session.LastError != err.Error() {
			blocked := classifyBlockedReason(session.BlockedStage, session.BlockedReason.Operation, err)
			markSessionBlocked(session, fallbackText(session.BlockedStage, "pr_maintenance"), blocked, a.clock())
		}
		session.LastError = err.Error()
		if source == "cli" {
			a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, localResumeFailureComment(*session, previousStage), "local resume failure")
			return err
		}
		return a.commentResumeFailure(ctx, session, previousStage)
	}

	var err error
	switch session.BlockedStage {
	case "pr_maintenance":
		err = a.resumeBlockedMaintenance(ctx, session)
	case "ci_remediation":
		err = a.resumeBlockedMaintenance(ctx, session)
	case "conflict_resolution":
		err = a.resumeBlockedConflictResolution(ctx, session)
	default:
		err = a.resumeBlockedIssueExecution(ctx, session)
	}
	if errors.Is(err, errSessionReblocked) {
		a.emitSessionTransition(state.SessionStatusResuming, *session, source)
		a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, issuerunner.SessionBlockedComment(*session), "resume blocked")
		return nil
	}
	if err != nil {
		if session.BlockedReason.Kind != "agent_profile_unavailable" || session.LastError != err.Error() {
			blocked := classifyBlockedReason(session.BlockedStage, session.BlockedReason.Operation, err)
			markSessionBlocked(session, fallbackText(session.BlockedStage, "pr_maintenance"), blocked, a.clock())
		}
		session.LastError = err.Error()
		if source == "cli" {
			a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, localResumeFailureComment(*session, previousStage), "local resume failure")
			return err
		}
		return a.commentResumeFailure(ctx, session, previousStage)
	}

	previousKind := session.BlockedReason.Kind
	previousStatus = session.Status
	clearBlockedState(session, a.clock(), source)
	a.emitSessionTransition(previousStatus, *session, source)
	if source == "cli" {
		a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, localResumeSuccessComment(*session, previousStage, previousKind), "local resume result")
		return nil
	}
	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Recovered",
		Emoji:      "🫡",
		Percent:    92,
		ETAMinutes: 5,
		Items: []string{
			fmt.Sprintf("The previous `%s` block was cleared for `%s`.", fallbackText(previousKind, "unknown_operator_action_required"), session.Branch),
			fmt.Sprintf("Resume source: `%s`.", source),
			fmt.Sprintf("Next step: Vigilante resumed `%s` successfully.", fallbackText(previousStage, "issue_execution")),
		},
		Tagline: "Back on the wire.",
	})
	return a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "resume", source)
}

func (a *App) preflightResume(ctx context.Context, session state.Session) error {
	ctx = withSessionAccessLogContext(ctx, "maintenance", session)
	selectedProvider, err := provider.Resolve(session.Provider)
	if err != nil {
		return err
	}
	tool := providerRuntimeTool(selectedProvider)
	switch session.BlockedReason.Kind {
	case "git_auth":
		baseBranch := effectiveSessionBaseBranch(session, a.fallbackWatchTargetForSession(session))
		if baseBranch == "" {
			return errors.New("base branch is unavailable for git auth preflight")
		}
		_, err = a.env.Runner.Run(ctx, session.WorktreePath, "git", "fetch", "origin", baseBranch)
		return err
	case "gh_auth":
		if _, err := a.env.Runner.Run(ctx, "", "gh", "auth", "status"); err != nil {
			return err
		}
		_, err = a.issueTrackerForSession(session).GetWorkItemDetails(ctx, a.issueProjectForSession(session), session.IssueNumber)
		return err
	case "provider_missing":
		_, err = a.env.Runner.LookPath(tool)
		return err
	case "provider_auth", "provider_runtime_error":
		if _, err := a.env.Runner.LookPath(tool); err != nil {
			return err
		}
		_, err = a.env.Runner.Run(ctx, "", tool, "--version")
		return err
	default:
		return nil
	}
}

func (a *App) resumeBlockedMaintenance(ctx context.Context, session *state.Session) error {
	ctx = withSessionAccessLogContext(ctx, "maintenance", *session)
	pr, err := a.prManager.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(*session))
	if err != nil {
		return err
	}
	if pr == nil {
		return errors.New("no pull request found for blocked maintenance session")
	}
	updatePullRequestTrackingFromLookup(session, *pr)
	if pr.State != "OPEN" {
		return fmt.Errorf("pull request #%d is not open", pr.Number)
	}
	if _, _, err := a.maintainOpenPullRequest(ctx, session, *pr, nil); err != nil {
		return err
	}
	session.Status = state.SessionStatusSuccess
	session.LastMaintenanceError = ""
	return nil
}

// prepareSessionAgentProfile records the current selection for maintenance
// launches and preserves the profile-unavailable blocking classification.
func (a *App) prepareSessionAgentProfile(ctx context.Context, target state.WatchTarget, session *state.Session) error {
	config, err := a.state.LoadServiceConfig()
	if err == nil {
		session.AgentProfile, session.AgentProfileAuto, err = config.EffectiveAgentProfile(target)
	}
	if err != nil {
		issue := ghcli.Issue{Number: session.IssueNumber, Title: session.IssueTitle, URL: session.IssueURL}
		*session = issuerunner.BlockSessionOnAgentProfile(ctx, a.state, a.issueTrackerForTarget(target), target, issue, *session, err)
		// The block comment is already posted; prevent the outer maintenance
		// handler from replacing its specific cause with a generic git failure.
		session.LastMaintenanceError = err.Error()
	}
	return err
}

func (a *App) resumeBlockedIssueExecution(ctx context.Context, session *state.Session) error {
	issue := ghcli.Issue{Number: session.IssueNumber, Title: session.IssueTitle, URL: session.IssueURL}
	target := watchTargetForSession(*session, a.fallbackWatchTargetForSession(*session))
	selectedProvider, err := provider.Resolve(session.Provider)
	if err != nil {
		return err
	}
	selectedProvider, session.AgentProfile, session.AgentProfileAuto, err = provider.ForTargetWithProfile(a.state, target, selectedProvider)
	a.logger.Info("resume agent profile selection", "repo", target.Repo, "agent_profile", session.AgentProfile, "auto", session.AgentProfileAuto)
	if err != nil {
		*session = issuerunner.BlockSessionOnAgentProfile(ctx, a.state, a.issueTrackerForTarget(target), target, issue, *session, err)
		return err
	}
	if session.BlockedStage == "baseline_preflight" {
		preflightInvocation, err := selectedProvider.BuildIssuePreflightInvocation(provider.IssueTask{
			Target:  target,
			Issue:   issue,
			Session: *session,
		})
		if err != nil {
			return err
		}
		preflightOutput, err := provider.Run(ctx, a.env.Runner, preflightInvocation, nil)
		if err != nil {
			a.logger.Error("resume issue preflight failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err, "output", summarizeText(preflightOutput))
			return err
		}
		a.logger.Info("resume issue preflight succeeded", "repo", session.Repo, "issue", session.IssueNumber, "output", summarizeText(preflightOutput))
	}
	session.ContinuationSource = continuationSourceBlockedResume
	issuerunner.ResetIncompleteRerunTracking(session)
	invocation, err := selectedProvider.BuildIssueInvocation(provider.IssueTask{
		Target:  target,
		Issue:   issue,
		Session: *session,
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(session.WorktreePath) != "" {
		a.commentOnIssueBestEffort(ctx, session.Repo, session.IssueNumber, issuerunner.SessionLaunchComment(*session, selectedProvider.DisplayName()), "resume launch")
	}
	output, err := provider.Run(ctx, a.env.Runner, invocation, nil)
	session.EndedAt = a.clock().Format(time.RFC3339)
	session.LastHeartbeatAt = session.EndedAt
	session.UpdatedAt = session.EndedAt
	if err != nil {
		a.logger.Error("resume issue execution failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err, "output", summarizeText(output))
		return err
	}
	agentBlock := issuerunner.ConsumeAgentBlockedSignal(session.WorktreePath)
	issuerunner.ResolveStackedBaseBranch(ctx, a.issueTrackerForSession(*session), a.issueProjectForSession(*session), session)
	signal := issuerunner.EvaluateSessionProgress(ctx, a.env.Runner, *session)
	if !signal.HasPullRequest {
		pr, err := a.loadPullRequestForSession(ctx, *session)
		if err != nil {
			a.logger.Warn("resume issue pull request reconciliation failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		} else if pr != nil && pullRequestCountsAsCompletedImplementation(*pr) {
			updatePullRequestTrackingFromLookup(session, *pr)
			signal.HasPullRequest = true
		}
	}
	switch {
	case signal.HasPullRequest:
		session.Status = state.SessionStatusSuccess
		session.IncompleteReason = ""
	case agentBlock != nil:
		session.IncompleteReason = ""
		markSessionBlocked(session, "issue_execution", *agentBlock, a.clock())
		a.logger.Info("resume issue execution blocked by agent", "repo", session.Repo, "issue", session.IssueNumber, "kind", agentBlock.Kind)
		return errSessionReblocked
	default:
		session.Status = state.SessionStatusIncomplete
		session.IncompleteReason = issuerunner.ClassifyIncompleteReason(signal)
		issuerunner.RecordIncompleteAttempt(session, signal)
	}
	session.LastError = ""
	a.logger.Info("resume issue execution completed", "repo", session.Repo, "issue", session.IssueNumber, "status", session.Status, "output", summarizeText(output))
	return nil
}

func (a *App) resumeBlockedConflictResolution(ctx context.Context, session *state.Session) error {
	pr, err := a.prManager.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(*session))
	if err != nil {
		return err
	}
	if pr == nil {
		return errors.New("no pull request found for blocked conflict-resolution session")
	}
	if strings.TrimSpace(pr.BaseRefName) != "" {
		session.PullRequestBaseBranch = strings.TrimSpace(pr.BaseRefName)
	}
	target := watchTargetForSession(*session, a.fallbackWatchTargetForSession(*session))
	if err := a.prepareSessionAgentProfile(ctx, target, session); err != nil {
		return err
	}
	if err := issuerunner.RunConflictResolutionSession(ctx, a.env, a.state, a.issueTrackerForTarget(target), target, *session, *pr); err != nil {
		return err
	}
	session.Status = state.SessionStatusSuccess
	return nil
}

func (a *App) cleanupInactiveBlockedSessions(ctx context.Context, sessions []state.Session) ([]state.Session, error) {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		return nil, err
	}
	timeout := state.DefaultBlockedSessionInactivityTimeout
	if parsed, err := time.ParseDuration(config.BlockedSessionInactivityTimeout); err == nil && parsed > 0 {
		timeout = parsed
	}
	autoRecoveryTimeout := maintenanceAutoRecoveryTimeout(config)

	for i := range sessions {
		session := &sessions[i]
		if session.Status != state.SessionStatusBlocked {
			continue
		}
		if !isMaintenanceBlockedStage(session.BlockedStage) {
			a.logger.Info("blocked session waiting for explicit resume", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "stage", session.BlockedStage)
			continue
		}

		evaluationTimeout := timeout
		if shouldAutoRecoverBlockedSession(*session) {
			evaluationTimeout = autoRecoveryTimeout
		}

		inactive, err := a.blockedSessionExceededInactivityTimeout(ctx, *session, evaluationTimeout)
		if err != nil {
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			a.logger.Error("blocked session inactivity evaluation failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
			continue
		}
		if !inactive {
			if shouldAutoRecoverBlockedSession(*session) {
				a.logger.Info("blocked session auto recovery skipped", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "timeout", evaluationTimeout)
			}
			continue
		}

		if shouldAutoRecoverBlockedSession(*session) {
			a.logger.Info("blocked session auto recovery starting", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "stage", session.BlockedStage, "timeout", evaluationTimeout)
			if err := a.autoRecoverBlockedMaintenanceSession(ctx, session, evaluationTimeout); err != nil {
				session.LastError = err.Error()
				session.UpdatedAt = a.clock().Format(time.RFC3339)
				a.logger.Error("blocked session auto recovery failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
			}
			a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
			continue
		}

		a.logger.Info("blocked session inactivity timeout reached", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "timeout", timeout)
		cleanupErr := a.cleanupBlockedSessionForInactivity(ctx, session, timeout)
		body := inactiveBlockedCleanupComment(*session, timeout, cleanupErr)
		if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "cleanup", "blocked_inactivity_timeout"); err != nil {
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			a.logger.Error("blocked session inactivity comment failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		}
		a.syncSessionIssueLabelsBestEffort(ctx, session, nil, nil, nil)
	}

	return sessions, nil
}

func maintenanceAutoRecoveryTimeout(config state.ServiceConfig) time.Duration {
	if raw := strings.TrimSpace(os.Getenv("VIGILANTE_MAINTENANCE_AUTO_RECOVERY_TIMEOUT")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	raw := strings.TrimSpace(config.BlockedSessionInactivityTimeout)
	if raw != "" && raw != state.DefaultBlockedSessionInactivityTimeout.String() {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return defaultMaintenanceAutoRecoveryTimeout
}

func (a *App) blockedSessionExceededInactivityTimeout(ctx context.Context, session state.Session, timeout time.Duration) (bool, error) {
	comments, err := a.issueTrackerForSession(session).ListWorkItemCommentsForPolling(ctx, a.issueProjectForSession(session), session.IssueNumber, "blocked-inactivity", a.logger)
	if err != nil {
		return false, err
	}

	latestWorktreeActivity, err := latestWorktreeActivity(session.WorktreePath)
	if err != nil {
		return false, err
	}

	threshold := a.clock().Add(-timeout)
	for _, activity := range []time.Time{
		ghcli.LatestUserCommentTime(comments),
		sessionActivityTime(session),
		latestWorktreeActivity,
	} {
		if !activity.IsZero() && activity.After(threshold) {
			return false, nil
		}
	}
	return true, nil
}

func (a *App) cleanupBlockedSessionForInactivity(ctx context.Context, session *state.Session, timeout time.Duration) error {
	now := a.clock().Format(time.RFC3339)
	session.LastCleanupSource = "blocked_inactivity_timeout"
	previousStatus := session.Status
	previousStage := strings.TrimSpace(session.BlockedStage)
	if err := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, session.RepoPath, session.WorktreePath, session.WorktreeLease, []string{session.Branch}); err != nil {
		session.CleanupError = err.Error()
		session.LastError = fmt.Sprintf("blocked session exceeded inactivity timeout (%s) but cleanup failed: %s", timeout, err)
		session.UpdatedAt = now
		a.logger.Error("blocked session inactivity cleanup failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "timeout", timeout, "err", err)
		return err
	}

	// Best-effort refresh of PR tracking before transitioning so SelectIssues can tell
	// whether the associated PR is still open when deciding future redispatch.
	if a.prManager != nil && strings.TrimSpace(session.Branch) != "" {
		if pr, err := a.prManager.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(*session)); err != nil {
			a.logger.Warn("blocked session inactivity cleanup: pull request refresh failed", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "err", err)
		} else if pr != nil {
			updatePullRequestTrackingFromLookup(session, *pr)
		}
	}

	session.Status = state.SessionStatusFailed
	session.ProcessID = 0
	session.BlockedAt = ""
	if previousStage != "" {
		session.LastBlockedStage = previousStage
	}
	session.BlockedStage = ""
	session.BlockedReason = state.BlockedReason{}
	session.RetryPolicy = ""
	session.ResumeRequired = false
	session.ResumeHint = ""
	session.LastHeartbeatAt = ""
	session.CleanupCompletedAt = now
	session.CleanupError = ""
	session.EndedAt = now
	session.UpdatedAt = now
	session.LastError = fmt.Sprintf("blocked session cleaned up after %s of inactivity", timeout)
	a.emitSessionTransition(previousStatus, *session, "blocked_inactivity_timeout")
	a.logger.Info("blocked session inactivity cleanup complete", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "timeout", timeout, "last_blocked_stage", previousStage)
	return nil
}

func shouldAutoRecoverBlockedSession(session state.Session) bool {
	if !isMaintenanceBlockedStage(session.BlockedStage) {
		return false
	}

	if strings.TrimSpace(session.BlockedReason.Kind) == "dirty_worktree" {
		return true
	}

	text := strings.ToLower(strings.TrimSpace(session.BlockedReason.Summary + " " + session.BlockedReason.Detail))
	return strings.Contains(text, "worktree is not clean")
}

func isMaintenanceBlockedStage(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "pr_maintenance", "ci_remediation", "conflict_resolution":
		return true
	default:
		return false
	}
}

func (a *App) autoRecoverBlockedMaintenanceSession(ctx context.Context, session *state.Session, timeout time.Duration) error {
	pr, err := a.prManager.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(*session))
	if err != nil {
		return err
	}
	if pr == nil {
		return errors.New("no pull request found for blocked maintenance session")
	}
	if pr.State != "OPEN" {
		return fmt.Errorf("pull request #%d is not open", pr.Number)
	}
	updatePullRequestTrackingFromLookup(session, *pr)

	previousStage := session.BlockedStage
	previousKind := session.BlockedReason.Kind
	previousOperation := session.BlockedReason.Operation
	previousStatus := session.Status
	now := a.clock()
	session.Status = state.SessionStatusResuming
	session.LastResumeSource = autoRecoverySource
	session.UpdatedAt = now.Format(time.RFC3339)
	a.emitSessionTransition(previousStatus, *session, autoRecoverySource)
	a.syncSessionIssueLabelsBestEffort(ctx, session, pr, nil, nil)

	startBody := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Auto-Recovery In Progress",
		Emoji:      "♻️",
		Percent:    88,
		ETAMinutes: 8,
		Items: []string{
			fmt.Sprintf("The blocked `%s` session on `%s` stayed inactive longer than `%s`.", fallbackText(previousStage, "pr_maintenance"), session.Branch, timeout),
			fmt.Sprintf("Vigilante is rebuilding the local worktree from the latest committed state of PR #%d on `%s`.", pr.Number, session.Branch),
			"Next step: resume maintenance on the existing PR branch without opening a replacement PR.",
		},
		Tagline: "Reset the footing, keep the climb.",
	})
	if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, startBody, "progress", autoRecoverySource); err != nil {
		return err
	}

	if err := worktree.RecreateSessionWorktree(ctx, a.env.Runner, session); err != nil {
		blocked := classifyBlockedReason(previousStage, previousOperation, err)
		markSessionBlocked(session, fallbackText(previousStage, "pr_maintenance"), blocked, a.clock())
		session.LastError = fmt.Sprintf("automatic recovery failed: %s", err)
		failureBody := ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Blocked",
			Emoji:      "🧱",
			Percent:    90,
			ETAMinutes: 10,
			Items: []string{
				fmt.Sprintf("Vigilante tried to auto-recover `%s` on `%s` after `%s` of inactivity.", fallbackText(previousStage, "pr_maintenance"), session.Branch, timeout),
				fmt.Sprintf("Automatic worktree reset failed: `%s`.", summarizeMaintenanceError(err)),
				"Next step: inspect the local git state, then retry the maintenance flow manually if needed.",
			},
			Tagline: "The retry stopped at the gate.",
		})
		if commentErr := a.commentBlockedIssue(ctx, session, failureBody, autoRecoverySource); commentErr != nil {
			a.logger.Error("auto recovery failure comment failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", commentErr)
		}
		return err
	}

	var resumeErr error
	switch previousStage {
	case "conflict_resolution":
		resumeErr = a.resumeBlockedConflictResolution(ctx, session)
	default:
		resumeErr = a.resumeBlockedMaintenance(ctx, session)
	}
	if resumeErr != nil {
		blocked := classifyBlockedReason(previousStage, previousOperation, resumeErr)
		markSessionBlocked(session, fallbackText(previousStage, "pr_maintenance"), blocked, a.clock())
		session.LastError = fmt.Sprintf("automatic recovery failed: %s", resumeErr)
		failureBody := ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Blocked",
			Emoji:      "🧱",
			Percent:    92,
			ETAMinutes: 10,
			Items: []string{
				fmt.Sprintf("Vigilante rebuilt the local worktree for PR #%d on `%s`.", pr.Number, session.Branch),
				fmt.Sprintf("Automatic resume still hit `%s` while continuing `%s`.", fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"), fallbackText(previousStage, "pr_maintenance")),
				"Next step: inspect the new blocker and use manual resume only after it is actually resolved.",
			},
			Tagline: "Clean slate, real blocker.",
		})
		if commentErr := a.commentBlockedIssue(ctx, session, failureBody, autoRecoverySource); commentErr != nil {
			a.logger.Error("auto recovery blocked comment failed", "repo", session.Repo, "issue", session.IssueNumber, "pr", pr.Number, "err", commentErr)
		}
		return resumeErr
	}

	clearBlockedState(session, a.clock(), autoRecoverySource)
	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Recovered",
		Emoji:      "🫡",
		Percent:    95,
		ETAMinutes: 3,
		Items: []string{
			fmt.Sprintf("Vigilante auto-recovered the stale `%s` block on `%s` after `%s` of inactivity.", fallbackText(previousKind, "dirty_worktree"), session.Branch, timeout),
			fmt.Sprintf("The local worktree was rebuilt from the latest committed state of PR #%d on the existing branch `%s`.", pr.Number, session.Branch),
			fmt.Sprintf("Next step: `%s` resumed without creating a replacement PR.", fallbackText(previousStage, "pr_maintenance")),
		},
		Tagline: "Same branch, cleaner footing.",
	})
	if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "resume", autoRecoverySource); err != nil {
		return err
	}
	a.logger.Info("blocked session auto recovery complete", "repo", session.Repo, "issue", session.IssueNumber, "branch", session.Branch, "pr", pr.Number, "stage", previousStage)
	return nil
}

func stalledSessionThreshold() time.Duration {
	raw := strings.TrimSpace(os.Getenv("VIGILANTE_STALLED_SESSION_THRESHOLD"))
	if raw == "" {
		return defaultStalledSessionThreshold
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return defaultStalledSessionThreshold
	}
	return parsed
}

func isStalledSession(session state.Session, now time.Time, threshold time.Duration) (bool, string) {
	if _, err := os.Stat(session.WorktreePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, "worktree path is missing"
		}
	}

	lastActivity := sessionLivenessTime(session)
	if lastActivity.IsZero() {
		return true, "session has no recorded heartbeat"
	}
	if now.Sub(lastActivity) < threshold {
		return false, ""
	}
	if session.ProcessID > 0 {
		return true, fmt.Sprintf("process %d is not running and the session has been idle since %s", session.ProcessID, lastActivity.Format(time.RFC3339))
	}
	return true, fmt.Sprintf("no active process is recorded and the session has been idle since %s", lastActivity.Format(time.RFC3339))
}

func sessionLivenessTime(session state.Session) time.Time {
	for _, raw := range []string{session.LastHeartbeatAt, session.StartedAt} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, raw)
		if err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func sessionActivityTime(session state.Session) time.Time {
	for _, raw := range []string{session.LastHeartbeatAt, session.UpdatedAt, session.StartedAt} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, raw)
		if err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func latestWorktreeActivity(path string) (time.Time, error) {
	if strings.TrimSpace(path) == "" {
		return time.Time{}, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}

	latest := info.ModTime().UTC()
	err = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime().UTC()
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return latest, nil
}

func sessionProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	return err == nil
}

func rebaseChangedHistory(output string) bool {
	text := strings.ToLower(strings.TrimSpace(output))
	return text != "" && !strings.Contains(text, "up to date")
}

func isRebaseConflict(output string, err error) bool {
	text := strings.ToLower(strings.TrimSpace(output + "\n" + err.Error()))
	return strings.Contains(text, "conflict") || strings.Contains(text, "could not apply")
}

func shouldCommentMaintenanceFailure(session state.Session, err error) bool {
	return strings.TrimSpace(session.LastMaintenanceError) != strings.TrimSpace(err.Error())
}

func summarizeMaintenanceError(err error) string {
	return summarizeText(err.Error())
}

func automergeWaitReason(pr ghcli.PullRequest) string {
	if pr.IsDraft {
		return fmt.Sprintf("automerge waiting for PR #%d to leave draft state", pr.Number)
	}

	switch strings.TrimSpace(pr.ReviewDecision) {
	case "CHANGES_REQUESTED":
		return fmt.Sprintf("automerge waiting for review changes on PR #%d", pr.Number)
	case "REVIEW_REQUIRED":
		return fmt.Sprintf("automerge waiting for required reviews on PR #%d", pr.Number)
	}

	checkState := requiredChecksState(pr.StatusCheckRollup)
	switch checkState {
	case "pending":
		return fmt.Sprintf("automerge waiting for required checks on PR #%d", pr.Number)
	case "failing":
		return fmt.Sprintf("automerge waiting for required checks to pass on PR #%d", pr.Number)
	}

	switch strings.TrimSpace(pr.MergeStateStatus) {
	case "", "CLEAN":
		return ""
	case "BLOCKED":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: blocked", pr.Number)
	case "BEHIND":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: branch is behind base", pr.Number)
	case "DIRTY":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: merge conflicts detected", pr.Number)
	case "DRAFT":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: pull request is draft", pr.Number)
	case "HAS_HOOKS":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: pre-merge hooks still pending", pr.Number)
	case "UNKNOWN", "UNSTABLE":
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: state %s", pr.Number, strings.ToLower(pr.MergeStateStatus))
	default:
		return fmt.Sprintf("automerge waiting for GitHub mergeability on PR #%d: state %s", pr.Number, strings.ToLower(pr.MergeStateStatus))
	}
}

func pullRequestNeedsConflictResolution(pr ghcli.PullRequest) bool {
	if strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
}

func updatePullRequestTrackingFromLookup(session *state.Session, pr ghcli.PullRequest) {
	session.PullRequestNumber = pr.Number
	session.PullRequestURL = strings.TrimSpace(pr.URL)
	session.PullRequestState = strings.TrimSpace(pr.State)
	session.PullRequestHeadBranch = strings.TrimSpace(session.Branch)
	if baseRef := strings.TrimSpace(pr.BaseRefName); baseRef != "" {
		session.PullRequestBaseBranch = baseRef
	} else {
		session.PullRequestBaseBranch = pullRequestBaseBranch(*session)
	}
	if pr.MergedAt != nil {
		session.PullRequestMergedAt = pr.MergedAt.UTC().Format(time.RFC3339)
	}
}

func pullRequestCountsAsCompletedImplementation(pr ghcli.PullRequest) bool {
	return strings.EqualFold(strings.TrimSpace(pr.State), "OPEN") || pr.MergedAt != nil
}

func updatePullRequestMaintenanceSnapshot(session *state.Session, pr ghcli.PullRequest) string {
	updatePullRequestTrackingFromLookup(session, pr)
	if pr.MergedAt == nil {
		session.PullRequestMergedAt = ""
	}
	session.PullRequestMergeable = strings.TrimSpace(pr.Mergeable)
	session.PullRequestMergeStateStatus = strings.TrimSpace(pr.MergeStateStatus)
	session.PullRequestReviewDecision = strings.TrimSpace(pr.ReviewDecision)
	session.PullRequestChecksState = requiredChecksState(pr.StatusCheckRollup)
	session.PullRequestStatusFingerprint = pullRequestStatusFingerprint(*session, pr)
	return session.PullRequestStatusFingerprint
}

func pullRequestBaseBranch(session state.Session) string {
	if baseBranch := strings.TrimSpace(session.PullRequestBaseBranch); baseBranch != "" {
		return baseBranch
	}
	baseBranch := strings.TrimSpace(session.BaseBranch)
	return baseBranch
}

func effectiveSessionBaseBranch(session state.Session, fallbackTarget state.WatchTarget) string {
	if baseBranch := pullRequestBaseBranch(session); baseBranch != "" {
		return baseBranch
	}
	if baseBranch := strings.TrimSpace(fallbackTarget.Branch); baseBranch != "" {
		return baseBranch
	}
	return "main"
}

// sessionProgressBaseBranch is the branch an issue session's work is measured
// against: the issue's stacked `Base branch:` directive first, then the usual
// effective base branch.
func sessionProgressBaseBranch(session state.Session, fallbackTarget state.WatchTarget) string {
	if branch := strings.TrimSpace(session.StackedBaseBranch); branch != "" {
		return branch
	}
	return effectiveSessionBaseBranch(session, fallbackTarget)
}

func watchTargetForSession(session state.Session, fallbackTarget state.WatchTarget) state.WatchTarget {
	target := state.WatchTarget{
		Path:           session.RepoPath,
		Repo:           session.Repo,
		BranchMode:     state.BranchModePinned,
		Branch:         effectiveSessionBaseBranch(session, fallbackTarget),
		ForkMode:       session.ForkMode,
		ForkOwner:      session.ForkOwner,
		PushRemote:     session.PushRemote,
		PushRepo:       session.PushRepo,
		Classification: fallbackTarget.Classification,
		Provider:       fallbackTarget.Provider,
		Labels:         fallbackTarget.Labels,
		Assignee:       fallbackTarget.Assignee,
		MaxParallel:    fallbackTarget.MaxParallel,
		IssueBackend:   fallbackText(session.IssueBackend, fallbackTarget.IssueBackend),
		IssueStage:     fallbackTarget.IssueStage,
		GitBackend:     fallbackText(session.GitBackend, fallbackTarget.GitBackend),
		PRBackend:      fallbackText(session.PRBackend, fallbackTarget.PRBackend),
		ProjectRef:     fallbackTarget.ProjectRef,
		// The watch target's profile wins; a one-off session, which has no
		// watch target, keeps the profile it was started with.
		AgentProfile: fallbackTarget.AgentProfile,
	}
	if fallbackTarget.Path == "" && fallbackTarget.AgentProfile == "" && !session.AgentProfileAuto {
		target.AgentProfile = session.AgentProfile
	}
	return target
}

func (a *App) fallbackWatchTargetForSession(session state.Session) state.WatchTarget {
	targets, err := a.state.LoadWatchTargets()
	if err == nil {
		if target, ok := findWatchTargetByRepo(targets, session.Repo); ok {
			return target
		}
	}
	profile := ""
	if !session.AgentProfileAuto {
		profile = session.AgentProfile
	}
	return state.WatchTarget{
		AgentProfile: profile,
		Path:         session.RepoPath,
		Repo:         session.Repo,
		BranchMode:   state.BranchModePinned,
		Branch:       strings.TrimSpace(session.BaseBranch),
		ForkMode:     session.ForkMode,
		ForkOwner:    session.ForkOwner,
		PushRemote:   session.PushRemote,
		PushRepo:     session.PushRepo,
	}
}

func pullRequestHeadSelector(session state.Session) string {
	branch := strings.TrimSpace(session.Branch)
	if branch == "" {
		return ""
	}
	if owner := strings.TrimSpace(session.ForkOwner); owner != "" && strings.TrimSpace(session.PushRemote) != "" && strings.TrimSpace(session.PushRemote) != "origin" {
		return owner + ":" + branch
	}
	return branch
}

func effectivePushRemoteForSession(session state.Session) string {
	if remote := strings.TrimSpace(session.PushRemote); remote != "" {
		return remote
	}
	if session.ForkMode {
		return forkmode.RemoteName
	}
	return "origin"
}

func pullRequestStatusFingerprint(session state.Session, pr ghcli.PullRequest) string {
	failingChecks := formatFailingChecksSummary(failingStatusChecks(pr.StatusCheckRollup))
	labels := pullRequestLabelNames(pr.Labels)
	parts := []string{
		fmt.Sprintf("pr:%d", pr.Number),
		"state:" + fallbackText(strings.TrimSpace(pr.State), "UNKNOWN"),
		"head:" + fallbackText(strings.TrimSpace(session.Branch), "UNKNOWN"),
		"base:" + pullRequestBaseBranch(session),
		"mergeable:" + fallbackText(strings.TrimSpace(pr.Mergeable), "UNKNOWN"),
		"merge_state:" + fallbackText(strings.TrimSpace(pr.MergeStateStatus), "UNKNOWN"),
		"review:" + fallbackText(strings.TrimSpace(pr.ReviewDecision), "UNKNOWN"),
		"checks:" + requiredChecksState(pr.StatusCheckRollup),
		"draft:" + fmt.Sprintf("%t", pr.IsDraft),
		"labels:" + strings.Join(labels, ","),
		"failing:" + failingChecks,
	}
	if pr.MergedAt != nil {
		parts = append(parts, "merged_at:"+pr.MergedAt.UTC().Format(time.RFC3339))
	}
	return strings.Join(parts, "|")
}

func pullRequestLabelNames(labels []ghcli.Label) []string {
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		name := strings.TrimSpace(label.Name)
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func shouldSkipConflictResolutionDispatch(prNumber int, previousMaintenanceError string, previousFingerprint string, currentFingerprint string) bool {
	if strings.TrimSpace(previousFingerprint) == "" || strings.TrimSpace(currentFingerprint) == "" {
		return false
	}
	if strings.TrimSpace(previousFingerprint) != strings.TrimSpace(currentFingerprint) {
		return false
	}
	return strings.TrimSpace(previousMaintenanceError) == fmt.Sprintf("conflict resolution dispatched for PR #%d; waiting for updated branch state", prNumber)
}

func requiredChecksState(checks []ghcli.StatusCheckRoll) string {
	if len(checks) == 0 {
		return "passing"
	}

	pending := false
	failing := false
	for _, check := range checks {
		state := strings.ToUpper(strings.TrimSpace(check.State))
		conclusion := strings.ToUpper(strings.TrimSpace(check.Conclusion))

		switch conclusion {
		case "ACTION_REQUIRED", "CANCELLED", "FAILURE", "STALE", "STARTUP_FAILURE", "TIMED_OUT":
			failing = true
		}

		switch state {
		case "", "COMPLETED", "SUCCESS":
		default:
			pending = true
		}

		if state == "COMPLETED" && conclusion == "" {
			pending = true
		}
	}

	if pending {
		return "pending"
	}
	if failing {
		return "failing"
	}
	return "passing"
}

func failingStatusChecks(checks []ghcli.StatusCheckRoll) []ghcli.StatusCheckRoll {
	failing := make([]ghcli.StatusCheckRoll, 0, len(checks))
	for _, check := range checks {
		switch strings.ToUpper(strings.TrimSpace(check.Conclusion)) {
		case "ACTION_REQUIRED", "CANCELLED", "FAILURE", "STALE", "STARTUP_FAILURE", "TIMED_OUT":
			failing = append(failing, check)
		}
	}
	sort.Slice(failing, func(i, j int) bool {
		return failingCheckName(failing[i]) < failingCheckName(failing[j])
	})
	return failing
}

func ciFailureFingerprint(prNumber int, headSHA string, checks []ghcli.StatusCheckRoll) string {
	parts := []string{fmt.Sprintf("pr:%d", prNumber), "head:" + fallbackText(strings.TrimSpace(headSHA), "unknown")}
	for _, check := range checks {
		parts = append(parts, strings.Join([]string{
			failingCheckName(check),
			strings.ToUpper(strings.TrimSpace(check.State)),
			strings.ToUpper(strings.TrimSpace(check.Conclusion)),
			strings.TrimSpace(check.StartedAt),
			strings.TrimSpace(check.CompletedAt),
			strings.TrimSpace(check.DetailsURL),
		}, ":"))
	}
	return strings.Join(parts, "|")
}

func ciObservationLabel(headSHA string) string {
	headSHA = strings.TrimSpace(headSHA)
	if len(headSHA) > 12 {
		headSHA = headSHA[:12]
	}
	return fallbackText(headSHA, "unknown-head")
}

func ciRemediationMadeNoProgress(session state.Session, now time.Time) bool {
	attemptedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(session.LastCIRemediationAttemptedAt))
	if err != nil {
		return false
	}
	return now.Sub(attemptedAt) >= ciRemediationNoProgressTimeout
}

func formatCIRemediationHistory(attempts []state.CIAttempt, failingChecks []ghcli.StatusCheckRoll) string {
	parts := make([]string, 0, len(attempts)+1)
	for index, attempt := range attempts {
		parts = append(parts, fmt.Sprintf("attempt %d: head=%s checks=%s at=%s", index+1, ciObservationLabel(attempt.HeadSHA), attempt.Checks, attempt.AttemptedAt))
	}
	parts = append(parts, "current failing checks: "+formatFailingChecksSummary(failingChecks))
	return strings.Join(parts, "; ")
}

func formatFailingChecksSummary(checks []ghcli.StatusCheckRoll) string {
	if len(checks) == 0 {
		return "unknown failing checks"
	}
	parts := make([]string, 0, len(checks))
	for _, check := range checks {
		parts = append(parts, fmt.Sprintf("%s (%s)", failingCheckName(check), strings.ToLower(fallbackText(strings.TrimSpace(check.Conclusion), "unknown"))))
	}
	return strings.Join(parts, ", ")
}

func failingCheckName(check ghcli.StatusCheckRoll) string {
	if name := strings.TrimSpace(check.Name); name != "" {
		return name
	}
	if context := strings.TrimSpace(check.Context); context != "" {
		return context
	}
	return "unnamed-check"
}

func summarizeText(text string) string {
	text = strings.TrimSpace(text)
	if len(text) > 400 {
		return text[:400]
	}
	return text
}

func resolveIssueProvider(target state.WatchTarget, issue ghcli.Issue) (string, string, error) {
	selected := strings.TrimSpace(target.Provider)
	if selected == "" {
		selected = provider.DefaultID
	}

	override, model, err := provider.ResolveIssueLabels(issue.Labels)
	if err != nil {
		return "", "", fmt.Errorf("issue #%d has conflicting provider labels: %w", issue.Number, err)
	}
	if override == "" {
		return selected, "", nil
	}
	return override, model, nil
}

func blockedIssueSessionForDispatchFailure(target state.WatchTarget, issue ghcli.Issue, selectedProvider string, err error, now time.Time) state.Session {
	session := newBlockedIssueSessionForDispatchFailure(target, issue, selectedProvider, err, now)
	// A failure that left a pooled worktree leased must keep its ownership on
	// record so cleanup can release exactly that allocation later.
	if held, ok := worktree.HeldAllocation(err); ok {
		session.WorktreePath = held.Path
		session.WorktreeLease = held.Lease
		if strings.TrimSpace(held.Branch) != "" {
			session.Branch = held.Branch
		}
	}
	return session
}

func newBlockedIssueSessionForDispatchFailure(target state.WatchTarget, issue ghcli.Issue, selectedProvider string, err error, now time.Time) state.Session {
	session := state.Session{
		RepoPath:     target.Path,
		Repo:         target.Repo,
		Provider:     selectedProvider,
		IssueBackend: target.EffectiveIssueBackend(),
		GitBackend:   target.EffectiveGitBackend(),
		PRBackend:    target.EffectivePRBackend(),
		IssueNumber:  issue.Number,
		IssueTitle:   issue.Title,
		IssueURL:     issue.URL,
		BaseBranch:   target.Branch,
		Branch:       worktree.IssueBranchName(issue.Number, issue.Title),
		WorktreePath: worktree.IssueWorktreePath(target.Path, issue.Number),
		ForkMode:     target.ForkMode,
		ForkOwner:    target.ForkOwner,
		UpstreamRepo: target.UpstreamRepo,
		PushRemote:   target.EffectivePushRemote(),
		PushRepo:     target.PushRepo,
		Status:       state.SessionStatusFailed,
		StartedAt:    now.Format(time.RFC3339),
		UpdatedAt:    now.Format(time.RFC3339),
		LastError:    err.Error(),
	}
	markSessionBlocked(&session, "issue_execution", classifyBlockedReason("issue_execution", "git worktree add", err), now)
	session.LastError = err.Error()
	session.UpdatedAt = now.Format(time.RFC3339)
	return session
}

func (a *App) recordSessionFailure(session *state.Session, stage string, operation string, err error) {
	if errors.Is(err, environment.ErrGitHubDeferred) {
		return
	}
	previous := session.Status
	markSessionBlocked(session, stage, classifyBlockedReason(stage, operation, err), a.clock())
	session.LastError = err.Error()
	session.UpdatedAt = a.clock().Format(time.RFC3339)
	a.emitSessionTransition(previous, *session, stage)
}

func classifyBlockedReason(stage string, operation string, err error) state.BlockedReason {
	blocked := blocking.Classify(stage, operation, err.Error(), summarizeMaintenanceError(err))
	telemetry.CaptureDownstreamRateLimit(stage, operation, blocked, err.Error())
	return blocked
}

func markSessionBlocked(session *state.Session, stage string, blocked state.BlockedReason, now time.Time) {
	session.Status = state.SessionStatusBlocked
	session.BlockedAt = now.Format(time.RFC3339)
	session.BlockedStage = stage
	session.BlockedReason = blocked
	session.RetryPolicy = "paused"
	session.ResumeRequired = true
	session.ResumeHint = fmt.Sprintf("vigilante resume --repo %s --issue %d", session.Repo, session.IssueNumber)
	session.ProcessID = 0
}

func clearBlockedState(session *state.Session, now time.Time, source string) {
	if session.Status != state.SessionStatusIncomplete {
		session.Status = state.SessionStatusSuccess
	}
	session.BlockedAt = ""
	session.BlockedReason = state.BlockedReason{}
	session.BlockedStage = ""
	session.RetryPolicy = ""
	session.ResumeAfter = ""
	session.ResumeRequired = false
	session.ResumeHint = ""
	session.RecoveredAt = now.Format(time.RFC3339)
	session.UpdatedAt = session.RecoveredAt
	session.LastError = ""
	session.LastMaintenanceError = ""
	session.LastCIRemediationFingerprint = ""
	session.LastCIRemediationAttemptedAt = ""
	session.CIRemediationAttempts = nil
	session.LastResumeSource = source
	clearBlockedCommentState(session)
	session.LastResumeFailureFingerprint = ""
	session.LastResumeFailureCommentedAt = ""
	session.LastDispatchFailureFingerprint = ""
	session.LastDispatchFailureCommentedAt = ""
}

func (a *App) processGitHubIterationRequestsForTarget(ctx context.Context, target state.WatchTarget, snap *state.SessionSnapshot, sessions []state.Session, issueCache scanIssueDetailsCache) ([]state.Session, int, error) {
	started := 0
	needsSave := false
	for i := range sessions {
		session := &sessions[i]
		if !commentPollDue(ctx, *session) {
			continue
		}
		if session.Repo != target.Repo {
			continue
		}
		if !sessionSupportsIteration(*session) {
			continue
		}

		comments, err := a.collectSessionComments(ctx, *session, "iteration")
		if err != nil {
			a.logger.Error("iteration comment lookup failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			needsSave = true
			continue
		}

		comment := ghcli.FindIterationComment(comments, session.LastIterationCommentID, session.LastIterationCommentAt)
		if comment == nil {
			continue
		}

		// Issue details are only needed once a candidate command exists; reading
		// them for every due session was a REST request per session per sweep.
		details, err := a.loadSessionIssueDetails(ctx, issueCache, session)
		if err != nil {
			if errors.Is(err, errIssueLookupBackoff) {
				continue
			}
			if ghcli.IsIssueUnavailableError(err) {
				a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
				needsSave = true
				continue
			}
			a.logger.Error("iteration issue details failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
			session.LastError = err.Error()
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			needsSave = true
			continue
		}

		assignees := assigneeLogins(details.Assignees)
		if !loginMatchesAssignee(comment.User.Login, assignees) {
			session.LastIterationCommentID = comment.ID
			session.LastIterationCommentAt = comment.CreatedAt.UTC().Format(time.RFC3339)
			session.UpdatedAt = a.clock().Format(time.RFC3339)
			body := ghcli.FormatProgressComment(ghcli.ProgressComment{
				Stage:      "Iteration Ignored",
				Emoji:      "🛂",
				Percent:    100,
				ETAMinutes: 1,
				Items: []string{
					fmt.Sprintf("Ignored the latest `@vigilanteai` iteration request from `@%s`.", fallbackText(comment.User.Login, "unknown")),
					"Only a current issue assignee can request another implementation iteration for this issue.",
					"Next step: ask an assignee to post the follow-up request if another pass is needed.",
				},
				Tagline: "Hands on the wheel, one driver at a time.",
			})
			if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "iteration_ignored", "github_comment"); err != nil {
				a.logger.Error("iteration rejection comment failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
				session.LastError = err.Error()
			}
			needsSave = true
			continue
		}

		if err := a.issueTrackerForSession(*session).AddCommentReaction(ctx, a.issueProjectForSession(*session), comment.ID, "eyes"); err != nil {
			a.logger.Error("iteration reaction failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
		}

		iterationComments := ghcli.AssigneeIterationComments(comments, assignees)
		issue := ghcli.Issue{
			Number: session.IssueNumber,
			Title:  fallbackText(details.Title, session.IssueTitle),
			URL:    fallbackText(details.URL, session.IssueURL),
			Labels: details.Labels,
		}
		previous := *session
		updated, err := a.dispatchIssueSession(ctx, target, issue, session.Provider, previous, strings.TrimSpace(details.Body), buildIterationPromptContext(iterationComments), comment)
		if err != nil {
			if updated.IssueNumber == 0 {
				updated = previous
			}
			updated.LastIterationCommentID = comment.ID
			updated.LastIterationCommentAt = comment.CreatedAt.UTC().Format(time.RFC3339)
			updated.UpdatedAt = a.clock().Format(time.RFC3339)
			a.commentDispatchFailure(ctx, previous, &updated, "iteration_dispatch")
			sessions = upsertSession(sessions, updated)
			needsSave = true
			a.emitSessionTransition(previous.Status, updated, "iteration_dispatch")
			a.syncSessionIssueLabelsBestEffort(ctx, &updated, nil, nil, issueCache)
			a.logger.Error("iteration dispatch failed", "repo", session.Repo, "issue", session.IssueNumber, "comment", comment.ID, "err", err)
			continue
		}

		sessions = upsertSession(sessions, updated)
		committed, commitErr := a.commitSessions(snap, sessions, "iteration")
		if commitErr != nil {
			if updated.WorktreeLease != nil && (previous.WorktreeLease == nil || previous.WorktreeLease.ID != updated.WorktreeLease.ID) {
				a.releaseUnrecordedWorktree(ctx, updated.Repo, updated.RepoPath, worktree.Worktree{Path: updated.WorktreePath, Lease: updated.WorktreeLease}, commitErr)
			}
			return sessions, started, commitErr
		}
		sessions = committed
		needsSave = false
		a.emitSessionTransition(previous.Status, updated, "iteration_dispatch")
		a.syncSessionIssueLabelsBestEffort(ctx, &updated, nil, nil, issueCache)
		a.launchIssueSession(ctx, target, issue, updated)
		started++
	}
	if !needsSave {
		return sessions, started, nil
	}
	sessions, err := a.commitSessions(snap, sessions, "iteration")
	return sessions, started, err
}

func sessionSupportsIteration(session state.Session) bool {
	if session.CleanupCompletedAt != "" || session.MonitoringStoppedAt != "" {
		return false
	}
	switch session.Status {
	case state.SessionStatusRunning, state.SessionStatusResuming:
		return false
	case state.SessionStatusBlocked, state.SessionStatusSuccess, state.SessionStatusIncomplete, state.SessionStatusFailed:
		return true
	case state.SessionStatusClosed:
		return false
	default:
		return false
	}
}

func assigneeLogins(assignees []ghcli.IssueUserRef) []string {
	logins := make([]string, 0, len(assignees))
	for _, assignee := range assignees {
		if login := strings.TrimSpace(assignee.Login); login != "" {
			logins = append(logins, login)
		}
	}
	return logins
}

func loginMatchesAssignee(login string, assignees []string) bool {
	login = strings.TrimSpace(strings.ToLower(login))
	if login == "" {
		return false
	}
	for _, assignee := range assignees {
		if login == strings.ToLower(strings.TrimSpace(assignee)) {
			return true
		}
	}
	return false
}

func buildIterationPromptContext(comments []ghcli.IssueComment) string {
	if len(comments) == 0 {
		return ""
	}
	var lines []string
	latest := comments[len(comments)-1]
	lines = append(lines,
		"Iteration context for this pass:",
		"The latest qualifying assignee `@vigilanteai` comment is the primary focus for this implementation pass.",
		"",
		"Primary focus comment:",
		fmt.Sprintf("- Author: @%s", fallbackText(latest.User.Login, "unknown")),
		fmt.Sprintf("- Created at: %s", latest.CreatedAt.UTC().Format(time.RFC3339)),
		"- Body:",
		strings.TrimSpace(latest.Body),
	)
	if len(comments) > 1 {
		lines = append(lines, "", "Earlier assignee `@vigilanteai` comments for background:")
		for i := 0; i < len(comments)-1; i++ {
			lines = append(lines,
				fmt.Sprintf("%d. @%s at %s", i+1, fallbackText(comments[i].User.Login, "unknown"), comments[i].CreatedAt.UTC().Format(time.RFC3339)),
				strings.TrimSpace(comments[i].Body),
			)
		}
	}
	return strings.Join(lines, "\n")
}

func (a *App) dispatchIssueSession(ctx context.Context, target state.WatchTarget, issue ghcli.Issue, selectedProvider string, previous state.Session, issueBody string, iterationContext string, triggeringComment *ghcli.IssueComment) (state.Session, error) {
	target, err := a.prepareExecutionTarget(ctx, target)
	if err != nil {
		return blockedIssueSessionForDispatchFailure(target, issue, selectedProvider, err, a.clock()), err
	}

	// When an iteration request targets an already-existing worktree, try to
	// reuse it before calling CreateIssueWorktree. CreateIssueWorktree treats a
	// stale on-disk worktree as something to remove, which is the wrong
	// instinct for iterations — the previous run left commits there that we
	// want to keep. Reuse first; only if reuse refuses do we fall through to
	// the fresh-creation path, which will surface the real unsafe-reuse error
	// instead of a generic "remove stale worktree" failure.
	if triggeringComment != nil {
		expectedPath := iterationWorktreePath(target, issue.Number, previous)
		if info, statErr := os.Stat(expectedPath); statErr == nil && info.IsDir() {
			reused, reuseErr := reuseExistingIterationSession(target, issue, selectedProvider, previous, issueBody, iterationContext, triggeringComment, a.clock())
			if reuseErr == nil {
				a.logger.Info("iteration dispatch reusing existing worktree", "repo", target.Repo, "issue", issue.Number, "path", reused.WorktreePath, "branch", reused.Branch)
				return reused, nil
			}
			return blockedIssueSessionForDispatchFailure(target, issue, selectedProvider, reuseErr, a.clock()), reuseErr
		}
	}

	wt, err := a.createIssueWorktree(ctx, target, issue.Number, issue.Title, previous, strings.TrimSpace(previous.Repo) != "")
	if err != nil {
		if triggeringComment != nil && strings.Contains(strings.ToLower(err.Error()), "worktree already exists") {
			reused, reuseErr := reuseExistingIterationSession(target, issue, selectedProvider, previous, issueBody, iterationContext, triggeringComment, a.clock())
			if reuseErr == nil {
				a.logger.Info("iteration dispatch reusing existing worktree", "repo", target.Repo, "issue", issue.Number, "path", reused.WorktreePath, "branch", reused.Branch)
				return reused, nil
			}
			err = reuseErr
		}
		return blockedIssueSessionForDispatchFailure(target, issue, selectedProvider, err, a.clock()), err
	}
	a.logger.Info("scan repo worktree ready", "repo", target.Repo, "issue", issue.Number, "path", wt.Path, "branch", wt.Branch, "reused_remote", wt.ReusedRemoteBranch != "")

	diffSummary := ""
	if strings.TrimSpace(wt.ReusedRemoteBranch) != "" {
		diffSummary, err = summarizeIssueBranchDiff(ctx, a.env.Runner, target.Path, target.Branch, wt.Branch)
		if err != nil {
			if cleanupErr := worktree.CleanupAllocationArtifacts(ctx, a.env.Runner, target.Path, wt.Path, wt.Lease, []string{wt.Branch}); cleanupErr != nil {
				a.logger.Error("reused remote issue branch cleanup failed", "repo", target.Repo, "issue", issue.Number, "branch", wt.Branch, "worktree", wt.Path, "err", cleanupErr)
			}
			blocked := blockedIssueSessionForDispatchFailure(target, issue, selectedProvider, fmt.Errorf("analyze reused remote issue branch %q against %q: %w", wt.Branch, target.Branch, err), a.clock())
			blocked.Branch = wt.Branch
			blocked.BaseBranch = target.Branch
			blocked.WorktreePath = wt.Path
			blocked.WorktreeLease = wt.Lease
			blocked.ReusedRemoteBranch = wt.ReusedRemoteBranch
			return blocked, err
		}
		a.logger.Info("scan repo reused remote issue branch", "repo", target.Repo, "issue", issue.Number, "branch", wt.Branch, "base", target.Branch, "diff", summarizeText(diffSummary))
	}

	now := a.clock().Format(time.RFC3339)
	session := previous
	session.RepoPath = target.Path
	session.Repo = target.Repo
	session.Provider = selectedProvider
	session.IssueNumber = issue.Number
	session.IssueTitle = issue.Title
	session.IssueBody = strings.TrimSpace(issueBody)
	session.IssueURL = issue.URL
	session.BaseBranch = target.Branch
	session.StackedBaseBranch = issuerunner.ParseBaseBranchDirective(issueBody)
	issuerunner.ResetIncompleteRerunTracking(&session)
	session.Branch = wt.Branch
	session.WorktreePath = wt.Path
	session.WorktreeLease = wt.Lease
	session.ForkMode = target.ForkMode
	session.ForkOwner = target.ForkOwner
	session.UpstreamRepo = target.UpstreamRepo
	session.PushRemote = target.EffectivePushRemote()
	session.PushRepo = target.PushRepo
	session.ReusedRemoteBranch = wt.ReusedRemoteBranch
	session.BranchDiffSummary = diffSummary
	session.Status = state.SessionStatusRunning
	session.ProcessID = os.Getpid()
	session.StartedAt = now
	session.LastHeartbeatAt = now
	session.EndedAt = ""
	session.UpdatedAt = now
	session.LastError = ""
	session.IterationPromptContext = strings.TrimSpace(iterationContext)
	session.IterationInProgress = triggeringComment != nil
	if triggeringComment != nil {
		session.LastIterationCommentID = triggeringComment.ID
		session.LastIterationCommentAt = triggeringComment.CreatedAt.UTC().Format(time.RFC3339)
	}

	// Mark the session for sandbox execution when the watch target or
	// service config has sandbox mode enabled.
	if target.SandboxMode || a.isSandboxEnabled() {
		session.SandboxMode = true
	}

	return session, nil
}

// isSandboxEnabled checks the service config for sandbox mode.
func (a *App) isSandboxEnabled() bool {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		return false
	}
	return config.IsSandboxEnabled()
}

func reuseExistingIterationSession(target state.WatchTarget, issue ghcli.Issue, selectedProvider string, previous state.Session, issueBody string, iterationContext string, triggeringComment *ghcli.IssueComment, now time.Time) (state.Session, error) {
	expectedPath := iterationWorktreePath(target, issue.Number, previous)
	if strings.TrimSpace(previous.WorktreePath) != expectedPath {
		return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: existing worktree state points to %q instead of %q", issue.Number, strings.TrimSpace(previous.WorktreePath), expectedPath)
	}
	if info, err := os.Stat(expectedPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: expected existing worktree path %s is missing", issue.Number, expectedPath)
		}
		return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: inspect worktree path %s: %w", issue.Number, expectedPath, err)
	} else if !info.IsDir() {
		return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: existing worktree path %s is not a directory", issue.Number, expectedPath)
	}

	branch := strings.TrimSpace(previous.Branch)
	if branch == "" {
		return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: existing session branch is empty", issue.Number)
	}
	legacyPrefix := worktree.LegacyIssueBranchName(issue.Number)
	if !strings.HasPrefix(branch, legacyPrefix) {
		return state.Session{}, fmt.Errorf("iteration reuse refused for issue #%d: existing branch %q does not match %q", issue.Number, branch, legacyPrefix)
	}

	timestamp := now.Format(time.RFC3339)
	session := previous
	session.RepoPath = target.Path
	session.Repo = target.Repo
	session.Provider = selectedProvider
	session.IssueNumber = issue.Number
	session.IssueTitle = issue.Title
	session.IssueBody = strings.TrimSpace(issueBody)
	session.IssueURL = issue.URL
	session.BaseBranch = target.Branch
	session.StackedBaseBranch = issuerunner.ParseBaseBranchDirective(issueBody)
	issuerunner.ResetIncompleteRerunTracking(&session)
	session.Branch = branch
	session.WorktreePath = expectedPath
	session.Status = state.SessionStatusRunning
	session.ProcessID = os.Getpid()
	session.StartedAt = timestamp
	session.LastHeartbeatAt = timestamp
	session.EndedAt = ""
	session.UpdatedAt = timestamp
	session.LastError = ""
	session.BlockedAt = ""
	session.BlockedStage = ""
	session.BlockedReason = state.BlockedReason{}
	session.RetryPolicy = ""
	session.ResumeAfter = ""
	session.ResumeRequired = false
	session.ResumeHint = ""
	session.IterationPromptContext = strings.TrimSpace(iterationContext)
	session.IterationInProgress = true
	session.LastResumeSource = ""
	session.LastResumeCommentAt = ""
	clearBlockedCommentState(&session)
	session.LastResumeFailureFingerprint = ""
	session.LastResumeFailureCommentedAt = ""
	session.LastDispatchFailureFingerprint = ""
	session.LastDispatchFailureCommentedAt = ""
	session.LastIterationCommentID = triggeringComment.ID
	session.LastIterationCommentAt = triggeringComment.CreatedAt.UTC().Format(time.RFC3339)
	return session, nil
}

func (a *App) syncQueuedIssueLabelsBestEffort(ctx context.Context, repo string, issueNumber int) {
	if err := a.syncIssueManagedLabels(ctx, repo, issueNumber, []string{labelQueued}, nil, nil); err != nil {
		a.logger.Error("issue label sync failed", "repo", repo, "issue", issueNumber, "err", err)
	}
}

func (a *App) syncSessionIssueLabelsBestEffort(ctx context.Context, session *state.Session, pr *ghcli.PullRequest, issueDetails *ghcli.IssueDetails, issueCache scanIssueDetailsCache) {
	if session == nil {
		return
	}
	if err := a.syncSessionIssueLabels(ctx, session, pr, issueDetails, issueCache); err != nil {
		a.logger.Error("session label sync failed", "repo", session.Repo, "issue", session.IssueNumber, "status", session.Status, "err", err)
	}
}

func (a *App) syncSessionIssueLabels(ctx context.Context, session *state.Session, pr *ghcli.PullRequest, issueDetails *ghcli.IssueDetails, issueCache scanIssueDetailsCache) error {
	if session == nil || strings.TrimSpace(session.Repo) == "" || session.IssueNumber <= 0 {
		return nil
	}
	if session.Status != state.SessionStatusClosed && pr == nil && session.PullRequestNumber > 0 && strings.TrimSpace(session.PullRequestMergedAt) == "" {
		details, err := a.prManager.GetPullRequestDetails(ctx, session.Repo, session.PullRequestNumber)
		if err == nil {
			pr = details
		}
	}
	if pr != nil && pr.MergedAt == nil && pr.Number > 0 && len(pr.Labels) == 0 && pr.ReviewDecision == "" && !pr.IsDraft && pr.MergeStateStatus == "" && len(pr.StatusCheckRollup) == 0 {
		details, err := a.prManager.GetPullRequestDetails(ctx, session.Repo, pr.Number)
		if err == nil {
			pr = details
		}
	}
	labels := sessionManagedLabels(*session, pr)
	if session.Status == state.SessionStatusIncomplete {
		if issueDetails == nil {
			details, err := a.loadIssueDetailsForScan(ctx, issueCache, session.Repo, session.IssueNumber)
			if err != nil {
				if ghcli.IsIssueUnavailableError(err) {
					a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
					return nil
				}
				return err
			}
			issueDetails = details
		}
		// Keep a human- or agent-applied stop signal so the rerun loop sees it.
		if issueDetailsHaveLabel(issueDetails, labelBlocked) {
			labels = []string{labelBlocked}
		}
	}
	if err := a.syncIssueManagedLabels(ctx, session.Repo, session.IssueNumber, labels, issueDetails, issueCache); err != nil {
		if ghcli.IsIssueUnavailableError(err) {
			a.stopMonitoringUnavailableIssueSession(ctx, session, "issue_deleted", err)
			return nil
		}
		return err
	}
	return nil
}

func (a *App) syncIssueManagedLabels(ctx context.Context, repo string, issueNumber int, desired []string, issueDetails *ghcli.IssueDetails, issueCache scanIssueDetailsCache) error {
	if err := a.ensureRepositoryLabelsProvisioned(ctx, repo); err != nil {
		return err
	}
	if issueDetails == nil {
		details, err := a.loadIssueDetailsForScan(ctx, issueCache, repo, issueNumber)
		if err != nil {
			return err
		}
		issueDetails = details
	}
	toAdd, toRemove := ghcli.PlanIssueLabelSync(issueDetails.Labels, desired, managedIssueLabels)
	labelManager := a.labelManager
	project := repo
	if target, ok := a.watchTargetByRepo(repo); ok {
		labelManager = a.labelManagerForTarget(target)
		project = target.EffectiveProjectRef()
	}
	if err := labelManager.SyncWorkItemLabels(ctx, project, issueNumber, issueDetails.Labels, desired, managedIssueLabels); err != nil {
		return err
	}
	a.emitLabelSyncEvent(toAdd, toRemove)
	return nil
}

func (a *App) ensureRepositoryLabelsProvisioned(ctx context.Context, repo string) error {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil
	}

	a.repoLabelProvisioningMu.Lock()
	if a.repoLabelsProvisionedOnce[repo] {
		a.repoLabelProvisioningMu.Unlock()
		return nil
	}
	a.repoLabelProvisioningMu.Unlock()

	labels, err := ghcli.LoadRepositoryLabelSpecs()
	if err != nil {
		return fmt.Errorf("load Vigilante label manifest: %w", err)
	}
	labelManager := a.labelManager
	project := repo
	if target, ok := a.watchTargetByRepo(repo); ok {
		labelManager = a.labelManagerForTarget(target)
		project = target.EffectiveProjectRef()
	}
	if err := labelManager.EnsureProjectLabels(ctx, project, labels); err != nil {
		return fmt.Errorf("provision Vigilante labels for repo %s: %w", repo, err)
	}

	a.repoLabelProvisioningMu.Lock()
	a.repoLabelsProvisionedOnce[repo] = true
	a.repoLabelProvisioningMu.Unlock()
	return nil
}

func sessionManagedLabels(session state.Session, pr *ghcli.PullRequest) []string {
	stateLabel, interventionLabel := desiredSessionLabels(session, pr)
	labels := make([]string, 0, 3)
	if stateLabel != "" {
		labels = append(labels, stateLabel)
	}
	if session.IterationInProgress && (session.Status == state.SessionStatusRunning || session.Status == state.SessionStatusResuming || session.Status == state.SessionStatusBlocked) {
		labels = append(labels, labelIterating)
	}
	if interventionLabel != "" {
		labels = append(labels, interventionLabel)
	}
	return labels
}

func desiredSessionLabels(session state.Session, pr *ghcli.PullRequest) (string, string) {
	switch session.Status {
	case state.SessionStatusRunning, state.SessionStatusResuming:
		if session.Status == state.SessionStatusResuming && strings.TrimSpace(session.LastResumeSource) == autoRecoverySource {
			return labelRecovering, ""
		}
		return labelRunning, ""
	case state.SessionStatusBlocked:
		return labelBlocked, blockedInterventionLabel(session.BlockedReason)
	case state.SessionStatusClosed:
		return labelDone, blockedInterventionLabel(session.BlockedReason)
	case state.SessionStatusSuccess:
		if pr != nil && pr.MergedAt != nil {
			return labelDone, ""
		}
		if strings.TrimSpace(session.PullRequestMergedAt) != "" {
			return labelDone, ""
		}
		if session.PullRequestNumber <= 0 {
			return labelBlocked, ""
		}
		if pr != nil && shouldAwaitUserValidation(*pr) {
			return labelAwaitingUserValidation, ""
		}
		return labelReadyForReview, ""
	case state.SessionStatusIncomplete:
		// An incomplete session is waiting for an automatic rerun. Vigilante
		// never applies vigilante:blocked to it, so that label on an
		// incomplete issue is always a human or agent stop signal.
		return labelQueued, ""
	default:
		return "", ""
	}
}

func blockedInterventionLabel(reason state.BlockedReason) string {
	switch strings.TrimSpace(reason.Kind) {
	case "provider_auth", "provider_missing", "provider_quota", "provider_runtime_error":
		return labelNeedsProviderFix
	case "git_auth", "gh_auth", "dirty_worktree", "validation_failed":
		return labelNeedsGitFix
	case "unknown_operator_action_required", issuerunner.BlockedKindAgentDeclared, issuerunner.BlockedKindDependencyMissing,
		issuerunner.BlockedKindNoProgressRepeated, issuerunner.BlockedKindRerunLimit, issuerunner.BlockedKindIssueLabel:
		return labelNeedsHumanInput
	default:
		return ""
	}
}

func shouldAwaitUserValidation(pr ghcli.PullRequest) bool {
	if ghcli.HasAnyLabel(pr.Labels, automergeLabels...) {
		return false
	}
	if pr.IsDraft {
		return false
	}
	if strings.TrimSpace(pr.ReviewDecision) != "APPROVED" {
		return false
	}
	if requiredChecksState(pr.StatusCheckRollup) != "passing" {
		return false
	}
	switch strings.TrimSpace(pr.MergeStateStatus) {
	case "", "CLEAN":
		return true
	default:
		return false
	}
}

func blockedStateLabel(session state.Session) string {
	return blocking.StateLabel(session.BlockedReason.Kind)
}

func dispatchFailureOperation(stage string) string {
	if strings.TrimSpace(stage) == "dispatch" {
		return "git worktree add"
	}
	return "issue startup"
}

func dispatchFailureSummary(session state.Session) string {
	for _, text := range []string{session.BlockedReason.Summary, session.LastError, session.BlockedReason.Detail} {
		if summary := summarizeText(text); summary != "" {
			return summary
		}
	}
	return "Vigilante hit a local failure before implementation could proceed."
}

func dispatchFailureNextStep(session state.Session, stage string) string {
	resumeHint := fallbackText(session.ResumeHint, fmt.Sprintf("vigilante resume --repo %s --issue %d", session.Repo, session.IssueNumber))
	lower := strings.ToLower(strings.Join([]string{
		session.BlockedReason.Operation,
		session.BlockedReason.Summary,
		session.BlockedReason.Detail,
		session.LastError,
	}, "\n"))

	switch {
	case strings.Contains(lower, "worktree already exists"):
		return fmt.Sprintf("clean up the stale worktree with `vigilante cleanup --repo %s --issue %d`, then run `%s` or request resume from GitHub.", session.Repo, session.IssueNumber, resumeHint)
	case session.BlockedReason.Kind == "provider_auth":
		return fmt.Sprintf("re-authenticate the local `%s` runtime, then run `%s` or request resume from GitHub.", fallbackText(session.Provider, "coding-agent"), resumeHint)
	case session.BlockedReason.Kind == "provider_quota":
		return fmt.Sprintf("restore provider capacity for `%s`, then run `%s` or request resume from GitHub.", fallbackText(session.Provider, "coding-agent"), resumeHint)
	case session.BlockedReason.Kind == "provider_missing" || session.BlockedReason.Kind == "provider_runtime_error":
		return fmt.Sprintf("fix the local `%s` runtime, then run `%s` or request resume from GitHub.", fallbackText(session.Provider, "coding-agent"), resumeHint)
	case strings.TrimSpace(stage) == "dispatch":
		return fmt.Sprintf("fix the local worktree setup problem, then run `%s` or request resume from GitHub.", resumeHint)
	default:
		return fmt.Sprintf("fix the local startup problem, then run `%s` or request resume from GitHub.", resumeHint)
	}
}

func dispatchFailureFingerprint(session state.Session, stage string) string {
	return strings.Join([]string{
		stage,
		fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"),
		fallbackText(session.BlockedReason.Operation, dispatchFailureOperation(stage)),
		dispatchFailureSummary(session),
		strings.TrimSpace(session.Branch),
		strings.TrimSpace(session.WorktreePath),
	}, "|")
}

func maintenanceBlockedMessage(blocked state.BlockedReason, prNumber int, branch string) string {
	if blocked.Kind == "provider_quota" {
		return fmt.Sprintf("Vigilante could not keep PR #%d merge-ready on `%s` because the coding-agent account hit a usage or subscription limit.", prNumber, branch)
	}
	return fmt.Sprintf("Vigilante could not keep PR #%d merge-ready on `%s`.", prNumber, branch)
}

func resumePreflightBlockedMessage(blocked state.BlockedReason, branch string) string {
	if blocked.Kind == "provider_quota" {
		return fmt.Sprintf("Resume preflight stopped for `%s` because the coding-agent account hit a usage or subscription limit.", branch)
	}
	return fmt.Sprintf("Resume preflight did not pass for `%s`.", branch)
}

func resumeBlockedMessage(blocked state.BlockedReason, branch string) string {
	if blocked.Kind == "provider_quota" {
		return fmt.Sprintf("Resume stopped for `%s` because the coding-agent account hit a usage or subscription limit.", branch)
	}
	return fmt.Sprintf("Resume did not complete for `%s`.", branch)
}

func cleanupResultComment(session state.Session, cleanupErr error) string {
	if cleanupErr == nil && session.CleanupError == "" {
		return ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Cleanup Completed",
			Emoji:      "🧹",
			Percent:    100,
			ETAMinutes: 1,
			Items: []string{
				fmt.Sprintf("Removed the running Vigilante session for `%s`.", session.Branch),
				fmt.Sprintf("Cleanup source: `%s`.", session.LastCleanupSource),
				fmt.Sprintf("Local worktree artifacts were cleaned up at `%s` when present.", session.WorktreePath),
			},
			Tagline: "Leave no loose ends.",
		})
	}
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Cleanup Attempted",
		Emoji:      "🛠️",
		Percent:    100,
		ETAMinutes: 1,
		Items: []string{
			fmt.Sprintf("Removed the running-session blockage for `%s`.", session.Branch),
			fmt.Sprintf("Cleanup source: `%s`.", session.LastCleanupSource),
			fmt.Sprintf("Local artifact cleanup still needs attention: `%s`.", summarizeMaintenanceError(errors.New(fallbackText(session.CleanupError, "unknown cleanup error")))),
		},
		Tagline: "Progress over paralysis.",
	})
}

func inactiveBlockedCleanupComment(session state.Session, timeout time.Duration, cleanupErr error) string {
	if cleanupErr == nil && session.CleanupError == "" {
		return ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Inactive Blocked Session Cleaned Up",
			Emoji:      "🧹",
			Percent:    100,
			ETAMinutes: 1,
			Items: []string{
				fmt.Sprintf("No qualifying user comments, session updates, or worktree changes were detected for `%s` longer than `%s`.", session.Branch, timeout),
				"Vigilante cleaned up the local blocked-session artifacts conservatively.",
				"Next step: the issue is ready for a future redispatch in a fresh worktree.",
			},
			Tagline: "What is left idle grows loud.",
		})
	}
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Blocked",
		Emoji:      "🛠️",
		Percent:    85,
		ETAMinutes: 10,
		Items: []string{
			fmt.Sprintf("The blocked session on `%s` exceeded the inactivity timeout of `%s`.", session.Branch, timeout),
			fmt.Sprintf("Automatic local cleanup failed: `%s`.", summarizeMaintenanceError(errors.New(fallbackText(session.CleanupError, "unknown cleanup error")))),
			"Next step: fix the local cleanup problem before redispatching the issue.",
		},
		Tagline: "A knot is patient until you pull it.",
	})
}

func localCleanupResultComment(session state.Session) string {
	if session.CleanupError == "" {
		return ghcli.FormatProgressComment(ghcli.ProgressComment{
			Stage:      "Local Cleanup Completed",
			Emoji:      "🧹",
			Percent:    100,
			ETAMinutes: 1,
			Items: []string{
				"A local operator ran `vigilante cleanup` for this issue.",
				fmt.Sprintf("Result: succeeded. Removed the running Vigilante session for `%s`.", session.Branch),
				fmt.Sprintf("Local worktree artifacts were cleaned up at `%s` when present.", session.WorktreePath),
			},
			Tagline: "Operator action recorded.",
		})
	}
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Cleanup Attempted",
		Emoji:      "🛠️",
		Percent:    100,
		ETAMinutes: 1,
		Items: []string{
			"A local operator ran `vigilante cleanup` for this issue.",
			fmt.Sprintf("Result: attempted. Removed the running-session blockage for `%s`.", session.Branch),
			fmt.Sprintf("Local artifact cleanup still needs attention: `%s`.", summarizeMaintenanceError(errors.New(fallbackText(session.CleanupError, "unknown cleanup error")))),
		},
		Tagline: "Operator action recorded.",
	})
}

func localCleanupNoopComment() string {
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Cleanup Checked",
		Emoji:      "🧭",
		Percent:    100,
		ETAMinutes: 1,
		Items: []string{
			"A local operator ran `vigilante cleanup` for this issue.",
			"Result: no-op. No running Vigilante session matched the request.",
			"Next step: run `vigilante list --running` locally if dispatch still looks blocked.",
		},
		Tagline: "Operator action recorded.",
	})
}

func localRedispatchStartedComment(session state.Session) string {
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Redispatch Started",
		Emoji:      "🚀",
		Percent:    15,
		ETAMinutes: 20,
		Items: []string{
			"A local operator ran `vigilante redispatch` for this issue.",
			fmt.Sprintf("Result: succeeded. Vigilante reset the local issue artifacts and started a fresh session on `%s`.", session.Branch),
			fmt.Sprintf("New worktree: `%s`.", session.WorktreePath),
		},
		Tagline: "Operator action recorded.",
	})
}

func localResumeSuccessComment(session state.Session, previousStage string, previousKind string) string {
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Resume Completed",
		Emoji:      "🫡",
		Percent:    92,
		ETAMinutes: 5,
		Items: []string{
			"A local operator ran `vigilante resume` for this issue.",
			fmt.Sprintf("Result: succeeded. The previous `%s` block was cleared for `%s`.", fallbackText(previousKind, "unknown_operator_action_required"), session.Branch),
			fmt.Sprintf("Next step: Vigilante resumed `%s` successfully.", fallbackText(previousStage, "issue_execution")),
		},
		Tagline: "Operator action recorded.",
	})
}

func localResumeFailureComment(session state.Session, previousStage string) string {
	diagnostic := deterministicResumeFailureDiagnostic(session, previousStage)
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Resume Failed",
		Emoji:      "🧱",
		Percent:    100,
		ETAMinutes: 1,
		Items: []string{
			"A local operator ran `vigilante resume` for this issue.",
			fmt.Sprintf("Result: failed. %s", diagnostic.Step),
			fmt.Sprintf("Failure type: `%s` (`%s`). %s", diagnostic.Classification, fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"), diagnostic.NextStep),
		},
		Tagline: "Operator action recorded.",
	})
}

func localResumeNoopComment() string {
	return ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Local Resume Checked",
		Emoji:      "🧭",
		Percent:    100,
		ETAMinutes: 1,
		Items: []string{
			"A local operator ran `vigilante resume` for this issue.",
			"Result: no-op. No blocked Vigilante session matched the request.",
			"Next step: run `vigilante list` locally to inspect the latest session state.",
		},
		Tagline: "Operator action recorded.",
	})
}

func (a *App) commentOnIssueBestEffort(ctx context.Context, repo string, issue int, body string, purpose string) {
	if err := a.commentOnIssue(ctx, repo, issue, body, "progress", purpose); err != nil {
		a.logger.Error(fmt.Sprintf("%s comment failed", purpose), "repo", repo, "issue", issue, "err", err)
	}
}

func summarizeIssueBranchDiff(ctx context.Context, runner environment.Runner, repoPath string, baseBranch string, issueBranch string) (string, error) {
	output, err := runner.Run(ctx, repoPath, "git", "diff", "--stat", baseBranch+"..."+issueBranch)
	if err != nil {
		return "", err
	}
	summary := strings.TrimSpace(output)
	if summary == "" {
		return fmt.Sprintf("No diff detected between `%s` and `%s`.", baseBranch, issueBranch), nil
	}
	return summarizeText(summary), nil
}

func shouldCommentStartupFailure(session state.Session) bool {
	return session.Status == state.SessionStatusFailed && strings.TrimSpace(session.LastError) != ""
}

func (a *App) commentDispatchFailure(ctx context.Context, previous state.Session, session *state.Session, stage string) {
	if session == nil || strings.TrimSpace(session.Repo) == "" || session.IssueNumber <= 0 {
		return
	}
	if session.BlockedReason == (state.BlockedReason{}) {
		session.BlockedReason = classifyBlockedReason("issue_execution", dispatchFailureOperation(stage), errors.New(fallbackText(session.LastError, "dispatch failed")))
	}

	fingerprint := dispatchFailureFingerprint(*session, stage)
	if fingerprint == previous.LastDispatchFailureFingerprint {
		session.LastDispatchFailureFingerprint = previous.LastDispatchFailureFingerprint
		session.LastDispatchFailureCommentedAt = previous.LastDispatchFailureCommentedAt
		a.logger.Info("dispatch/startup failure comment suppressed", "repo", session.Repo, "issue", session.IssueNumber, "fingerprint", fingerprint)
		return
	}

	body := ghcli.FormatDispatchFailureComment(ghcli.DispatchFailureComment{
		Stage:        stage,
		Summary:      dispatchFailureSummary(*session),
		Branch:       session.Branch,
		WorktreePath: session.WorktreePath,
		NextStep:     dispatchFailureNextStep(*session, stage),
	})
	if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "dispatch_failure", stage); err != nil {
		a.logger.Error("dispatch/startup failure comment failed", "repo", session.Repo, "issue", session.IssueNumber, "stage", stage, "err", err)
		return
	}

	session.LastDispatchFailureFingerprint = fingerprint
	session.LastDispatchFailureCommentedAt = a.clock().Format(time.RFC3339)
}

func fallbackText(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

type resumeFailureDiagnostic struct {
	Step           string `json:"step"`
	Why            string `json:"why"`
	Classification string `json:"classification"`
	NextStep       string `json:"next_step"`
}

func (a *App) commentResumeFailure(ctx context.Context, session *state.Session, previousStage string) error {
	fingerprint := resumeFailureFingerprint(*session)
	if fingerprint == session.LastResumeFailureFingerprint {
		a.logger.Info("resume failure comment suppressed", "repo", session.Repo, "issue", session.IssueNumber, "fingerprint", fingerprint)
		return nil
	}

	diagnostic, err := a.generateResumeFailureDiagnostic(ctx, *session, previousStage)
	if err != nil {
		a.logger.Error("resume failure diagnostic summary failed", "repo", session.Repo, "issue", session.IssueNumber, "err", err)
		diagnostic = deterministicResumeFailureDiagnostic(*session, previousStage)
	}

	body := ghcli.FormatProgressComment(ghcli.ProgressComment{
		Stage:      "Resume Blocked",
		Emoji:      "🧱",
		Percent:    90,
		ETAMinutes: 10,
		Items: []string{
			diagnostic.Step,
			diagnostic.Why,
			fmt.Sprintf("Failure type: `%s` (`%s`). %s", diagnostic.Classification, fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"), diagnostic.NextStep),
		},
		Tagline: "No mystery errors left behind.",
	})
	if err := a.commentOnIssue(ctx, session.Repo, session.IssueNumber, body, "resume_failure", previousStage); err != nil {
		return err
	}
	session.LastResumeFailureFingerprint = fingerprint
	session.LastResumeFailureCommentedAt = a.clock().Format(time.RFC3339)
	return nil
}

func (a *App) generateResumeFailureDiagnostic(ctx context.Context, session state.Session, previousStage string) (resumeFailureDiagnostic, error) {
	workdir := strings.TrimSpace(session.WorktreePath)
	if workdir == "" {
		workdir = session.RepoPath
	}
	selectedProvider, err := provider.Resolve(session.Provider)
	if err != nil {
		return resumeFailureDiagnostic{}, err
	}
	selectedProvider, err = provider.ForTarget(a.state, watchTargetForSession(session, a.fallbackWatchTargetForSession(session)), selectedProvider)
	if err != nil {
		return resumeFailureDiagnostic{}, err
	}
	invocation, err := buildResumeFailureSummaryInvocation(selectedProvider, workdir, buildResumeFailureSummaryPrompt(session, previousStage))
	if err != nil {
		return resumeFailureDiagnostic{}, err
	}
	invocation = provider.ApplyProfile(selectedProvider, invocation)
	output, err := provider.Run(ctx, a.env.Runner, invocation, nil)
	if err != nil {
		return resumeFailureDiagnostic{}, err
	}

	var diagnostic resumeFailureDiagnostic
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &diagnostic); err != nil {
		return resumeFailureDiagnostic{}, fmt.Errorf("parse resume diagnostic summary: %w", err)
	}
	if strings.TrimSpace(diagnostic.Step) == "" || strings.TrimSpace(diagnostic.Why) == "" || strings.TrimSpace(diagnostic.Classification) == "" || strings.TrimSpace(diagnostic.NextStep) == "" {
		return resumeFailureDiagnostic{}, errors.New("resume diagnostic summary missing required fields")
	}
	return diagnostic, nil
}

func buildResumeFailureSummaryInvocation(selectedProvider provider.Provider, workdir string, prompt string) (provider.Invocation, error) {
	switch selectedProvider.ID() {
	case provider.CodexID:
		return provider.Invocation{
			Name: "codex",
			Args: []string{
				"exec",
				"--cd", workdir,
				"--dangerously-bypass-approvals-and-sandbox",
				prompt,
			},
		}, nil
	case provider.GeminiID:
		return provider.Invocation{
			Dir:  workdir,
			Name: "gemini",
			Args: []string{
				"--prompt",
				prompt,
				"--yolo",
			},
		}, nil
	case provider.OpenCodeID:
		return provider.Invocation{
			Dir:  workdir,
			Name: "opencode",
			Args: []string{
				"run",
				"--dangerously-skip-permissions",
				prompt,
			},
		}, nil
	case provider.ClaudeID:
		fallthrough
	default:
		return provider.Invocation{
			Dir:  workdir,
			Name: "claude",
			Args: []string{
				"--print",
				"--dangerously-skip-permissions",
				prompt,
			},
		}, nil
	}
}

func buildResumeFailureSummaryPrompt(session state.Session, previousStage string) string {
	lines := []string{
		"You summarize failed Vigilante resume attempts for GitHub issue comments.",
		"Return only JSON with string fields: step, why, classification, next_step.",
		"Classification must be one of: transient, operator_fixable, provider_related.",
		"Keep every value concise, operator-facing, and under 140 characters. Do not use markdown.",
		fmt.Sprintf("Issue: #%d - %s", session.IssueNumber, fallbackText(session.IssueTitle, "unknown issue")),
		fmt.Sprintf("Branch: %s", fallbackText(session.Branch, "unknown branch")),
		fmt.Sprintf("Resume source: %s", fallbackText(session.LastResumeSource, "unknown")),
		fmt.Sprintf("Blocked stage before resume: %s", fallbackText(previousStage, "unknown")),
		fmt.Sprintf("Failed stage after resume: %s", fallbackText(session.BlockedStage, "unknown")),
		fmt.Sprintf("Failed operation: %s", fallbackText(session.BlockedReason.Operation, "resume")),
		fmt.Sprintf("Failure kind: %s", fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required")),
		fmt.Sprintf("Summary: %s", fallbackText(session.BlockedReason.Summary, summarizeText(session.LastError))),
		fmt.Sprintf("Detail: %s", fallbackText(session.BlockedReason.Detail, summarizeText(session.LastError))),
		fmt.Sprintf("Resume hint: %s", fallbackText(session.ResumeHint, fmt.Sprintf("vigilante resume --repo %s --issue %d", session.Repo, session.IssueNumber))),
	}
	return strings.Join(lines, "\n")
}

func deterministicResumeFailureDiagnostic(session state.Session, previousStage string) resumeFailureDiagnostic {
	stage := fallbackText(previousStage, fallbackText(session.BlockedStage, "issue_execution"))
	operation := fallbackText(session.BlockedReason.Operation, "resume")
	why := fallbackText(session.BlockedReason.Detail, fallbackText(session.BlockedReason.Summary, summarizeText(session.LastError)))
	if why == "" {
		why = "Vigilante could not verify a recoverable state for the blocked session."
	}
	return resumeFailureDiagnostic{
		Step:           fmt.Sprintf("Resume stopped while running `%s` to continue `%s` for `%s`.", operation, stage, fallbackText(session.Branch, "the blocked branch")),
		Why:            fmt.Sprintf("Why it failed: %s", why),
		Classification: resumeFailureClassification(session.BlockedReason.Kind),
		NextStep:       resumeFailureNextStep(session),
	}
}

func resumeFailureClassification(kind string) string {
	switch strings.TrimSpace(kind) {
	case "provider_auth", "provider_missing", "provider_runtime_error":
		return "provider_related"
	case "network_unreachable":
		return "transient"
	default:
		return "operator_fixable"
	}
}

func resumeFailureNextStep(session state.Session) string {
	hint := fallbackText(session.ResumeHint, fmt.Sprintf("vigilante resume --repo %s --issue %d", session.Repo, session.IssueNumber))
	switch strings.TrimSpace(session.BlockedReason.Kind) {
	case "provider_auth":
		return fmt.Sprintf("Re-authenticate the coding agent locally, then retry with `%s` or `@vigilanteai resume`.", hint)
	case "provider_missing":
		return fmt.Sprintf("Install or restore the coding agent runtime, then retry with `%s` or `@vigilanteai resume`.", hint)
	case "git_auth":
		return fmt.Sprintf("Restore git remote access, then retry with `%s` or `@vigilanteai resume`.", hint)
	case "gh_auth":
		return fmt.Sprintf("Refresh GitHub CLI authentication, then retry with `%s` or `@vigilanteai resume`.", hint)
	case "network_unreachable":
		return fmt.Sprintf("Retry once network access is stable, then run `%s` or comment `@vigilanteai resume` again.", hint)
	case "dirty_worktree":
		return fmt.Sprintf("Clean the worktree state, then retry with `%s` or `@vigilanteai resume`.", hint)
	case "validation_failed":
		return fmt.Sprintf("Fix the failing validation, then retry with `%s` or `@vigilanteai resume`.", hint)
	default:
		return fmt.Sprintf("Fix the blocker, then retry with `%s` or `@vigilanteai resume`.", hint)
	}
}

func resumeFailureFingerprint(session state.Session) string {
	return strings.Join([]string{
		fallbackText(session.BlockedStage, "unknown"),
		fallbackText(session.BlockedReason.Kind, "unknown_operator_action_required"),
		fallbackText(session.BlockedReason.Operation, "resume"),
		fallbackText(session.BlockedReason.Summary, ""),
		fallbackText(session.BlockedReason.Detail, ""),
		fallbackText(session.LastError, ""),
	}, "|")
}

func sessionKey(repo string, issue int) string {
	return fmt.Sprintf("%s#%d", repo, issue)
}

func (a *App) cancelRunningSession(repo string, issue int) {
	key := sessionKey(repo, issue)
	a.cancelMu.Lock()
	cancel := a.cancels[key]
	delete(a.cancels, key)
	a.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *App) clearSessionCancel(key string) {
	a.cancelMu.Lock()
	delete(a.cancels, key)
	a.cancelMu.Unlock()
}

func findSession(sessions []state.Session, repo string, issue int) (state.Session, bool) {
	for _, session := range sessions {
		if session.Repo == repo && session.IssueNumber == issue {
			return session, true
		}
	}
	return state.Session{}, false
}

func (a *App) ensureTooling(ctx context.Context, selectedProvider provider.Provider) error {
	for _, tool := range provider.RequiredToolset(selectedProvider) {
		if _, err := a.env.Runner.LookPath(tool); err != nil {
			return fmt.Errorf("%s is required: %w", tool, err)
		}
	}
	if err := provider.ValidateRuntimeCompatibility(ctx, a.env.Runner, selectedProvider); err != nil {
		return err
	}
	if _, err := a.env.Runner.Run(ctx, "", "gh", "auth", "status"); err != nil {
		return fmt.Errorf("gh authentication check failed: %w", err)
	}
	return nil
}

func (a *App) ensureIssueTrackerReady(ctx context.Context, issueBackend string) error {
	switch strings.TrimSpace(issueBackend) {
	case "", string(backend.BackendGitHub):
		return nil
	case string(backend.BackendLinear):
		if _, err := a.env.Runner.LookPath("linear"); err != nil {
			return fmt.Errorf("linear issue tracker requires the linear CLI to be installed and available on PATH: %w", err)
		}
		if _, err := a.env.Runner.Run(ctx, "", "linear", "auth", "whoami"); err != nil {
			return fmt.Errorf("linear issue tracker requires an authenticated Linear CLI session; run `linear auth login` and try again: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported issue tracker %q", issueBackend)
	}
}

func providerRuntimeTool(selectedProvider provider.Provider) string {
	tools := selectedProvider.RequiredTools()
	if len(tools) == 0 {
		return selectedProvider.ID()
	}
	return tools[0]
}

func configureFlagSet(fs *flag.FlagSet, usage func(w io.Writer)) {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		usage(fs.Output())
	}
}

func parseFlagSet(fs *flag.FlagSet, args []string, helpOut io.Writer) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(helpOut)
			fs.Usage()
			return errHelpHandled
		}
		return err
	}
	return nil
}

func isHelpToken(value string) bool {
	return value == "-h" || value == "--help"
}

func (a *App) runIssueCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		a.printIssueUsage(a.stderr)
		return errors.New("usage: vigilante issue <subcommand>")
	}
	if len(args) == 1 && isHelpToken(args[0]) {
		a.printIssueUsage(a.stdout)
		return nil
	}
	switch args[0] {
	case "create":
		return a.runIssueCreateCommand(ctx, args[1:])
	default:
		return fmt.Errorf("unknown issue subcommand %q", args[0])
	}
}

func (a *App) printIssueUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  vigilante issue create --repo <owner/name> [--provider value] <prompt...>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Use \"vigilante issue <subcommand> --help\" for subcommand-specific usage.")
}

func (a *App) runIssueCreateCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("issue create", flag.ContinueOnError)
	configureFlagSet(fs, func(w io.Writer) {
		fmt.Fprintln(w, "usage: vigilante issue create --repo <owner/name> [--provider value] <prompt...>")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Turn a free-form prompt into an implementation-ready issue using a coding")
		fmt.Fprintln(w, "agent and the vigilante-create-issue skill, then create the issue on the")
		fmt.Fprintln(w, "issue tracker configured for the target repository.")
		fmt.Fprintln(w)
		fs.SetOutput(w)
		fs.PrintDefaults()
	})
	repoSlug := fs.String("repo", "", "repository slug (owner/name)")
	selectedProvider := fs.String("provider", "", "coding agent provider override")
	if err := parseFlagSet(fs, args, a.stdout); err != nil {
		if errors.Is(err, errHelpHandled) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(*repoSlug) == "" {
		return errors.New("usage: vigilante issue create --repo <owner/name> [--provider value] <prompt...>\n\n--repo is required")
	}
	if fs.NArg() == 0 {
		return errors.New("usage: vigilante issue create --repo <owner/name> [--provider value] <prompt...>\n\nissue prompt is required")
	}
	prompt := strings.Join(fs.Args(), " ")
	return a.issueCreate(ctx, *repoSlug, strings.TrimSpace(*selectedProvider), prompt)
}

func (a *App) issueCreate(ctx context.Context, repoSlug string, providerOverride string, prompt string) error {
	targets, err := a.state.LoadWatchTargets()
	if err != nil {
		return fmt.Errorf("load watch targets: %w", err)
	}
	var target *state.WatchTarget
	for i := range targets {
		if strings.EqualFold(targets[i].Repo, repoSlug) {
			target = &targets[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("repository %q is not watched by Vigilante; register it with 'vigilante watch' first so the issue tracker can be resolved", repoSlug)
	}

	issueBackend := target.EffectiveIssueBackend()
	switch issueBackend {
	case "github", "linear":
		// supported
	default:
		return fmt.Errorf("unsupported issue backend %q for repository %s", issueBackend, repoSlug)
	}

	providerID := providerOverride
	if providerID == "" {
		providerID = target.Provider
	}
	selectedProvider, err := provider.Resolve(providerID)
	if err != nil {
		return err
	}
	selectedProvider, err = provider.ForTarget(a.state, *target, selectedProvider)
	if err != nil {
		return err
	}

	for _, tool := range provider.RequiredToolset(selectedProvider) {
		if _, err := a.env.Runner.LookPath(tool); err != nil {
			return fmt.Errorf("%s is required but not found: %w", tool, err)
		}
	}

	invocation, err := selectedProvider.BuildIssueCreateInvocation(provider.IssueCreateTask{
		Target: *target,
		Prompt: prompt,
	})
	if err != nil {
		return fmt.Errorf("build issue create invocation: %w", err)
	}

	fmt.Fprintf(a.stdout, "Creating issue on %s backend for %s using %s...\n", issueBackend, repoSlug, selectedProvider.DisplayName())

	output, err := provider.Run(ctx, a.env.Runner, invocation, nil)
	if err != nil {
		return fmt.Errorf("agent invocation failed: %w", err)
	}

	output = strings.TrimSpace(output)
	if output != "" {
		fmt.Fprintln(a.stdout, output)
	}

	return nil
}

func (a *App) printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  vigilante start <repo-folder> --issue <n> [--provider value]")
	fmt.Fprintln(w, "  vigilante setup [--provider value]")
	fmt.Fprintln(w, "  vigilante clone [git-clone-flags...] [--] <repo> [<path>]")
	fmt.Fprintln(w, "  vigilante watch [--label value] [--assignee value] [--max-parallel value] [--provider value] [--issue-tracker value] [--issue-tracker-stage value] [--branch value | --track-default-branch] [--fork [--fork-owner value]] <path>")
	fmt.Fprintln(w, "  vigilante unwatch <path>")
	fmt.Fprintln(w, "  vigilante list [--blocked | --running]")
	fmt.Fprintln(w, "  vigilante status [--plain] [-w]")
	fmt.Fprintln(w, "  vigilante logs [--access] [--repo <owner/name>] [--issue <n>]")
	fmt.Fprintln(w, "  vigilante state export [--dir <path>]")
	fmt.Fprintln(w, "  vigilante cleanup --repo <owner/name> [--issue <n>]")
	fmt.Fprintln(w, "  vigilante cleanup --all")
	fmt.Fprintln(w, "  vigilante redispatch --repo <owner/name> --issue <n>")
	fmt.Fprintln(w, "  vigilante recreate [--repo <owner/name>] --issue <n>")
	fmt.Fprintln(w, "  vigilante resume --repo <owner/name> --issue <n>")
	fmt.Fprintln(w, "  vigilante resume --all-blocked")
	fmt.Fprintln(w, "  vigilante service <start|stop|restart>")
	fmt.Fprintln(w, "  vigilante daemon run [--once] [--interval duration]")
	fmt.Fprintln(w, "  vigilante report --repo <owner/name>")
	fmt.Fprintln(w, "  vigilante issue create --repo <owner/name> [--provider value] <prompt...>")
	fmt.Fprintln(w, "  vigilante commit [git-commit-flags...]")
	fmt.Fprintln(w, "  vigilante completion <bash|fish|zsh>")
	fmt.Fprintln(w, "  vigilante <gh|git|docker> ...")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Use \"vigilante <command> --help\" for command-specific usage.")
}

func (a *App) printDaemonUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  vigilante daemon run [--once] [--interval duration]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Use \"vigilante daemon run --help\" for flags.")
}

func (a *App) printServiceUsage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  vigilante service <start|stop|restart>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Use \"vigilante status\" to inspect the installed service.")
}

func completionScript(shell string) (string, error) {
	switch shell {
	case "bash":
		return bashCompletionScript(), nil
	case "fish":
		return fishCompletionScript(), nil
	case "zsh":
		return zshCompletionScript(), nil
	default:
		return "", fmt.Errorf("unsupported shell %q (supported: %s)", shell, strings.Join(supportedCompletionShells, ", "))
	}
}

func bashCompletionScript() string {
	return `# bash completion for vigilante
_vigilante()
{
    local cur prev words cword
    _init_completion || return

    local commands="setup watch unwatch list status cleanup redispatch recreate resume service daemon report completion"
    local global_flags="-h --help"

    case "${words[1]}" in
        setup)
            COMPREPLY=( $(compgen -W "--provider" -- "$cur") )
            return
            ;;
        watch)
            COMPREPLY=( $(compgen -W "--label --assignee --max-parallel --provider --issue-tracker --issue-tracker-stage --branch --track-default-branch --fork --fork-owner" -- "$cur") )
            return
            ;;
        list)
            COMPREPLY=( $(compgen -W "--blocked --running" -- "$cur") )
            return
            ;;
        status)
            COMPREPLY=( $(compgen -W "--plain -w --watch" -- "$cur") )
            return
            ;;
        cleanup)
            COMPREPLY=( $(compgen -W "--repo --issue --all" -- "$cur") )
            return
            ;;
        redispatch)
            COMPREPLY=( $(compgen -W "--repo --issue" -- "$cur") )
            return
            ;;
        recreate)
            COMPREPLY=( $(compgen -W "--repo --issue" -- "$cur") )
            return
            ;;
        resume)
            COMPREPLY=( $(compgen -W "--repo --issue --all-blocked" -- "$cur") )
            return
            ;;
        report)
            COMPREPLY=( $(compgen -W "--repo" -- "$cur") )
            return
            ;;
        service)
            COMPREPLY=( $(compgen -W "start stop restart" -- "$cur") )
            return
            ;;
        daemon)
            if [[ $cword -eq 2 ]]; then
                COMPREPLY=( $(compgen -W "run" -- "$cur") )
            else
                COMPREPLY=( $(compgen -W "--once --interval" -- "$cur") )
            fi
            return
            ;;
        completion)
            COMPREPLY=( $(compgen -W "bash fish zsh" -- "$cur") )
            return
            ;;
    esac

    COMPREPLY=( $(compgen -W "$commands $global_flags" -- "$cur") )
}

complete -F _vigilante vigilante
`
}

func fishCompletionScript() string {
	return `# fish completion for vigilante
complete -c vigilante -f -n '__fish_use_subcommand' -a 'setup' -d 'Prepare the machine for autonomous execution'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'watch' -d 'Register a local repository for issue monitoring'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'unwatch' -d 'Remove a repository from the watchlist'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'list' -d 'Show watched repositories or sessions'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'status' -d 'Show installed service state'
complete -c vigilante -f -n '__fish_seen_subcommand_from status' -l plain -d 'Print the plain-text view instead of the live dashboard'
complete -c vigilante -f -n '__fish_seen_subcommand_from status' -l watch -d 'Refresh the plain-text view about once per second'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'cleanup' -d 'Clean up running sessions'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'redispatch' -d 'Restart one watched issue in a fresh local worktree'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'recreate' -d 'Recreate a stuck issue as a fresh duplicate'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'resume' -d 'Resume blocked sessions'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'report' -d 'Analyze closed issues and emit a CSV performance report'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'service' -d 'Run service commands'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'daemon' -d 'Run daemon commands'
complete -c vigilante -f -n '__fish_use_subcommand' -a 'completion' -d 'Generate shell completion scripts'

complete -c vigilante -n '__fish_seen_subcommand_from setup' -l provider
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l label
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l assignee
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l max-parallel
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l provider
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l issue-tracker
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l issue-tracker-stage
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l branch
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l track-default-branch
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l fork
complete -c vigilante -n '__fish_seen_subcommand_from watch' -l fork-owner
complete -c vigilante -n '__fish_seen_subcommand_from list' -l blocked
complete -c vigilante -n '__fish_seen_subcommand_from list' -l running
complete -c vigilante -n '__fish_seen_subcommand_from cleanup' -l repo
complete -c vigilante -n '__fish_seen_subcommand_from cleanup' -l issue
complete -c vigilante -n '__fish_seen_subcommand_from cleanup' -l all
complete -c vigilante -n '__fish_seen_subcommand_from redispatch' -l repo
complete -c vigilante -n '__fish_seen_subcommand_from redispatch' -l issue
complete -c vigilante -n '__fish_seen_subcommand_from recreate' -l repo
complete -c vigilante -n '__fish_seen_subcommand_from recreate' -l issue
complete -c vigilante -n '__fish_seen_subcommand_from resume' -l repo
complete -c vigilante -n '__fish_seen_subcommand_from resume' -l issue
complete -c vigilante -n '__fish_seen_subcommand_from resume' -l all-blocked
complete -c vigilante -n '__fish_seen_subcommand_from report' -l repo
complete -c vigilante -n '__fish_seen_subcommand_from service' -a 'start stop restart'
complete -c vigilante -n '__fish_seen_subcommand_from daemon; and not __fish_seen_subcommand_from run' -a 'run'
complete -c vigilante -n '__fish_seen_subcommand_from run' -l once
complete -c vigilante -n '__fish_seen_subcommand_from run' -l interval
complete -c vigilante -n '__fish_seen_subcommand_from completion' -a 'bash fish zsh'
`
}

func zshCompletionScript() string {
	return `#compdef vigilante

_vigilante() {
  local -a commands
  commands=(
    'setup:Prepare the machine for autonomous execution'
    'watch:Register a local repository for issue monitoring'
    'unwatch:Remove a repository from the watchlist'
    'list:Show watched repositories or sessions'
    'status:Show installed service state'
    'cleanup:Clean up running sessions'
    'redispatch:Restart one watched issue in a fresh local worktree'
    'recreate:Recreate a stuck issue as a fresh duplicate'
    'resume:Resume blocked sessions'
    'report:Analyze closed issues and emit a CSV performance report'
    'service:Run service commands'
    'daemon:Run daemon commands'
    'completion:Generate shell completion scripts'
  )

  if (( CURRENT == 2 )); then
    _describe 'command' commands
    return
  fi

  case "$words[2]" in
    setup)
      compadd -- --provider
      ;;
    watch)
      compadd -- --label --assignee --max-parallel --provider --issue-tracker --issue-tracker-stage --branch --track-default-branch --fork --fork-owner
      ;;
    list)
      compadd -- --blocked --running
      ;;
    status)
      compadd -- --plain -w --watch
      ;;
    cleanup)
      compadd -- --repo --issue --all
      ;;
    redispatch)
      compadd -- --repo --issue
      ;;
    recreate)
      compadd -- --repo --issue
      ;;
    resume)
      compadd -- --repo --issue --all-blocked
      ;;
    report)
      compadd -- --repo
      ;;
    service)
      compadd start stop restart
      ;;
    daemon)
      if (( CURRENT == 3 )); then
        compadd run
      else
        compadd -- --once --interval
      fi
      ;;
    completion)
      compadd bash fish zsh
      ;;
  esac
}

_vigilante "$@"
`
}

// commitSessions writes back the sessions a scan phase changed and logs any
// session another writer changed in the meantime; those come back from the
// store as the database has them so the scan continues from the truth.
func (a *App) commitSessions(snap *state.SessionSnapshot, sessions []state.Session, phase string) ([]state.Session, error) {
	if snap == nil {
		// No baseline from the caller: compare against the database as it is
		// now, so unchanged sessions are skipped and changed ones are written.
		fresh, _, err := a.state.LoadSessionSnapshot(false)
		if err != nil {
			return sessions, err
		}
		snap = fresh
	}
	committed, conflicts, err := a.state.CommitSessions(snap, sessions)
	if err != nil {
		return sessions, err
	}
	for _, key := range conflicts {
		a.logger.Info("session changed concurrently; local update skipped", "session", key, "phase", phase)
	}
	return committed, nil
}

// commitSessionsStrict is commitSessions for CLI commands, where a concurrent
// change is an error the operator should see and retry rather than a log line.
func (a *App) commitSessionsStrict(snap *state.SessionSnapshot, sessions []state.Session) error {
	_, conflicts, err := a.state.CommitSessions(snap, sessions)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("%w; re-run the command", &state.SessionConflictError{Keys: conflicts})
	}
	return nil
}

func upsertSession(sessions []state.Session, session state.Session) []state.Session {
	for i := range sessions {
		if sessions[i].Repo == session.Repo && sessions[i].IssueNumber == session.IssueNumber {
			sessions[i] = session
			return sessions
		}
	}
	return append(sessions, session)
}

func ExpandPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("path is required")
	}
	if strings.HasPrefix(raw, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		switch raw {
		case "~":
			raw = home
		default:
			raw = filepath.Join(home, strings.TrimPrefix(raw, "~/"))
		}
	}
	return filepath.Abs(raw)
}

func resolveCloneTargetPath(args []string, stderr string) (string, error) {
	cloneArgs, err := parseCloneArgs(args)
	if err != nil {
		return "", err
	}
	if cloneArgs.destination != "" {
		return ExpandPath(cloneArgs.destination)
	}
	if match := cloneIntoPattern.FindStringSubmatch(stderr); len(match) == 2 {
		return ExpandPath(match[1])
	}

	inferred := inferCloneDestination(cloneArgs.repo)
	if inferred == "" {
		return "", errors.New("could not determine cloned repository path")
	}
	return ExpandPath(inferred)
}

type cloneArgs struct {
	repo        string
	destination string
}

func parseCloneArgs(args []string) (cloneArgs, error) {
	var positionals []string
	endOfOptions := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endOfOptions && arg == "--" {
			endOfOptions = true
			continue
		}
		if !endOfOptions && strings.HasPrefix(arg, "-") && arg != "-" {
			if cloneOptionConsumesNext(arg) {
				i++
				if i >= len(args) {
					return cloneArgs{}, fmt.Errorf("clone succeeded but automatic watch-target registration could not resolve the destination path from %q", arg)
				}
				continue
			}
			continue
		}
		positionals = append(positionals, arg)
	}

	if len(positionals) == 0 {
		return cloneArgs{}, errors.New("clone succeeded but automatic watch-target registration could not resolve the repository argument")
	}
	result := cloneArgs{repo: positionals[0]}
	if len(positionals) > 1 {
		result.destination = positionals[1]
	}
	return result, nil
}

func cloneOptionConsumesNext(arg string) bool {
	if strings.Contains(arg, "=") {
		return false
	}
	switch arg {
	case "-j", "--jobs",
		"--template",
		"--reference",
		"--reference-if-able",
		"-o", "--origin",
		"-b", "--branch",
		"-u", "--upload-pack",
		"--depth",
		"--shallow-since",
		"--shallow-exclude",
		"--separate-git-dir",
		"-c", "--config",
		"--server-option",
		"--filter",
		"--bundle-uri":
		return true
	}
	for _, prefix := range []string{"-j", "-o", "-b", "-u", "-c"} {
		if strings.HasPrefix(arg, prefix) && len(arg) > len(prefix) {
			return false
		}
	}
	return false
}

func inferCloneDestination(rawRepo string) string {
	trimmed := strings.TrimSpace(rawRepo)
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return ""
	}

	if parsed, err := url.Parse(trimmed); err == nil && parsed.Scheme != "" {
		trimmed = parsed.Path
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, ":"); idx > strings.LastIndex(trimmed, "/") {
		trimmed = trimmed[idx+1:]
	}

	base := path.Base(trimmed)
	base = strings.TrimSuffix(base, ".git")
	if base == "." || base == "/" || base == "" {
		return ""
	}
	return base
}

func findWatchTargetByRepo(targets []state.WatchTarget, repo string) (state.WatchTarget, bool) {
	for _, target := range targets {
		if target.Repo == repo {
			return target, true
		}
	}
	return state.WatchTarget{}, false
}

func findWatchTargetByPath(targets []state.WatchTarget, path string) state.WatchTarget {
	for _, target := range targets {
		if target.Path == path {
			return target
		}
	}
	return state.WatchTarget{}
}

func issueMatchesSelectionFilters(issue ghcli.Issue, target state.WatchTarget) bool {
	selected := ghcli.SelectIssues([]ghcli.Issue{issue}, nil, target, 1)
	return len(selected) == 1
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

func assigneeOrDefault(value string) string {
	if strings.TrimSpace(value) == "" {
		return defaultAssigneeFilter
	}
	return value
}

func configuredMaxParallel(value int) int {
	if value == unsetMaxParallel {
		return state.DefaultMaxParallelSessions
	}
	if value < 0 {
		return 1
	}
	if value == 0 {
		return state.DefaultMaxParallelSessions
	}
	return value
}

func normalizeLabels(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(labels))
	normalized := make([]string, 0, len(labels))
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		normalized = append(normalized, label)
	}

	if len(normalized) == 0 {
		return nil
	}
	sort.Strings(normalized)
	return normalized
}

func findWatchTargetAssignee(targets []state.WatchTarget, path string) string {
	for _, target := range targets {
		if target.Path == path {
			return target.Assignee
		}
	}
	return ""
}

func findWatchTargetMaxParallel(targets []state.WatchTarget, path string) int {
	for _, target := range targets {
		if target.Path == path {
			return configuredMaxParallel(target.MaxParallel)
		}
	}
	return state.DefaultMaxParallelSessions
}

func findWatchTargetProvider(targets []state.WatchTarget, path string) string {
	for _, target := range targets {
		if target.Path == path {
			if strings.TrimSpace(target.Provider) == "" {
				return provider.DefaultID
			}
			return target.Provider
		}
	}
	return provider.DefaultID
}

// scanPackageHardeningForTargets monitors checkbox state on existing hardening
// comments. The initial scan is triggered post-push from the worktree by
// runPostPushPackageHardening rather than by listing all open PRs.
func (a *App) scanPackageHardeningForTargets(ctx context.Context, targets []state.WatchTarget) {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		a.logger.Error("package hardening config load failed", "err", err)
		return
	}
	if !config.IsPackageHardeningEnabled() {
		return
	}

	hardeningState, err := a.state.LoadHardeningState()
	if err != nil {
		a.logger.Error("package hardening state load failed", "err", err)
		return
	}

	changed := false
	for _, target := range targets {
		if !isNodeJSTarget(target) {
			continue
		}
		if a.monitorHardeningCheckboxes(ctx, target, hardeningState) {
			changed = true
		}
	}

	if changed {
		if err := a.state.SaveHardeningState(hardeningState); err != nil {
			a.logger.Error("package hardening state save failed", "err", err)
		}
	}
}

func isNodeJSTarget(target state.WatchTarget) bool {
	return slices.Contains(target.Classification.TechStacks, repo.TechStackNodeJS)
}

// monitorHardeningCheckboxes checks existing hardening comments for checkbox
// state changes. It does not list or scan open PRs — the initial scan is
// handled by runPostPushPackageHardening after a session pushes to the branch.
func (a *App) monitorHardeningCheckboxes(ctx context.Context, target state.WatchTarget, hs state.HardeningState) bool {
	changed := false
	for key, prState := range hs {
		if prState.Repo != target.Repo || prState.CommentID == 0 || prState.RemediationSentAt != "" {
			continue
		}
		pr := backend.PullRequest{Number: prState.PRNumber}
		if a.checkHardeningCheckbox(ctx, target, pr, &prState) {
			hs[key] = prState
			changed = true
		}
	}
	return changed
}

// runPostPushPackageHardening runs deterministic JS/TS package hardening on a
// session's worktree after the branch has been pushed upstream. It uses git
// diff against the base branch to detect package.json changes, avoiding the
// need to query GitHub for all open PRs.
func (a *App) runPostPushPackageHardening(ctx context.Context, session state.Session) {
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		a.logger.Error("post-push hardening config load failed", "err", err)
		return
	}
	if !config.IsPackageHardeningEnabled() {
		return
	}

	target, ok := a.watchTargetByRepo(session.Repo)
	if !ok {
		return
	}
	if !isNodeJSTarget(target) {
		return
	}

	worktreePath := session.WorktreePath
	if worktreePath == "" {
		return
	}

	baseBranch := session.BaseBranch
	packageJSONPaths, err := hardening.ExtractPackageJSONPathsFromDiff(ctx, a.env.Runner, worktreePath, baseBranch)
	if err != nil {
		a.logger.Error("post-push hardening diff failed", "repo", session.Repo, "branch", session.Branch, "err", err)
		return
	}
	if len(packageJSONPaths) == 0 {
		a.logger.Info("post-push hardening no package.json changes", "repo", session.Repo, "branch", session.Branch)
		return
	}

	a.logger.Info("post-push hardening scan", "repo", session.Repo, "branch", session.Branch, "package_json_files", len(packageJSONPaths))
	result := hardening.Run(ctx, a.env.Runner, worktreePath, packageJSONPaths)

	if !result.HasFindings() {
		a.logger.Info("post-push hardening clean", "repo", session.Repo, "branch", session.Branch)
		return
	}

	// Find the PR for this branch to post the comment.
	prMgr := a.prManagerForTarget(target)
	pr, err := prMgr.FindPullRequestForBranch(ctx, session.Repo, pullRequestHeadSelector(session))
	if err != nil || pr == nil {
		a.logger.Error("post-push hardening pr lookup failed", "repo", session.Repo, "branch", session.Branch, "err", err)
		return
	}

	hardeningState, err := a.state.LoadHardeningState()
	if err != nil {
		a.logger.Error("post-push hardening state load failed", "err", err)
		return
	}

	key := state.HardeningPRKey(session.Repo, pr.Number)
	if existing, ok := hardeningState[key]; ok && existing.CommentID > 0 {
		a.logger.Info("post-push hardening already commented", "repo", session.Repo, "pr", pr.Number)
		return
	}

	body := hardening.FormatHardeningComment(result, pr.Number)
	if err := prMgr.CommentOnPullRequest(ctx, session.Repo, pr.Number, body); err != nil {
		a.logger.Error("post-push hardening comment failed", "repo", session.Repo, "pr", pr.Number, "err", err)
		return
	}

	if err := prMgr.AddPullRequestLabel(ctx, session.Repo, pr.Number, labelFlaggedSecurityReview); err != nil {
		a.logger.Error("post-push hardening label failed", "repo", session.Repo, "pr", pr.Number, "err", err)
	}

	commentID := findHardeningCommentID(ctx, prMgr, session.Repo, pr.Number)
	hardeningState[key] = state.HardeningPRState{
		Repo:          session.Repo,
		PRNumber:      pr.Number,
		CommentID:     commentID,
		CommentedAt:   a.clock().Format(time.RFC3339),
		LabelApplied:  true,
		FindingsCount: len(result.Findings),
	}
	if err := a.state.SaveHardeningState(hardeningState); err != nil {
		a.logger.Error("post-push hardening state save failed", "err", err)
	}
	a.logger.Info("post-push hardening findings posted", "repo", session.Repo, "pr", pr.Number, "findings", len(result.Findings))
}

func extractPackageJSONPaths(files []backend.PullRequestFile) []string {
	var paths []string
	for _, f := range files {
		base := filepath.Base(f.Filename)
		if strings.EqualFold(base, "package.json") {
			paths = append(paths, f.Filename)
		}
	}
	return paths
}

func findHardeningCommentID(ctx context.Context, prMgr backend.PullRequestManager, repo string, prNumber int) int64 {
	comments, err := prMgr.ListPullRequestComments(ctx, repo, prNumber)
	if err != nil {
		return 0
	}
	for i := len(comments) - 1; i >= 0; i-- {
		if hardening.IsHardeningComment(comments[i].Body) {
			return comments[i].ID
		}
	}
	return 0
}

func (a *App) checkHardeningCheckbox(ctx context.Context, target state.WatchTarget, pr backend.PullRequest, prState *state.HardeningPRState) bool {
	if prState.RemediationSentAt != "" {
		return false
	}

	prMgr := a.prManagerForTarget(target)
	comments, err := prMgr.ListPullRequestComments(ctx, target.Repo, pr.Number)
	if err != nil {
		a.logger.Error("package hardening comment check failed", "repo", target.Repo, "pr", pr.Number, "err", err)
		return false
	}

	for _, comment := range comments {
		if comment.ID != prState.CommentID {
			continue
		}
		if !hardening.IsImplementFixesChecked(comment.Body) {
			return false
		}

		a.logger.Info("package hardening implement-fixes checked", "repo", target.Repo, "pr", pr.Number, "comment_id", comment.ID)

		if err := prMgr.AddPullRequestCommentReaction(ctx, target.Repo, comment.ID, "eyes"); err != nil {
			a.logger.Error("package hardening eyes reaction failed", "repo", target.Repo, "pr", pr.Number, "err", err)
		}

		a.dispatchPackageRemediation(ctx, target, pr, prState)
		return true
	}

	return false
}

func (a *App) dispatchPackageRemediation(ctx context.Context, target state.WatchTarget, pr backend.PullRequest, prState *state.HardeningPRState) {
	prState.RemediationSentAt = a.clock().Format(time.RFC3339)

	prMgr := a.prManagerForTarget(target)
	selectedProvider, err := provider.Resolve(target.Provider)
	if err != nil {
		body := hardening.FormatRemediationResultComment(false, fmt.Sprintf("Failed to resolve provider: %s", err.Error()))
		_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
		a.logger.Error("package remediation provider failed", "repo", target.Repo, "pr", pr.Number, "err", err)
		return
	}
	var name string
	var auto bool
	selectedProvider, name, auto, err = provider.ForTargetWithProfile(a.state, target, selectedProvider)
	a.logger.Info("package remediation agent profile selection", "repo", target.Repo, "agent_profile", name, "auto", auto)
	if err != nil {
		body := hardening.FormatRemediationResultComment(false, fmt.Sprintf("Agent profile unavailable: %s", err.Error()))
		_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
		a.logger.Warn("package remediation agent profile unavailable", "repo", target.Repo, "pr", pr.Number, "agent_profile", name, "err", err)
		return
	}

	if err := provider.ValidateRuntimeCompatibility(ctx, a.env.Runner, selectedProvider); err != nil {
		body := hardening.FormatRemediationResultComment(false, fmt.Sprintf("Provider runtime check failed: %s", err.Error()))
		_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
		a.logger.Error("package remediation provider compat failed", "repo", target.Repo, "pr", pr.Number, "err", err)
		return
	}

	invocation, err := selectedProvider.BuildPackageRemediationInvocation(provider.PackageRemediationTask{
		Target:        target,
		PRNumber:      pr.Number,
		PRBranch:      pr.BaseRefName,
		FindingsCount: prState.FindingsCount,
	})
	if err != nil {
		body := hardening.FormatRemediationResultComment(false, fmt.Sprintf("Failed to build remediation invocation: %s", err.Error()))
		_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
		a.logger.Error("package remediation invocation build failed", "repo", target.Repo, "pr", pr.Number, "err", err)
		return
	}

	output, err := provider.Run(ctx, a.env.Runner, invocation, nil)
	if err != nil {
		body := hardening.FormatRemediationResultComment(false, fmt.Sprintf("Remediation session failed.\n\n```\n%s\n```", summarizeMaintenanceError(err)))
		_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
		a.logger.Error("package remediation session failed", "repo", target.Repo, "pr", pr.Number, "err", err, "output_bytes", len(output))
		return
	}

	body := hardening.FormatRemediationResultComment(true, "Remediation changes have been pushed to the PR branch. Please review the updated dependency state.")
	_ = prMgr.CommentOnPullRequest(ctx, target.Repo, pr.Number, body)
	a.logger.Info("package remediation succeeded", "repo", target.Repo, "pr", pr.Number)
}

// runSandboxSession provisions a sandbox container, runs the coding agent
// inside it, and tears down the sandbox when done.
func (a *App) runSandboxSession(ctx context.Context, target state.WatchTarget, issue ghcli.Issue, session state.Session) state.Session {
	config, configErr := a.state.LoadServiceConfig()
	if configErr != nil {
		return issuerunner.BlockSessionOnAgentProfile(ctx, a.state, a.issueTrackerForTarget(target), target, issue, session, configErr)
	}

	// Resolve the agent profile before provisioning: its env has to be baked
	// into the container, and a broken profile must not cost a container.
	var profile state.AgentInvocation
	name, auto, err := config.EffectiveAgentProfile(target)
	if err != nil {
		return issuerunner.BlockSessionOnAgentProfile(ctx, a.state, a.issueTrackerForTarget(target), target, issue, session, err)
	}
	session.AgentProfile, session.AgentProfileAuto = name, auto
	if name != "" {
		selectedProvider, err := provider.Resolve(session.Provider)
		if err != nil {
			return issuerunner.RunIssueSession(ctx, a.env, a.state, a.issueTrackerForTarget(target), target, issue, session)
		}
		session.Provider = selectedProvider.ID()
		resolved, err := config.AgentInvocation(name, session.Provider)
		if err != nil {
			a.logger.Warn("sandbox session blocked: agent profile unavailable", "repo", target.Repo, "issue", issue.Number, "agent_profile", name, "err", err)
			return issuerunner.BlockSessionOnAgentProfile(ctx, a.state, a.issueTrackerForTarget(target), target, issue, session, err)
		}
		profile = resolved
	}

	var ttl time.Duration
	if raw := strings.TrimSpace(config.SandboxDefaultTTL); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			ttl = parsed
		}
	}

	homeDir, _ := os.UserHomeDir()
	hostSSHKeyPath := hostSSHKeyForFallback(homeDir, a.logger)
	enableSSHSigning := hostSSHKeyPath != ""
	if enableSSHSigning {
		a.logger.Info("ssh commit signing enabled in sandbox gitconfig", "host_key", hostSSHKeyPath)
	} else {
		a.logger.Warn("ssh commit signing disabled: no host key found under ~/.ssh (id_ed25519/id_ecdsa/id_rsa); commits will be unsigned")
	}
	mounts := sandboxConfigMounts(homeDir, a.state, enableSSHSigning)

	extraEnv := map[string]string{}
	if mount, env, ok := sshAgentForwarding(runtime.GOOS, homeDir, a.logger); ok {
		mounts = append(mounts, mount)
		for k, v := range env {
			extraEnv[k] = v
		}
	} else {
		a.logger.Warn("no host ssh agent available to forward into sandbox; will rely on deploy key or host ssh key fallback")
	}
	mounts = applySandboxAgentProfile(session.Provider, profile, mounts, extraEnv)

	sbxSession, err := a.sandboxManager.Provision(ctx, sandbox.SessionConfig{
		Repository:     target.Repo,
		IssueNumber:    issue.Number,
		Provider:       session.Provider,
		WorktreePath:   session.WorktreePath,
		RepoPath:       session.RepoPath,
		TTL:            ttl,
		Image:          firstNonEmpty(target.SandboxImage, config.SandboxImage, sandbox.DefaultImage),
		MemoryLimit:    firstNonEmpty(config.SandboxMemoryLimit, sandbox.DefaultMemoryLimit),
		CPUs:           firstNonEmpty(config.SandboxCPUs, sandbox.DefaultCPUs),
		EnableDinD:     true,
		Mounts:         mounts,
		ExtraEnv:       extraEnv,
		HostSSHKeyPath: hostSSHKeyPath,
	})
	if err != nil {
		session.Status = state.SessionStatusFailed
		session.LastError = fmt.Sprintf("sandbox provision: %s", err)
		session.EndedAt = a.clock().Format(time.RFC3339)
		session.UpdatedAt = session.EndedAt
		return session
	}

	session.SandboxSessionID = sbxSession.ID
	session.SandboxContainerName = sbxSession.ContainerName
	session.SandboxContainerID = sbxSession.ContainerID
	session.SandboxExpiresAt = sbxSession.ExpiresAt.Format(time.RFC3339)

	if err := a.sandboxManager.Start(ctx, sbxSession.ID); err != nil {
		session.Status = state.SessionStatusFailed
		session.LastError = fmt.Sprintf("sandbox start: %s", err)
		session.EndedAt = a.clock().Format(time.RFC3339)
		session.UpdatedAt = session.EndedAt
		_ = a.sandboxManager.Teardown(ctx, sbxSession.ID, "start_failed")
		return session
	}

	// Run the actual coding-agent session (host-side runner against the
	// container worktree). The provider invocation runs as normal but
	// gh commands inside the sandbox are routed through the proxy.
	result := issuerunner.RunIssueSession(ctx, a.env, a.state, a.issueTrackerForTarget(target), target, issue, session)

	// Preserve failed or blocked sandboxes for inspection. Successful runs are
	// still torn down immediately.
	if result.Status == state.SessionStatusSuccess {
		if err := a.sandboxManager.Teardown(ctx, sbxSession.ID, "completed"); err != nil {
			a.logger.Warn("sandbox teardown after session failed", "session_id", sbxSession.ID, "err", err)
		}
	} else {
		// Stop the container to release the port mapping but keep it for
		// inspection via docker logs / docker cp / docker start.
		if err := a.sandboxManager.StopContainer(ctx, sbxSession.ID); err != nil {
			a.logger.Warn("sandbox stop after unsuccessful session failed", "session_id", sbxSession.ID, "err", err)
		}
		notice := fmt.Sprintf(
			"sandbox preserved for inspection: container=%s session_id=%s\ncheck session logs with: vigilante logs --repo %s --issue %d\n",
			sbxSession.ContainerName,
			sbxSession.ID,
			target.Repo,
			issue.Number,
		)
		if result.LastError != "" {
			result.LastError = strings.TrimSpace(result.LastError) + " (sandbox preserved: " + sbxSession.ContainerName + ")"
		} else {
			result.LastError = "sandbox preserved: " + sbxSession.ContainerName
		}
		fmt.Fprint(a.stdout, notice)
		a.logger.Warn("sandbox preserved after unsuccessful session",
			"session_id", sbxSession.ID,
			"container", sbxSession.ContainerName,
			"repo", target.Repo,
			"issue", issue.Number,
			"status", result.Status,
		)
	}

	return result
}

// applySandboxAgentProfile routes an agent profile into a sandbox container.
// Its env is added to extraEnv so the container is created with it. When the
// profile points the provider's config directory (CLAUDE_CONFIG_DIR,
// CODEX_HOME) at a host path, that path is mounted at the container path the
// default config directory uses — replacing the default mount — and the env
// variable is rewritten to the container path.
func applySandboxAgentProfile(providerID string, profile state.AgentInvocation, mounts []container.Mount, extraEnv map[string]string) []container.Mount {
	for key, value := range profile.Env {
		extraEnv[key] = value
	}
	hostDir := provider.ProfileConfigDir(providerID, profile)
	configDir, ok := provider.ConfigDirFor(providerID)
	if hostDir == "" || !ok {
		return mounts
	}
	kept := make([]container.Mount, 0, len(mounts)+1)
	for _, mount := range mounts {
		if mount.Target != configDir.ContainerPath {
			kept = append(kept, mount)
		}
	}
	kept = append(kept, container.Mount{Source: hostDir, Target: configDir.ContainerPath})
	extraEnv[configDir.EnvName] = configDir.ContainerPath
	return kept
}

func sandboxConfigMounts(homeDir string, store *state.Store, enableSSHSigning bool) []container.Mount {
	var mounts []container.Mount

	addMount := func(source string, target string, readOnly bool) {
		if strings.TrimSpace(source) == "" || strings.TrimSpace(target) == "" {
			return
		}
		if _, err := os.Stat(source); err != nil {
			return
		}
		mounts = append(mounts, container.Mount{Source: source, Target: target, ReadOnly: readOnly})
	}

	addMount(store.CodexHome(), "/root/.codex", false)
	addMount(store.ClaudeHome(), "/root/.claude", false)
	addMount(store.GeminiHome(), "/root/.gemini", false)
	addMount(store.OpenCodeHome(), "/root/.config/opencode", false)

	if homeDir != "" {
		// Do not mount the operator's raw ~/.gitconfig: on macOS it commonly
		// declares `gpg.ssh.program = /Applications/1Password.app/...` and
		// `commit.gpgsign = true`, which break every git commit inside the
		// Linux sandbox ("fatal: cannot run /Applications/1Password.app/...").
		// Generate a sanitized copy that keeps the operator identity but
		// strips the host-only signing/ssh sections.
		hostGitconfig := filepath.Join(homeDir, ".gitconfig")
		if sanitized, err := writeSandboxGitconfig(hostGitconfig, store.Root(), enableSSHSigning); err == nil && sanitized != "" {
			addMount(sanitized, "/root/.gitconfig", true)
		} else {
			addMount(hostGitconfig, "/root/.gitconfig", true)
		}
		addMount(filepath.Join(homeDir, ".git-credentials"), "/root/.git-credentials", true)
		addMount(filepath.Join(homeDir, ".config", "git"), "/root/.config/git", true)
		addMount(filepath.Join(homeDir, ".ssh", "known_hosts"), "/root/.ssh/known_hosts", true)
	}

	return mounts
}

// sshAgentForwarding returns the bind mount and env var needed to forward
// the host's SSH agent into the sandbox container, so the agent inside the
// sandbox can run `git push` against GitHub using the operator's existing
// SSH key (1Password agent on macOS, ssh-agent on Linux). The container
// never sees the private key — only the agent socket protocol.
//
// On macOS Docker Desktop, this uses the magic path
// `/run/host-services/ssh-auth.sock` which Docker Desktop automatically
// proxies back to the host SSH agent regardless of how vigilante was
// launched (launchd doesn't propagate $SSH_AUTH_SOCK to its children).
//
// On Linux, it bind-mounts $SSH_AUTH_SOCK directly when set and reachable.
//
// Returns ok=false when no agent is available — git push from inside the
// sandbox will then fail with a clear "Permission denied (publickey)"
// instead of mysteriously hanging.
func sshAgentForwarding(goos string, homeDir string, logger *slog.Logger) (container.Mount, map[string]string, bool) {
	if goos == "darwin" {
		const dockerDesktopAgent = "/run/host-services/ssh-auth.sock"
		if logger != nil {
			logger.Info("forwarding host ssh agent via docker desktop magic socket", "path", dockerDesktopAgent)
		}
		return container.Mount{Source: dockerDesktopAgent, Target: dockerDesktopAgent},
			map[string]string{"SSH_AUTH_SOCK": dockerDesktopAgent},
			true
	}
	sock := strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK"))
	if sock == "" {
		// Fall back to the common 1Password and ssh-agent locations.
		candidates := []string{}
		if homeDir != "" {
			candidates = append(candidates,
				filepath.Join(homeDir, ".1password", "agent.sock"),
			)
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				sock = c
				break
			}
		}
	}
	if sock == "" {
		return container.Mount{}, nil, false
	}
	if _, err := os.Stat(sock); err != nil {
		return container.Mount{}, nil, false
	}
	target := "/run/host-ssh-agent.sock"
	if logger != nil {
		logger.Info("forwarding host ssh agent", "host_socket", sock, "container_socket", target)
	}
	return container.Mount{Source: sock, Target: target}, map[string]string{"SSH_AUTH_SOCK": target}, true
}

// hostSSHKeyForFallback returns the path to a host SSH private key suitable
// for use as a sandbox push identity when deploy key registration is denied
// (e.g. "Deploy keys are disabled for this repository") and SSH agent
// forwarding is not usable (common on Linux when the gnome-keyring socket
// is unreachable across the docker bind-mount). Returns "" when no key is
// found; callers must treat this strictly as a fallback.
//
// The corresponding public key is expected to already be registered with
// the operator's GitHub account. We only check well-known filenames in
// ~/.ssh/ — generated by `ssh-keygen` defaults — and do not probe agents.
func hostSSHKeyForFallback(homeDir string, logger *slog.Logger) string {
	if strings.TrimSpace(homeDir) == "" {
		return ""
	}
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		path := filepath.Join(homeDir, ".ssh", name)
		if _, err := os.Stat(path); err == nil {
			if logger != nil {
				logger.Info("host ssh key available as sandbox fallback identity", "path", path)
			}
			return path
		}
	}
	return ""
}

// writeSandboxGitconfig reads the operator's gitconfig and writes a sanitized
// copy with the [gpg], [gpg "*"], [commit], [tag], and [core] sshCommand-style
// sections removed. The sanitized file lives under <stateRoot>/sandbox so it
// is regenerated whenever the operator changes their host gitconfig.
//
// Returns the path to the sanitized file, or "" if the source doesn't exist
// (the caller should fall back to mounting the original).
func writeSandboxGitconfig(srcPath string, stateRoot string, enableSSHSigning bool) (string, error) {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", err
	}
	dstDir := filepath.Join(stateRoot, "sandbox")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return "", err
	}
	dstPath := filepath.Join(dstDir, "gitconfig")
	content := sanitizeGitconfig(string(data))
	if enableSSHSigning {
		// Append SSH signing config that points at the host key the sandbox
		// will install at /root/.ssh/host_id.pub on Start. This has to be
		// baked in at write time because /root/.gitconfig is bind-mounted as
		// a single file inside the container — `git config` rewrites via
		// rename() and fails with "Device or resource busy" on bind mounts.
		// GitHub only marks commits as "Verified" when the signing key is
		// registered under the author's account as an SSH signing key, so
		// this is only enabled when a host SSH key fallback is available.
		content = strings.TrimRight(content, "\n") + "\n" + strings.Join([]string{
			"[gpg]",
			"\tformat = ssh",
			"[user]",
			"\tsigningkey = /root/.ssh/host_id.pub",
			"[commit]",
			"\tgpgsign = true",
			"[tag]",
			"\tgpgsign = true",
			"",
		}, "\n")
	}
	if err := os.WriteFile(dstPath, []byte(content), 0o644); err != nil {
		return "", err
	}
	return dstPath, nil
}

// sanitizeGitconfig drops sections that bind to host-only binaries or signing
// state: [gpg], any [gpg "<format>"] subsection, [commit], and [tag]. Lines
// inside those sections (until the next section header) are dropped, and the
// section header itself is dropped. All other sections are preserved verbatim.
func sanitizeGitconfig(content string) string {
	blocked := map[string]bool{
		"gpg":    true,
		"commit": true,
		"tag":    true,
	}
	var out strings.Builder
	skip := false
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inside := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
			name := strings.ToLower(strings.TrimSpace(strings.SplitN(inside, " ", 2)[0]))
			name = strings.TrimSuffix(name, "\"")
			skip = blocked[name]
			if skip {
				continue
			}
		}
		if skip {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return strings.TrimRight(out.String(), "\n") + "\n"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// initSandbox checks whether sandbox mode is enabled in the service config or
// was explicitly requested, then initializes the sandbox manager, reverse
// proxy, and stale session reconciler when needed.
func (a *App) initSandbox(ctx context.Context, force bool) error {
	if a.sandboxManager != nil {
		return nil
	}
	config, err := a.state.LoadServiceConfig()
	if err != nil {
		return fmt.Errorf("load service config for sandbox: %w", err)
	}
	if !force && !config.IsSandboxEnabled() {
		return nil
	}

	mgr, err := sandbox.NewManager(a.env.Runner, a.logger, a.state.Root())
	if err != nil {
		return fmt.Errorf("create sandbox manager: %w", err)
	}

	// Bind to 0.0.0.0 so the listener is reachable from sandbox containers
	// via host.docker.internal. On Linux that resolves to the docker bridge
	// gateway (e.g. 172.17.0.1) which cannot reach a 127.0.0.1-only listener.
	// Per-request HMAC tokens (see internal/sandbox/proxy) authorize access.
	if err := mgr.StartProxy("0.0.0.0:0"); err != nil {
		return fmt.Errorf("start sandbox proxy: %w", err)
	}
	a.sandboxManager = mgr
	a.logger.Info("sandbox mode initialized", "proxy_addr", mgr.ProxyAddr())

	if err := mgr.ReconcileStale(ctx); err != nil {
		a.logger.Warn("sandbox stale reconciliation failed", "err", err)
	}
	return nil
}

// initSandboxIfEnabled checks whether sandbox mode is enabled in the service
// config and initializes the sandbox manager, reverse proxy, and stale session
// reconciler when it is.
func (a *App) initSandboxIfEnabled(ctx context.Context) error {
	return a.initSandbox(ctx, false)
}

// shutdownSandbox tears down all active sandbox sessions and stops the proxy.
func (a *App) shutdownSandbox(ctx context.Context) {
	if a.sandboxManager == nil {
		return
	}
	for _, id := range a.sandboxManager.ActiveSessions() {
		if err := a.sandboxManager.Teardown(ctx, id, "daemon_shutdown"); err != nil {
			a.logger.Warn("sandbox teardown on shutdown failed", "session_id", id, "err", err)
		}
	}
	if err := a.sandboxManager.StopProxy(ctx); err != nil {
		a.logger.Warn("sandbox proxy shutdown failed", "err", err)
	}
}

// createIssueWorktree allocates the issue worktree through the selected
// backend. A previous session that still holds a pooled lease returns it first
// (refusing to discard uncommitted work) so one issue never holds two slots.
func (a *App) createIssueWorktree(ctx context.Context, target state.WatchTarget, issueNumber int, issueTitle string, previous state.Session, hasPrevious bool) (worktree.Worktree, error) {
	if hasPrevious && previous.WorktreeLease.Active() {
		lease := *previous.WorktreeLease
		if err := worktree.ReleaseLease(ctx, a.env.Runner, target.Path, previous.WorktreePath, &lease, false); err != nil {
			held := worktree.Worktree{Path: previous.WorktreePath, Branch: previous.Branch, Backend: lease.Backend, Lease: &lease}
			return worktree.Worktree{}, &worktree.HeldAllocationError{Worktree: held, Err: fmt.Errorf("issue #%d still holds a worktree from its previous session: %w", issueNumber, err)}
		}
		a.logger.Info("previous pooled worktree returned before new allocation", "repo", target.Repo, "issue", issueNumber, "worktree", previous.WorktreePath, "lease", lease.ID, "note", lease.ReleaseNote)
	}
	wt, err := worktree.CreateIssueWorktree(ctx, a.env.Runner, target, issueNumber, issueTitle)
	if err != nil {
		a.logger.Warn("issue worktree allocation failed", "repo", target.Repo, "issue", issueNumber, "backend", wt.Backend, "err", err)
		return wt, err
	}
	leaseID := ""
	if wt.Lease != nil {
		leaseID = wt.Lease.ID
	}
	a.logger.Info("issue worktree allocated", "repo", target.Repo, "issue", issueNumber, "backend", wt.Backend, "reason", wt.BackendReason, "path", wt.Path, "branch", wt.Branch, "lease", leaseID)
	return wt, nil
}

// releaseUnrecordedWorktree returns a pooled worktree whose ownership could
// not be persisted, so a state-write failure does not leak an untracked slot.
func (a *App) releaseUnrecordedWorktree(ctx context.Context, repo string, repoPath string, wt worktree.Worktree, cause error) {
	if wt.Lease == nil {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := worktree.ReleaseLease(releaseCtx, a.env.Runner, repoPath, wt.Path, wt.Lease, false); err != nil {
		a.logger.Error("pooled worktree left leased after session state could not be saved", "repo", repo, "worktree", wt.Path, "lease", wt.Lease.ID, "holder", wt.Lease.Holder, "cause", cause, "err", err)
		return
	}
	a.logger.Warn("pooled worktree returned after session state could not be saved", "repo", repo, "worktree", wt.Path, "lease", wt.Lease.ID, "cause", cause)
}

// iterationWorktreePath is the worktree an iteration may reuse: the previous
// session's still-leased pool slot, or the git backend's deterministic path.
func iterationWorktreePath(target state.WatchTarget, issueNumber int, previous state.Session) string {
	if previous.WorktreeLease.Active() {
		return strings.TrimSpace(previous.WorktreePath)
	}
	return worktree.IssueWorktreePath(target.Path, issueNumber)
}

// manualCleanupInstructions tells an operator how to repair a worktree that
// automatic cleanup could not remove. Pooled worktrees must be returned
// through their manager, guarded by the recorded lease, never deleted.
func manualCleanupInstructions(session state.Session) string {
	if lease := session.WorktreeLease; lease != nil {
		return fmt.Sprintf("The worktree is Treehouse pool slot `%s` (lease `%s`, holder `%s`). Inspect it, commit or discard any changes you want to keep, then return it and retry with `vigilante cleanup --repo %s --issue %d`:\n```bash\ntreehouse return %q --if-lease-id %s\ncd %q\ngit branch -D %q\n```\nDo not delete the slot directory by hand; other sessions reuse it.", session.WorktreePath, lease.ID, lease.Holder, session.Repo, session.IssueNumber, session.WorktreePath, lease.ID, session.RepoPath, session.Branch)
	}
	return fmt.Sprintf("Repair the repository manually, then retry with `vigilante cleanup --repo %s --issue %d`:\n```bash\ncd %q\ngit worktree remove --force %q # or: rm -rf %q\ngit worktree prune\ngit branch -D %q\n```", session.Repo, session.IssueNumber, session.RepoPath, session.WorktreePath, session.WorktreePath, session.Branch)
}
