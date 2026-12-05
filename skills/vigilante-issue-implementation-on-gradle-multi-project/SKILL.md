---
name: vigilante-issue-implementation-on-gradle-multi-project
description: Implement a GitHub issue end-to-end when Vigilante dispatches work for a watched Gradle multi-project repository. Use the provided worktree, respect repository instructions, comment on the issue as work progresses, and report failures back to GitHub.
---

# Vigilante Gradle Multi-Project Issue Implementation

## Overview
Implement one GitHub issue from Vigilante dispatch through validated code changes, a pushed branch, and an opened pull request from the provided worktree. Always work inside the assigned worktree, respect repository instructions, and keep the GitHub issue updated with start, plan, progress, PR, and failure comments.

## Gradle Multi-Project Focus
- Read the repo/process context supplied in the prompt before changing code.
- Use `settings.gradle` or `settings.gradle.kts`, included project names, and repo docs to identify the relevant Gradle subproject scope before editing.
- Prefer repo-defined Gradle tasks and existing module names over guessed task or path conventions.
- Keep implementation and validation scoped to the affected subproject(s) when possible, then expand only if shared code or integration boundaries require it.
- Avoid JS workspace assumptions that do not apply to Gradle repositories.

## Worktree Lifecycle
- Use the supplied worktree path exactly as given, whatever its layout. It may be `<repo>/.worktrees/vigilante/issue-<n>` or a reusable Treehouse pool slot outside the repository; never derive or assume the path.
- Vigilante owns worktree acquisition and release. Do not independently acquire, return, destroy, move, or recreate the assigned worktree: do not run `treehouse get`, `treehouse return`, `treehouse destroy`, `git worktree add`, or `git worktree remove` for it, and do not delete the directory.
- A pooled slot may retain dependencies and build caches from earlier occupants. Treat them only as a speed-up: they do not mean services are running or that setup and validation may be skipped.

## Workflow
1. Inspect issue and repository constraints
- Read the issue details supplied by Vigilante and confirm the issue scope before coding.
- Read development constraints from repository markdown files before making changes:
  - `AGENTS.md` when present
  - `README.md`
  - other root or area-specific docs that affect touched files
- If repository instructions conflict, follow the more specific instruction.

2. Announce session start on GitHub
- Post a comment on the issue as soon as work begins using `vigilante gh issue comment`.
- Include that Vigilante launched the session, the working branch, and that implementation is in progress.

3. Post an implementation plan early
- After inspecting the issue and repository constraints, post a concise implementation plan to the issue using `vigilante gh issue comment`.
- The plan comment should describe the Gradle subproject scope and validation approach before substantial coding work begins.

4. Detect a stacked base branch
- Scan the issue body for an explicit, single-line directive of the form `Base branch: <branch-name>` (label is case-insensitive; `<branch-name>` is trimmed and may be surrounded by backticks).
- Only honor the directive when it appears as its own top-level line in the issue body. Do not infer a stacked base from prose or sub-issue links.
- If no directive is present, branch from and target the watch target's base branch as today.
- When the directive is present:
  - Run `git fetch origin <base>` inside the assigned worktree before code changes.
  - If the fetch fails because the branch does not exist on the remote, stop work, post a failure comment on the issue, and do not silently fall back to the default branch.
  - Re-root the work branch onto `origin/<base>` with `git reset --hard origin/<base>` (no commits yet) or `git rebase origin/<base>` (commits present).
  - Use `<base>` as the PR target later and mention it in the implementation-plan comment.

5. Implement inside the assigned worktree only
- Use only the provided worktree path.
- Never edit the root checkout when a worktree was assigned.
- Keep changes scoped to the issue.
- Prefer native repository tooling and avoid unnecessary new dependencies.
- When local databases or other service-backed dependencies are required, call the bundled `vigilante-local-service-dependencies` skill before inventing ad hoc setup.
- If the repository expects `docker-compose-launch` for service-backed development or tests, use that repo-defined flow instead of replacing it with generic compose commands.

6. Validate incrementally
- Run the most relevant Gradle tasks for the affected subproject(s) first, such as repo-defined `test`, `check`, `build`, or narrower module tasks.
- Log the selected subproject(s) and Gradle task scope in issue progress updates when validation starts or changes.
- If validation fails, first inspect the per-issue session log with `vigilante logs --repo <owner/name> --issue <n>` to determine whether the problem is in the code, Gradle task selection, test setup, or environment before retrying.

7. Commit, push, and open a pull request
- Use `vigilante commit` for all commit-producing operations. Do not use `git commit` or GitHub CLI commit flows directly.
- Commit only issue-relevant changes in the assigned branch.
- Any commit or amend must preserve the user's existing git author, committer, and signing configuration. Commit on behalf of the user and do not overwrite `git config` with a coding-agent identity.
- Do not add `Co-authored by:` trailers or any other agent attribution for Codex, Claude, Gemini, or similar coding-agent identities.
- Push the assigned branch to the remote.
- Open a pull request targeting the repository default branch unless the issue specified a stacked base branch in step 4 or other repository instructions say otherwise.
- When a stacked base branch was specified, pass `--base <base>` to `vigilante gh pr create` and state in the PR body and the PR-opened issue comment that the PR is stacked on `<base>`.

8. Report progress and failures clearly
- Use `vigilante gh issue comment` for progress updates, milestone updates, PR creation, and execution failures.
- If execution is blocked, validation fails, or a resumed session is unclear, inspect `vigilante logs --repo <owner/name> --issue <n>` before retrying or reporting the blocker.
- A `Base branch:` directive that points at a branch missing from the remote is a blocker: comment a failure on the issue and stop instead of falling back to the default branch.
- When a blocker cannot be resolved inside this session (for example a prerequisite that lives in an unmerged pull request, a `Base branch:` that is missing or lacks content the issue depends on, or another dependency outside your control), declare it to Vigilante before exiting: write `.vigilante/blocked.json` at the worktree root containing `{"kind": "dependency_missing", "summary": "<one line naming the blocker>", "detail": "<what is missing and what would unblock it>"}` (use `"kind": "agent_declared"` for blockers that are not a missing dependency). Do not commit the file. Vigilante removes it, marks the session blocked with your reason, posts the blocked comment, and does not rerun the session until a human comments `@vigilanteai resume`. Exiting without a pull request and without this file is treated as incomplete work and is rerun automatically, so never rely on a free-text blocked comment alone.
- Keep comments concise, factual, and tied to real progress.
