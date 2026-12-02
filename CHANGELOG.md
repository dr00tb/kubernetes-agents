# Changelog

All notable changes to axh. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/); while it is 0.x, a minor release
may change configuration or the agent interface, and says how under
**Changed**.

Releases are cut by pushing a `vX.Y.Z` tag. The release workflow publishes
`ghcr.io/dr00tb/axh:X.Y.Z` and a GitHub release whose notes are that
version's section below, so add one before tagging.

## [Unreleased]

### Removed

- axh no longer strips "Generated with Claude Code" and Co-Authored-By lines
  from pull request descriptions. Turn attribution off in the agent's own
  settings instead (Claude Code: `attribution` in `settings.json`).

## [0.2.0] - 2026-12-02

### Added

- **MCP tools.** Sandboxes reach the agent's tools (`notify`, `ask`,
  `propose_restart`) over MCP at `/mcp`, authenticated by the task token.
  `axh agent loop` registers them with Claude Code, together with any MCP
  servers the Workspace declares. Fetching the repository and opening pull
  requests stay `axh agent` commands, since they read files in the sandbox.
- **Reconciliation with AX.** A task axh considers running is closed, with a
  message to the owner, when AX reports its sandbox crashed or gone, when it
  has been suspended for over two minutes without ending its turn, or when it
  has shown no activity for `RUN_TIMEOUT` (default 45m), in which case it is
  also suspended. Previously such a task held a slot forever.
- **Start and resume failures** close a task after three attempts in a row,
  with a message to the owner, instead of being retried every five seconds.
- **Cleanup.** Hourly, axh deletes workspaces of each kind that are neither
  current nor used by a task it tracks, and AX tasks labelled `axh-kind` that
  it no longer tracks.
- **Repositories per kind.** `kind.yaml` takes `repos` (the first is the
  default), `prPaths` and `prNote`. `axh run -repo owner/name` picks one of
  the kind's repositories; tasks get it as `AXH_REPO`.
- `GET /task/turn` and `POST /task/turn-start`, so the harness, not a marker
  file, knows whether the agent sent a message during its turn.

### Changed

- `prPaths: []` in `kind.yaml` allows pull requests to any path outside
  `.github/`; unset, the kind uses `PR_PATH_PREFIXES` as before.
- The pull request footer no longer mentions ArgoCD; kinds that deploy on
  merge say so in `prNote`.
- `axh agent` no longer writes `/workspace/.agent/sent`.

### Fixed

- Streamed responses were not flushed through the request logger, which
  would have stalled MCP clients.

## [0.1.0] - 2026-12-02

### Added

- First release: the Go port of the Python on-call receiver, generalised to
  task kinds.
- `axh serve`: Alertmanager alerts (`/alertmanager[/{kind}]`) and the owner
  API (`/api/tasks`) start tasks; their lifecycles run through the AX gRPC
  API within `MAX_RUNNING` and `MAX_TASKS_PER_HOUR`; an alert is investigated
  once until it resolves.
- Signal both ways: tasks message the owner, replies (quoted, or to the task
  that last asked) resume them, and approved restarts run with axh's service
  account.
- Pull requests opened with a token only axh holds, limited by path, with
  "Generated with Claude Code" lines removed.
- `axh agent`: the sandbox-side commands (notify, ask, propose-restart, repo,
  pull-request, loop), served by axh at `/bin/axh` for workspaces to
  download.
- `axh run` and `axh tasks` for the owner.
- State in SQLite. A resolved alert stays forgotten across restarts, the bug
  that suppressed the receiver's alerts.

[Unreleased]: https://github.com/dr00tb/axh/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/dr00tb/axh/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/dr00tb/axh/releases/tag/v0.1.0
