---
name: vigilante-issue-implementation-on-gradle
description: Implement a GitHub issue end-to-end when Vigilante dispatches work for a Gradle monorepo.
---

# Vigilante Gradle Monorepo Issue Implementation

## Focus
- Read the prompt for the detected stack, workspace hints, and shared local-service contract before changing code.
- Limit edits and validation to the affected Gradle projects unless broader changes are required.
- If local services are required, call `vigilante-local-service-dependencies` first and then use the shared `docker-compose-launch` contract instead of writing ad hoc Compose logic.

## Worktree Lifecycle
- Use the supplied worktree path exactly as given, whatever its layout. It may be `<repo>/.worktrees/vigilante/issue-<n>` or a reusable Treehouse pool slot outside the repository; never derive or assume the path.
- Vigilante owns worktree acquisition and release. Do not independently acquire, return, destroy, move, or recreate the assigned worktree: do not run `treehouse get`, `treehouse return`, `treehouse destroy`, `git worktree add`, or `git worktree remove` for it, and do not delete the directory.
- A pooled slot may retain dependencies and build caches from earlier occupants. Treat them only as a speed-up: they do not mean services are running or that setup and validation may be skipped.

## Workflow
- Follow the base `vigilante-issue-implementation-on-monorepo` workflow for issue comments, validation, push, and PR creation, including stacked base-branch detection (`Base branch:` directive in the issue body).
- Use `vigilante commit` for all commit-producing operations. Do not use `git commit` or GitHub CLI commit flows directly.
- Any commit or amend must preserve the user's existing git author, committer, and signing configuration. Commit on behalf of the user and do not overwrite `git config` with a coding-agent identity.
- Do not add `Co-authored by:` trailers or any other agent attribution for Codex, Claude, Gemini, or similar coding-agent identities.
- Use Gradle-native project commands when they exist and match the touched modules.
- Keep service startup scoped to the assigned worktree and only for implementation or test dependencies.
