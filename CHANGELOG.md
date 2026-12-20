# Changelog

All notable changes to kubernetes-agents: asre and ard. The repository was
called axh up to 0.2.0 and asre up to 0.4.9. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/); while it is 0.x, a minor release
may change configuration or the agent interface, and says how under
**Changed**.

Releases are cut by pushing a `vX.Y.Z` tag. The release workflow publishes
`ghcr.io/dr00tb/kubernetes-agents:X.Y.Z` and a GitHub release whose notes are that
version's section below, so add one before tagging.

## [Unreleased]

## [0.6.0] - 2026-12-20

### Added

- Built-in agent tools: `Bash`, `Read`, `Write`, `Edit`, `Glob` and `Grep`.
  `Read` opens text files, images and PDFs. Tools from the server's `/mcp` and
  from the Workspace's MCP servers (`AX_MCP_CONFIG_FILE`) are exposed to the
  model as `mcp__<server>__<tool>`.
- Agent instructions: `AGENTS.md` or `CLAUDE.md` in the workspace (including
  `.claude/CLAUDE.md` and `.claude/AGENTS.md`) and in the checked-out
  repository (`repo/AGENTS.md`, `repo/CLAUDE.md`) are loaded into the system
  prompt.

### Changed

- **The agent loop is built in and provider-agnostic**, replacing the Claude
  Code CLI subprocess. It speaks the OpenAI Chat Completions or Anthropic
  Messages wire protocol directly over HTTP. Progress, status, tool-call and
  token counts and the fallback message when an agent sends nothing all come
  from the new loop.
- **Model providers are configured with `LLM_*` environment variables**,
  replacing the Claude-specific ones:
  - `LLM_PROVIDER`: `openai` (Chat Completions compatible) or `anthropic`
    (Messages compatible);
  - `LLM_BASE_URL`: the endpoint's base URL;
  - `LLM_MODEL`: the model name;
  - `LLM_API_KEY`: the key, which may be empty for local endpoints;
  - `LLM_MAX_TOKENS`: optional cap on tokens per model reply.

  There is no default provider, base URL or model. Secrets are still injected
  by the AX Gateway, not placed in `agent.yaml`, and the Gateway must allow
  egress to `LLM_BASE_URL`. For example, DeepSeek works over its
  OpenAI-compatible endpoint (`https://api.deepseek.com` with
  `LLM_PROVIDER: openai`) or its Anthropic-compatible one
  (`https://api.deepseek.com/anthropic` with `LLM_PROVIDER: anthropic`).
- A task's conversation is now kept in `/workspace/.agent/conversation.json`
  instead of a Claude Code session, so it survives suspends and resumes.
  `transcript.log` in the same directory now holds the loop's events as JSON
  lines (user, assistant, tool, result, error) instead of Claude Code's event
  stream, and `errors.log` records errors.
- MCP tools are still provided by the server at `/mcp` and by the Workspace's
  own MCP servers; the loop connects to them directly, without writing an MCP
  config file for Claude Code.
- Claude Code no longer needs to be installed in the workspace. The workspace
  still needs the tools agents use, such as `git` and `kubectl`.
- `LLM_*` settings are part of each task's environment, fixed when the task
  is created: changing the provider applies to new tasks, so cancel and
  restart tasks started before the change (their old Claude Code session is
  not migrated into `conversation.json`).

### Fixed

- A turn interrupted by a crash or suspend while a tool call is out is
  repaired when the task resumes: the unanswered call gets an error result, so
  the next model request is a valid conversation.
- Model tool calls with missing or duplicate ids, or arguments that are not a
  JSON object, are normalized before they are saved or sent.
- Tool results are limited to 300,000 characters of text (with a truncation
  marker), so large outputs do not outgrow the context, and an empty model
  response is reported as an error rather than ending a turn silently.
- A turn that fails with an error writes it to `errors.log` and includes it in
  the fallback message, so the owner always sees why the agent stopped.
- A conversation that outgrows the model's context window is compacted
  locally (the goal and recent work are kept, old history and oversized tool
  results are omitted) and the request is retried, up to twice per turn.
- Tool calls with missing or reused ids across turns get fresh unique ids,
  empty tool results become `(no output)`, unsupported image content becomes
  a text placeholder, and tool calls interrupted between turns are repaired
  with error results before the next request.
- Glob and Grep work when their search directory is a symlink, PDF text
  extraction is bounded, and instruction files are read with size and UTF-8
  limits.

### Removed

- The Claude Code subprocess and the requirement to install it in the
  workspace, along with the Claude-specific `CLAUDE_CODE_OAUTH_TOKEN` and
  `CLAUDE_CONFIG_DIR` environment variables from `agent.yaml` and the README.

## [0.5.0] - 2026-12-06

### Changed

- The repository is now **kubernetes-agents**, since it holds two agents, asre
  and ard. The binaries, their commands and their configuration keep their
  names. To upgrade:
  - the image is `ghcr.io/dr00tb/kubernetes-agents`; `ghcr.io/dr00tb/asre`
    gets no releases after 0.4.9;
  - the Go module is `github.com/dr00tb/kubernetes-agents`.

## [0.4.9] - 2026-12-04

### Added

- Progress. While a turn runs, the agent loop reports what Claude Code is
  doing: how many tool calls, how many tokens, the latest call and the
  agent's latest words. The owner sees it three ways:
  - `status` on Signal shows it for every running task;
  - every `PROGRESS_EVERY` (default `15m`, `0` for never) of a turn, a
    **Progress** message;
  - once, a **Possibly stuck** message when the agent has made the very
    same call 8 times in a row.

  Quoting either message reaches the task, like any of its own.

### Changed

- `transcript.log` in a sandbox now holds Claude Code's event stream (JSON
  lines) instead of only each turn's final words.
- Reporting that nothing is happening does not count as activity, so
  `RUN_TIMEOUT` still stops an agent that hangs.

## [0.4.8] - 2026-12-04

### Fixed

- ard: `kubectl` without `-n` used the `default` namespace, where an agent
  may do nothing, so its first commands were refused. The kubeconfig now
  names the idea's namespace.

## [0.4.7] - 2026-12-04

### Added

- `web_fetch`, a tool for every agent when `FIRECRAWL_URL` is set: the
  server asks that [Firecrawl](https://github.com/firecrawl/firecrawl)
  instance for a page and returns it as markdown, 50,000 characters at a
  time. A sandbox can then read the web without its gateway allowing it
  onto the internet. Each fetch is logged with its task and address.

## [0.4.6] - 2026-12-04

### Fixed

- A task started before an upgrade kept running the agent program its
  workspace was built with, so it did not fetch attachments (or know
  anything else added since). The agent loop now replaces itself with the
  server's version when it starts or resumes.
- For tasks whose agent is older than that, the message naming attachments
  also says how to fetch one with `curl`.

## [0.4.5] - 2026-12-04

### Added

- Attachments. Pictures, PDFs and other files the owner sends on Signal,
  with an idea or a reply or on their own, are put in the agent's
  `/workspace/attachments` before its turn, and the message it gets names
  them. asre keeps no copy: it serves a task its own attachments from
  signal-cli.

### Fixed

- A message longer than about 2000 characters reached the agent cut off.
  Signal carries the whole text of such a message as an attachment, which
  is now read.

## [0.4.4] - 2026-12-04

### Added

- Read receipts. A message from the owner is marked read on Signal when
  something has acted on it: at once when asre answers it itself (`status`,
  `cancel`), and for a reply or an idea meant for an agent, when the agent
  picks it up and starts working. The owner sees them if read receipts are
  turned on in their Signal settings.

## [0.4.3] - 2026-12-04

### Fixed

- ard: a build whose pod could not start (an image that cannot be pulled,
  a missing Secret) left the agent waiting until the Job's deadline. It is
  now reported as failed, with the reason.

## [0.4.2] - 2026-12-04

### Added

- ard: `/site/<task token>/<path>` is the idea's own address for its agents.
  AX does not let a sandbox's gateway allow every host, and a gateway cannot
  name one host per idea, so the agents reach their proof of concept through
  ard instead.

## [0.4.1] - 2026-12-03

### Fixed

- Pull requests to a SHA-256 repository were refused: a commit id had to be
  40 characters.

## [0.4.0] - 2026-12-03

### Added

- `TURN_TIMEOUT` (default `30m`, as before) sets how long one turn of the
  agent may take.
- `ard`, a second application on the same engine and in the same image: the
  owner sends an idea, and a developer agent and a reviewer agent build and
  deploy a proof of concept in a namespace of its own. See the README.
- `maxPRCalls` and `doing` in `agent.yaml`: how often a task may update its
  pull request (default 5, as before) and what a running task is called in
  the status list (default "investigating", as before).

### Changed

- What an agent can propose is no longer built in: the restart is one
  registered action, and each action becomes a `propose_<name>` tool. The
  `propose_restart` tool and its parameters are unchanged.
- `asre agent propose-restart <ns> <kind>/<name> "<message>"` is
  `asre agent propose restart '{"namespace":…,"kind":…,"name":…}' "<message>"`.
- A proposal still waiting for an answer during the upgrade is dropped; the
  owner's answer reaches the agent as an ordinary reply.
- Sandboxes also get `ASRE_TASK`, the task's name.
- A task that was suspended before the upgrade and is answered after it sees
  "Reply from <owner> on Signal:" twice in front of the answer.

## [0.3.1] - 2026-12-03

### Added

- `status` on Signal, quoting nothing, is answered with the active tasks:
  what each is doing, since when, and its pull request.
- After asre could not listen to Signal for more than 30 seconds (a restart,
  signal-cli being down), it says so if a task is waiting for a reply.
  signal-cli keeps no history, so such a reply is lost and has to be sent
  again.

### Changed

- **An approved restart is a rolling restart**, what `kubectl rollout
  restart` does, instead of deleting every pod at once: a workload with
  several replicas stays up. asre's service account now needs `get` and
  `patch` on deployments, statefulsets and daemonsets, and no longer `list`
  and `delete` on pods. A workload with the update strategy `OnDelete` is
  refused, with the reason given to the agent.
- The repository copy and pull requests use the repository's default branch
  instead of assuming `main`.

### Fixed

- asre told the owner the workspace could not be prepared after a single
  failed attempt, which happens on most starts while ax-server is not yet
  reachable. It now waits for the third failure in a row, and says when the
  workspace is ready after all.

## [0.3.0] - 2026-12-03

axh is now **asre**: an SRE agent rather than a general agent harness. The
task API is the same; every name changed.

### Added

- **Cancelling a task.** `asre cancel <task>` (`DELETE /api/tasks/{name}`),
  or the reply `cancel` on Signal quoting one of the task's messages; without
  a quote it cancels the task that asked last, or the only task there is. The
  sandbox is deleted whatever it was doing. A cancelled alert stays handled:
  it is not investigated again until it resolves and fires anew.

### Changed

- **No more kinds.** asre runs one agent. To upgrade:
  - `CONFIG_DIR` holds the files itself instead of a directory per kind, and
    `kind.yaml` is `agent.yaml`, where `agent:` is now `name:`;
  - Alertmanager posts to `/alertmanager`; `/alertmanager/{kind}` is gone;
  - `asre run` has no `-kind`, and the API no `kind` field;
  - `GITHUB_REPO` and `PR_PATH_PREFIXES` are gone: `repos` and `prPaths` in
    `agent.yaml` are the only place for them. Without `repos`, tasks have no
    repository; without `prPaths`, pull requests may touch anything outside
    `.github/`;
  - workspaces are named `asre-<hash>` and tasks started by `asre run`
    `task-<title>-<id>`. Workspaces named after a kind, and the Gateways of
    kinds you no longer configure, stay in AX until you delete them;
  - `/healthz` and `/status` report `workspace` instead of `workspaces`.
- **Renamed to asre.** To upgrade:
  - the image is `ghcr.io/dr00tb/asre` and the binary `asre`;
  - `AXH_ADMIN_TOKEN` and `AXH_SERVER` are `ASRE_ADMIN_TOKEN` and
    `ASRE_SERVER`;
  - the defaults of `SELF_URL` and `DB_PATH` are
    `http://asre.asre.svc.cluster.local:8080` and `/state/asre.db`: set
    `DB_PATH=/state/axh.db` or rename the file to keep the tasks and the
    record of handled alerts;
  - in each `workspace.yaml` the placeholders are `ASRE_URL` and
    `ASRE_VERSION`, and the binary is served at `/bin/asre`; the agent's
    command is `[/workspace/bin/asre, agent, loop]`;
  - tasks get `ASRE_URL`, `ASRE_TASK_TOKEN`, `ASRE_OWNER` and `ASRE_REPO`,
    so update prompts such as `AGENTS.md` that mention `axh agent` or the
    `AXH_` variables. The MCP server is named `asre`.

  Tasks started by axh keep working through the upgrade (the task API did not
  change), but AX tasks labelled `axh-kind` that asre does not track are no
  longer cleaned up: the label is `asre-task`.
- An approval must be an approval and nothing else: `yes`, `ok, go ahead`,
  `👍`. Before, any reply that began with such a word ran the proposed
  action, so "ok but wait until tonight" or "go away" restarted the workload.
  A reply with more in it now reaches the agent as not approved.
- `GET /status` needs the admin token, like `/api`: it shows the agent's
  messages, and every sandbox can reach asre.
- `POST /api/tasks` answers 429 when the hourly limit is reached.
- `MAX_RUNNING`, `MAX_TASKS_PER_HOUR` and `MAX_MESSAGE_CHARS` must be at
  least 1, and `TASK_DEBUG` a boolean; asre refuses to start otherwise.

- The workspace is prepared when asre starts, in the background, instead of
  when the first task arrives: that task no longer waits minutes for a
  snapshot to build, and a build no longer stalls every other task. If the
  workspace cannot be prepared the owner is told once, and asre keeps trying.
- A new task or a reply is acted on at once rather than at the next
  five-second tick.
- The lifecycle calls of one round run side by side, so a burst of alerts
  starts together and a slow start does not delay suspending a finished task.
- SQLite runs with `synchronous=NORMAL`: saving a task no longer waits for an
  fsync.

### Fixed

- `👍` never approved a proposal.
- A task whose alert resolved while it waited could be deleted before the
  owner was told, losing the "Resolved" message.
- `asre agent pull-request` failed on paths with non-ASCII characters, and
  silently corrupted binary files; binary files are now refused.
- The message sent for an agent that ended its turn without one was refused
  when `MAX_MESSAGE_CHARS` was below 440; asre now shortens it to fit.
- On shutdown the worker could write to a database that was already closed,
  and in-flight requests were cut off.
- Each reconnect to signal-cli leaked a goroutine.
- Sources that never resolved were remembered forever.

### Removed

- The `ONCALL_AGENT_GITHUB_TOKEN` environment variable, a fallback from the
  Python receiver. Set `GITHUB_TOKEN`.
- asre no longer strips "Generated with Claude Code" and Co-Authored-By lines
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

[Unreleased]: https://github.com/dr00tb/kubernetes-agents/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/dr00tb/kubernetes-agents/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.9...v0.5.0
[0.4.9]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.8...v0.4.9
[0.4.8]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.7...v0.4.8
[0.4.7]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.6...v0.4.7
[0.4.6]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.5...v0.4.6
[0.4.5]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.4...v0.4.5
[0.4.4]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.3...v0.4.4
[0.4.3]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/dr00tb/kubernetes-agents/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/dr00tb/kubernetes-agents/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/dr00tb/kubernetes-agents/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/dr00tb/kubernetes-agents/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/dr00tb/kubernetes-agents/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/dr00tb/kubernetes-agents/releases/tag/v0.1.0
