// Package state is vigilante's durable record: watch targets, per-issue sessions,
// and the configuration the daemon reads on every scan.
//
// The daemon is expected to be restarted, upgraded, and killed mid-session, so
// this package is the source of truth for what work exists and how far it got.
// Types here are persisted, which makes them the part of the codebase most
// sensitive to backward-incompatible change.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nicobistolfi/vigilante/internal/backend"
	"github.com/nicobistolfi/vigilante/internal/environment"
	"github.com/nicobistolfi/vigilante/internal/logging"
	"github.com/nicobistolfi/vigilante/internal/logtime"
	"github.com/nicobistolfi/vigilante/internal/repo"
)

type WatchTarget struct {
	Path                  string              `json:"path"`
	Repo                  string              `json:"repo"`
	BranchMode            BranchMode          `json:"branch_mode,omitempty"`
	Branch                string              `json:"branch"`
	ForkMode              bool                `json:"fork_mode,omitempty"`
	ForkOwner             string              `json:"fork_owner,omitempty"`
	PushRemote            string              `json:"push_remote,omitempty"`
	PushRepo              string              `json:"push_repo,omitempty"`
	UpstreamRepo          string              `json:"upstream_repo,omitempty"`
	Classification        repo.Classification `json:"classification,omitempty"`
	Provider              string              `json:"provider,omitempty"`
	Labels                []string            `json:"labels,omitempty"`
	Assignee              string              `json:"assignee,omitempty"`
	ResolvedAssigneeLogin string              `json:"resolved_assignee_login,omitempty"`
	MaxParallel           int                 `json:"max_parallel_sessions"`
	LastScanAt            string              `json:"last_scan_at,omitempty"`
	AddedAt               string              `json:"added_at,omitempty"`
	IssueBackend          string              `json:"issue_backend,omitempty"`
	IssueStage            string              `json:"issue_tracker_stage,omitempty"`
	GitBackend            string              `json:"git_backend,omitempty"`
	PRBackend             string              `json:"pr_backend,omitempty"`
	ProjectRef            string              `json:"project_ref,omitempty"`
	SandboxMode           bool                `json:"sandbox_mode,omitempty"`
	SandboxImage          string              `json:"sandbox_image,omitempty"`
	// AgentProfile names an entry of ServiceConfig.AgentProfiles that customizes
	// how coding agents are launched for this target. Empty means the default
	// invocation.
	AgentProfile string              `json:"agent_profile,omitempty"`
	CommentSweep *CommentSweepCursor `json:"comment_sweep,omitempty"`
}

// CommentSweepCursor records where the repository-wide comment sweep left off.
// Since is the `since` query value sent to GitHub; it only advances after a
// response that carried comments, so the ETags stay valid for the same URL and
// unchanged repositories answer 304 Not Modified, which GitHub does not meter.
type CommentSweepCursor struct {
	Since              string `json:"since,omitempty"`
	IssueCommentsETag  string `json:"issue_comments_etag,omitempty"`
	ReviewCommentsETag string `json:"review_comments_etag,omitempty"`
	LastSweepAt        string `json:"last_sweep_at,omitempty"`
}

type BranchMode string

const (
	BranchModeAuto   BranchMode = "auto"
	BranchModePinned BranchMode = "pinned"
)

// EffectiveIssueBackend returns the issue-tracking backend for this target.
// Defaults to "github" when not explicitly configured.
func (t WatchTarget) EffectiveIssueBackend() string {
	if b := strings.TrimSpace(t.IssueBackend); b != "" {
		return b
	}
	return "github"
}

// EffectiveIssueStage returns the configured issue-tracker stage.
// Linear-backed targets default to "Todo" when the field is not set.
func (t WatchTarget) EffectiveIssueStage() string {
	stage := strings.TrimSpace(t.IssueStage)
	if stage != "" {
		return stage
	}
	if t.EffectiveIssueBackend() == "linear" {
		return "Todo"
	}
	return ""
}

// EffectiveGitBackend returns the git-hosting backend for this target.
// Defaults to "github" when not explicitly configured.
func (t WatchTarget) EffectiveGitBackend() string {
	if b := strings.TrimSpace(t.GitBackend); b != "" {
		return b
	}
	return "github"
}

// EffectivePRBackend returns the pull-request backend for this target.
// Defaults to "github" when not explicitly configured.
func (t WatchTarget) EffectivePRBackend() string {
	if b := strings.TrimSpace(t.PRBackend); b != "" {
		return b
	}
	return "github"
}

// EffectiveProjectRef returns the backend-specific project reference.
// For GitHub targets this falls back to the Repo slug.
func (t WatchTarget) EffectiveProjectRef() string {
	if ref := strings.TrimSpace(t.ProjectRef); ref != "" {
		return ref
	}
	return t.Repo
}

func (t WatchTarget) EffectiveBranchMode() BranchMode {
	switch t.BranchMode {
	case BranchModeAuto:
		return BranchModeAuto
	default:
		return BranchModePinned
	}
}

func (t WatchTarget) EffectivePushRemote() string {
	if remote := strings.TrimSpace(t.PushRemote); remote != "" {
		return remote
	}
	if t.ForkMode {
		return "fork"
	}
	return "origin"
}

const DefaultMaxParallelSessions = 0
const DefaultBlockedSessionInactivityTimeout = 20 * time.Minute

// DefaultFailedSessionPollRetention bounds how long a failed session keeps
// receiving background GitHub command polling after it ended.
const DefaultFailedSessionPollRetention = 14 * 24 * time.Hour

// ParseRetention parses a duration that may use a `d` (days) suffix in addition
// to Go duration syntax. Empty, invalid, or non-positive values return fallback.
func ParseRetention(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return fallback
	}
	if strings.HasSuffix(raw, "d") {
		days, err := strconv.ParseFloat(strings.TrimSuffix(raw, "d"), 64)
		if err != nil || days <= 0 {
			return fallback
		}
		return time.Duration(days * float64(24*time.Hour))
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

type ServiceConfig struct {
	GitHubBackgroundBudget           int    `json:"github_background_budget,omitempty"`
	GitHubGraphQLBackgroundBudget    int    `json:"github_graphql_background_budget,omitempty"`
	GitHubInactivePollInterval       string `json:"github_inactive_poll_interval,omitempty"`
	GitHubFailedSessionPollRetention string `json:"github_failed_session_poll_retention,omitempty"`
	BlockedSessionInactivityTimeout  string `json:"blocked_session_inactivity_timeout,omitempty"`
	PackageHardeningEnabled          *bool  `json:"package_hardening_enabled,omitempty"`
	SandboxEnabled                   *bool  `json:"sandbox_enabled,omitempty"`
	SandboxImage                     string `json:"sandbox_image,omitempty"`
	SandboxDefaultTTL                string `json:"sandbox_default_ttl,omitempty"`
	SandboxMemoryLimit               string `json:"sandbox_memory_limit,omitempty"`
	SandboxCPUs                      string `json:"sandbox_cpus,omitempty"`
	LogMaxTotalSize                  string `json:"log_max_total_size,omitempty"`
	LogMaxFileSize                   string `json:"log_max_file_size,omitempty"`
	LogMaxBackups                    *int   `json:"log_max_backups,omitempty"`
	// IncompleteRerunLimit caps automatic reruns of an incomplete session
	// before it is blocked; nil means DefaultIncompleteRerunLimit.
	IncompleteRerunLimit *int `json:"incomplete_rerun_limit,omitempty"`
	// IncompleteRerunBackoff is the delay before the first automatic rerun of
	// an incomplete session; each later rerun doubles it.
	IncompleteRerunBackoff string `json:"incomplete_rerun_backoff,omitempty"`
	// AgentProfiles are named per-provider agent invocation settings that a
	// watch target selects explicitly or through a repository regex.
	AgentProfiles map[string]AgentProfile `json:"agent_profiles,omitempty"`
}

// LogRotationLimits returns the log rotation limits for the logs directory.
// Unset or malformed values fall back to the built-in defaults — a bad config
// value must never disable rotation or stop the daemon from logging.
func (c ServiceConfig) LogRotationLimits() logging.Limits {
	limits := logging.DefaultLimits()
	if size, err := logging.ParseSize(c.LogMaxTotalSize); err == nil && size > 0 {
		limits.MaxTotalSize = size
	}
	if size, err := logging.ParseSize(c.LogMaxFileSize); err == nil && size > 0 {
		limits.MaxFileSize = size
	}
	if c.LogMaxBackups != nil && *c.LogMaxBackups >= 0 {
		limits.MaxBackups = *c.LogMaxBackups
	}
	return limits
}

const (
	// DefaultIncompleteRerunLimit is how many automatic reruns an incomplete
	// session gets before it is blocked.
	DefaultIncompleteRerunLimit = 3
	// DefaultIncompleteRerunBackoff is the delay before the first automatic
	// rerun of an incomplete session.
	DefaultIncompleteRerunBackoff = 5 * time.Minute
	// maxIncompleteRerunBackoff bounds the doubling rerun delay.
	maxIncompleteRerunBackoff = 2 * time.Hour
)

// IncompleteRerunPolicy returns the automatic rerun limit and base backoff for
// incomplete sessions. Unset or malformed values fall back to the defaults.
func (c ServiceConfig) IncompleteRerunPolicy() (int, time.Duration) {
	limit := DefaultIncompleteRerunLimit
	if c.IncompleteRerunLimit != nil && *c.IncompleteRerunLimit >= 0 {
		limit = *c.IncompleteRerunLimit
	}
	backoff := DefaultIncompleteRerunBackoff
	if parsed, err := time.ParseDuration(strings.TrimSpace(c.IncompleteRerunBackoff)); err == nil && parsed > 0 {
		backoff = parsed
	}
	return limit, backoff
}

// IncompleteRerunDelay returns how long to wait after an attempt ends before
// the next automatic rerun, given how many reruns already happened: the base
// backoff doubles per rerun, bounded at two hours.
func IncompleteRerunDelay(base time.Duration, reruns int) time.Duration {
	delay := base
	for i := 0; i < reruns && delay < maxIncompleteRerunBackoff; i++ {
		delay *= 2
	}
	if delay > maxIncompleteRerunBackoff {
		delay = maxIncompleteRerunBackoff
	}
	return delay
}

// IsSandboxEnabled returns whether sandbox mode is enabled.
// Defaults to false when not explicitly set.
func (c ServiceConfig) IsSandboxEnabled() bool {
	if c.SandboxEnabled == nil {
		return false
	}
	return *c.SandboxEnabled
}

// IsPackageHardeningEnabled returns whether the deterministic JS/TS package
// hardening feature is enabled. Defaults to true when not explicitly set.
func (c ServiceConfig) IsPackageHardeningEnabled() bool {
	if c.PackageHardeningEnabled == nil {
		return true
	}
	return *c.PackageHardeningEnabled
}

type SessionStatus string

const (
	SessionStatusRunning    SessionStatus = "running"
	SessionStatusBlocked    SessionStatus = "blocked"
	SessionStatusResuming   SessionStatus = "resuming"
	SessionStatusSuccess    SessionStatus = "success"
	SessionStatusIncomplete SessionStatus = "incomplete"
	SessionStatusFailed     SessionStatus = "failed"
	SessionStatusClosed     SessionStatus = "closed"
)

// IsActive reports whether a session is still in flight and therefore may still
// be writing to its session log.
func (s SessionStatus) IsActive() bool {
	switch s {
	case SessionStatusRunning, SessionStatusBlocked, SessionStatusResuming:
		return true
	default:
		return false
	}
}

type BlockedReason struct {
	Kind      string `json:"kind,omitempty"`
	Operation string `json:"operation,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type CachedIssueDetails struct {
	FetchedAt string                  `json:"fetched_at,omitempty"`
	Details   backend.WorkItemDetails `json:"details"`
}

// WorktreeLease identifies the exact pooled worktree allocation a session owns,
// so Vigilante can resume in it and later release exactly that allocation.
// Ownership is never inferred from the worktree path or from whichever
// executable happens to be installed.
type WorktreeLease struct {
	// Backend names the manager that issued the lease, e.g. "treehouse".
	Backend string `json:"backend"`
	// ID is the lease identity returned at acquisition. Release is guarded by
	// it so a slot that was reused by someone else is never touched.
	ID string `json:"id"`
	// Holder is the label Vigilante recorded as the lease holder. It is unique
	// per acquisition and lets an ambiguous acquisition be reconciled.
	Holder string `json:"holder,omitempty"`
	// LeasedAt is the acquisition time reported by the manager.
	LeasedAt string `json:"leased_at,omitempty"`
	// ReleasedAt is set once the lease has been returned to the pool, or once
	// Vigilante observed that the lease is no longer held. After that the
	// session no longer owns the path and must not modify it.
	ReleasedAt string `json:"released_at,omitempty"`
	// ReleaseNote explains how the lease ended when it was not a plain return.
	ReleaseNote string `json:"release_note,omitempty"`
}

// Active reports whether the lease is still held by the session.
func (l *WorktreeLease) Active() bool {
	return l != nil && strings.TrimSpace(l.ID) != "" && strings.TrimSpace(l.ReleasedAt) == ""
}

type Session struct {
	RepoPath         string `json:"repo_path"`
	Repo             string `json:"repo"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	AgentProfile     string `json:"agent_profile,omitempty"`
	AgentProfileAuto bool   `json:"agent_profile_auto,omitempty"`
	IssueBackend     string `json:"issue_backend,omitempty"`
	GitBackend       string `json:"git_backend,omitempty"`
	PRBackend        string `json:"pr_backend,omitempty"`
	IssueNumber      int    `json:"issue_number"`
	IssueTitle       string `json:"issue_title,omitempty"`
	IssueBody        string `json:"issue_body,omitempty"`
	IssueURL         string `json:"issue_url,omitempty"`
	BaseBranch       string `json:"base_branch,omitempty"`
	Branch           string `json:"branch"`
	WorktreePath     string `json:"worktree_path"`
	// WorktreeLease records ownership of a pooled worktree that an external
	// manager such as Treehouse allocated for this session. It is nil for
	// sessions whose worktree Vigilante created directly with git, including
	// every session recorded before pooled worktrees existed.
	WorktreeLease                  *WorktreeLease      `json:"worktree_lease,omitempty"`
	ForkMode                       bool                `json:"fork_mode,omitempty"`
	ForkOwner                      string              `json:"fork_owner,omitempty"`
	PushRemote                     string              `json:"push_remote,omitempty"`
	PushRepo                       string              `json:"push_repo,omitempty"`
	UpstreamRepo                   string              `json:"upstream_repo,omitempty"`
	UpstreamPRNumber               int                 `json:"upstream_pr_number,omitempty"`
	UpstreamPRURL                  string              `json:"upstream_pr_url,omitempty"`
	UpstreamPRError                string              `json:"upstream_pr_error,omitempty"`
	ContributingGuide              string              `json:"contributing_guide,omitempty"`
	ContributingGuidePath          string              `json:"contributing_guide_path,omitempty"`
	ReusedRemoteBranch             string              `json:"reused_remote_branch,omitempty"`
	BranchDiffSummary              string              `json:"branch_diff_summary,omitempty"`
	ContinuationSource             string              `json:"continuation_source,omitempty"`
	Status                         SessionStatus       `json:"status"`
	PullRequestNumber              int                 `json:"pull_request_number,omitempty"`
	PullRequestURL                 string              `json:"pull_request_url,omitempty"`
	PullRequestState               string              `json:"pull_request_state,omitempty"`
	PullRequestMergedAt            string              `json:"pull_request_merged_at,omitempty"`
	PullRequestHeadBranch          string              `json:"pull_request_head_branch,omitempty"`
	PullRequestBaseBranch          string              `json:"pull_request_base_branch,omitempty"`
	PullRequestMergeable           string              `json:"pull_request_mergeable,omitempty"`
	PullRequestMergeStateStatus    string              `json:"pull_request_merge_state_status,omitempty"`
	PullRequestReviewDecision      string              `json:"pull_request_review_decision,omitempty"`
	PullRequestChecksState         string              `json:"pull_request_checks_state,omitempty"`
	PullRequestStatusFingerprint   string              `json:"pull_request_status_fingerprint,omitempty"`
	PullRequestMaintenanceInFlight bool                `json:"pull_request_maintenance_in_flight,omitempty"`
	PullRequestLinkAttemptedForPR  int                 `json:"pull_request_link_attempted_for_pr,omitempty"`
	PullRequestLinkRepairedAt      string              `json:"pull_request_link_repaired_at,omitempty"`
	LastMaintainedAt               string              `json:"last_maintained_at,omitempty"`
	LastMaintenanceError           string              `json:"last_maintenance_error,omitempty"`
	LastCIRemediationFingerprint   string              `json:"last_ci_remediation_fingerprint,omitempty"`
	LastCIRemediationAttemptedAt   string              `json:"last_ci_remediation_attempted_at,omitempty"`
	CIRemediationAttempts          []CIAttempt         `json:"ci_remediation_attempts,omitempty"`
	BlockedAt                      string              `json:"blocked_at,omitempty"`
	BlockedStage                   string              `json:"blocked_stage,omitempty"`
	LastBlockedStage               string              `json:"last_blocked_stage,omitempty"`
	BlockedReason                  BlockedReason       `json:"blocked_reason,omitempty"`
	RetryPolicy                    string              `json:"retry_policy,omitempty"`
	NextCommentPollAt              string              `json:"next_comment_poll_at,omitempty"`
	FailedPollReconciledAt         string              `json:"failed_poll_reconciled_at,omitempty"`
	IssueLookupFailures            int                 `json:"issue_lookup_failures,omitempty"`
	IssueLookupBackoffUntil        string              `json:"issue_lookup_backoff_until,omitempty"`
	ResumeAfter                    string              `json:"resume_after,omitempty"`
	ResumeRequired                 bool                `json:"resume_required,omitempty"`
	ResumeHint                     string              `json:"resume_hint,omitempty"`
	LastResumeSource               string              `json:"last_resume_source,omitempty"`
	LastResumeCommentID            int64               `json:"last_resume_comment_id,omitempty"`
	LastResumeCommentAt            string              `json:"last_resume_comment_at,omitempty"`
	LastBlockedCommentFingerprint  string              `json:"last_blocked_comment_fingerprint,omitempty"`
	LastBlockedCommentedAt         string              `json:"last_blocked_commented_at,omitempty"`
	LastResumeFailureFingerprint   string              `json:"last_resume_failure_fingerprint,omitempty"`
	LastResumeFailureCommentedAt   string              `json:"last_resume_failure_commented_at,omitempty"`
	LastDispatchFailureFingerprint string              `json:"last_dispatch_failure_fingerprint,omitempty"`
	LastDispatchFailureCommentedAt string              `json:"last_dispatch_failure_commented_at,omitempty"`
	LastGitHubDelayResetAt         string              `json:"last_github_delay_reset_at,omitempty"`
	LastGitHubDelayCommentedAt     string              `json:"last_github_delay_commented_at,omitempty"`
	CachedIssueDetails             *CachedIssueDetails `json:"cached_issue_details,omitempty"`
	LastIterationCommentID         int64               `json:"last_iteration_comment_id,omitempty"`
	LastIterationCommentAt         string              `json:"last_iteration_comment_at,omitempty"`
	IterationPromptContext         string              `json:"iteration_prompt_context,omitempty"`
	IterationInProgress            bool                `json:"iteration_in_progress,omitempty"`
	LastCleanupSource              string              `json:"last_cleanup_source,omitempty"`
	LastCleanupCommentID           int64               `json:"last_cleanup_comment_id,omitempty"`
	LastCleanupCommentAt           string              `json:"last_cleanup_comment_at,omitempty"`
	LastRecreateSource             string              `json:"last_recreate_source,omitempty"`
	LastRecreateCommentID          int64               `json:"last_recreate_comment_id,omitempty"`
	LastRecreateCommentAt          string              `json:"last_recreate_comment_at,omitempty"`
	IncompleteReason               string              `json:"incomplete_reason,omitempty"`
	// IncompleteRerunCount counts automatic reruns of an incomplete session
	// since the last pull request or explicit resume.
	IncompleteRerunCount int `json:"incomplete_rerun_count,omitempty"`
	// LastAttemptFingerprint identifies the branch HEAD and worktree status at
	// the end of the latest attempt that ended without a pull request.
	LastAttemptFingerprint string `json:"last_attempt_fingerprint,omitempty"`
	// StackedBaseBranch is the branch named by the issue's `Base branch:`
	// directive, used to measure the session's progress.
	StackedBaseBranch            string `json:"stacked_base_branch,omitempty"`
	RecreatedAsIssue             int    `json:"recreated_as_issue,omitempty"`
	RecreatedAsIssueURL          string `json:"recreated_as_issue_url,omitempty"`
	StaleAutoRestartAttempts     int    `json:"stale_auto_restart_attempts,omitempty"`
	StaleAutoRestartPendingSince string `json:"stale_auto_restart_pending_since,omitempty"`
	StaleAutoRestartStoppedAt    string `json:"stale_auto_restart_stopped_at,omitempty"`
	RecoveredAt                  string `json:"recovered_at,omitempty"`
	MonitoringStoppedAt          string `json:"monitoring_stopped_at,omitempty"`
	CleanupCompletedAt           string `json:"cleanup_completed_at,omitempty"`
	CleanupAttempts              int    `json:"cleanup_attempts,omitempty"`
	CleanupError                 string `json:"cleanup_error,omitempty"`
	ProcessID                    int    `json:"process_id,omitempty"`
	StartedAt                    string `json:"started_at,omitempty"`
	LastHeartbeatAt              string `json:"last_heartbeat_at,omitempty"`
	EndedAt                      string `json:"ended_at,omitempty"`
	UpdatedAt                    string `json:"updated_at,omitempty"`
	LastError                    string `json:"last_error,omitempty"`
	SandboxMode                  bool   `json:"sandbox_mode,omitempty"`
	SandboxSessionID             string `json:"sandbox_session_id,omitempty"`
	SandboxContainerName         string `json:"sandbox_container_name,omitempty"`
	SandboxContainerID           string `json:"sandbox_container_id,omitempty"`
	SandboxExpiresAt             string `json:"sandbox_expires_at,omitempty"`
}

// CIAttempt records one handled PR-head/check observation.
type CIAttempt struct {
	Observation string `json:"observation"`
	HeadSHA     string `json:"head_sha,omitempty"`
	Checks      string `json:"checks"`
	AttemptedAt string `json:"attempted_at"`
}

// Store is the handle to Vigilante's durable state under the state root: the
// SQLite database (see DatabaseFileName) plus the logs directory.
type Store struct {
	root string
	db   dbHandle
}

func NewStore() *Store {
	return &Store{root: discoverStateRoot()}
}

func (s *Store) Root() string {
	return s.root
}

func (s *Store) CodexHome() string {
	if value := os.Getenv("CODEX_HOME"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.root, ".codex")
	}
	return filepath.Join(home, ".codex")
}

func (s *Store) ClaudeHome() string {
	if value := os.Getenv("CLAUDE_HOME"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.root, ".claude")
	}
	return filepath.Join(home, ".claude")
}

func (s *Store) GeminiHome() string {
	if value := os.Getenv("GEMINI_HOME"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.root, ".gemini")
	}
	return filepath.Join(home, ".gemini")
}

// OpenCodeHome returns the directory where OpenCode stores configuration and
// extensions (skills, commands, agents). OPENCODE_HOME overrides the default,
// which is the documented OpenCode config dir at ~/.config/opencode.
func (s *Store) OpenCodeHome() string {
	if value := os.Getenv("OPENCODE_HOME"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(s.root, ".config", "opencode")
	}
	return filepath.Join(home, ".config", "opencode")
}

// EnsureLayout creates the state root and logs directory and opens the
// database, which applies migrations and imports any legacy JSON files, so a
// fresh root is fully laid out on return.
func (s *Store) EnsureLayout() error {
	for _, dir := range []string{s.root, s.LogsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	_, err := s.database()
	return err
}

func (s *Store) LogsDir() string {
	return filepath.Join(s.root, "logs")
}

func (s *Store) DaemonLogPath() string {
	return filepath.Join(s.LogsDir(), "vigilante.log")
}

func (s *Store) AccessLogPath() string {
	return filepath.Join(s.LogsDir(), "access.jsonl")
}

var invalidSessionLogNameChars = regexp.MustCompile(`[^A-Za-z0-9]+`)

func (s *Store) SessionLogPath(repoSlug string, issueNumber int) string {
	return filepath.Join(s.LogsDir(), fmt.Sprintf("%s-issue-%d.log", sanitizeSessionLogRepoSlug(repoSlug), issueNumber))
}

func sanitizeSessionLogRepoSlug(repoSlug string) string {
	parts := strings.Split(strings.TrimSpace(repoSlug), "/")
	sanitized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = invalidSessionLogNameChars.ReplaceAllString(strings.TrimSpace(part), "-")
		part = strings.Trim(part, "-")
		if part == "" {
			continue
		}
		sanitized = append(sanitized, part)
	}
	if len(sanitized) == 0 {
		return "unknown-repo"
	}
	return strings.Join(sanitized, "-")
}

func (s *Store) scanLockPath() string {
	return filepath.Join(s.root, "scan.lock")
}

// HardeningPRState tracks the package hardening state for a single PR.
type HardeningPRState struct {
	Repo              string `json:"repo"`
	PRNumber          int    `json:"pr_number"`
	CommentID         int64  `json:"comment_id,omitempty"`
	CommentedAt       string `json:"commented_at,omitempty"`
	LabelApplied      bool   `json:"label_applied,omitempty"`
	RemediationSentAt string `json:"remediation_sent_at,omitempty"`
	FindingsCount     int    `json:"findings_count,omitempty"`
}

// HardeningState maps "repo#number" to per-PR hardening state.
type HardeningState map[string]HardeningPRState

// HardeningPRKey builds a state map key from a repo and PR number.
func HardeningPRKey(repo string, prNumber int) string {
	return fmt.Sprintf("%s#%d", repo, prNumber)
}

func normalizeMaxParallelSessions(value int) int {
	if value < 0 {
		return 1
	}
	if value == 0 {
		return DefaultMaxParallelSessions
	}
	return value
}

func normalizeBlockedSessionInactivityTimeout(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultBlockedSessionInactivityTimeout.String()
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return DefaultBlockedSessionInactivityTimeout.String()
	}
	return parsed.String()
}

func defaultServiceConfig() ServiceConfig {
	return ServiceConfig{
		BlockedSessionInactivityTimeout: DefaultBlockedSessionInactivityTimeout.String(),
	}
}

func discoverStateRoot() string {
	if value := os.Getenv("VIGILANTE_HOME"); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".vigilante"
	}
	return filepath.Join(home, ".vigilante")
}

func writeJSONFile(path string, value any) error {
	return writeJSONFileMode(path, value, 0o644)
}

func writeJSONFileMode(path string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), mode)
}

// writeFileAtomic writes data to a temp file in path's directory with mode and
// renames it over path, so readers never see a partial file.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func (s *Store) AppendDaemonLog(format string, args ...any) {
	appendLogFile(s.DaemonLogPath(), fmt.Sprintf(format, args...))
}

func (s *Store) AppendAccessLogEntry(value environment.AccessLogEntry) {
	appendJSONLine(s.AccessLogPath(), value)
}

// appendLogFile writes one rotation-aware log line. The line is written in a
// single call so a rotation can never split it across two files.
func appendLogFile(path string, message string) {
	line := fmt.Sprintf("[%s] %s\n", logtime.FormatLocal(time.Now()), strings.TrimSpace(message))
	_, _ = logging.Append(path, []byte(line))
}

func appendJSONLine(path string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	_, _ = logging.Append(path, append(data, '\n'))
}

// LiveLogPaths returns the log files a directory sweep must never evict: the
// current daemon log, the access log, and the session log of every session that
// is not finished yet.
func (s *Store) LiveLogPaths() []string {
	paths := []string{s.DaemonLogPath(), s.AccessLogPath()}
	sessions, err := s.ListSessions()
	if err != nil {
		return paths
	}
	for _, session := range sessions {
		if !session.Status.IsActive() {
			continue
		}
		paths = append(paths, s.SessionLogPath(session.Repo, session.IssueNumber))
	}
	return paths
}

// SweepLogs brings the logs directory back within the configured total budget.
// It is best-effort and reports what it reclaimed so callers can log it.
func (s *Store) SweepLogs(limits logging.Limits) (logging.SweepResult, error) {
	return logging.Sweep(s.LogsDir(), limits, s.LiveLogPaths())
}

func (s *Store) TryWithScanLock(fn func() error) (bool, error) {
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(s.scanLockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	return true, fn()
}
