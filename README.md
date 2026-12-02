# axh

An agent harness on [AX](https://github.com/google/ax). It runs coding agents
in AX sandboxes and keeps the owner in the loop over Signal: agents report and
ask questions, the owner replies from their phone, and anything with side
effects (restarting a workload, opening a pull request) goes through axh, which
holds the credentials the sandboxes never see.

```
Alertmanager ─┐                        ┌─> Signal (owner)
axh run ──────┼─> axh serve ─gRPC─> ax-server ─> task sandbox
              │      ^  │                         │
              │      │  └─ GitHub, Kubernetes     │ axh agent notify|ask|propose-restart|
              │      └──────────────────────────────┘           repo|pull-request|loop
```

## What it does

- **Tasks that wait.** A task that asks a question is suspended, costing
  nothing, and resumed when the owner replies. Replies quoting a message reach
  that message's task.
- **Approvals.** An agent can propose an action; it runs only when the owner
  approves it on Signal, with axh's credentials. (Restarts only, for now.)
- **Pull requests.** An agent edits a copy of the repository and axh opens or
  updates the task's pull request, limited to configured paths.
- **Limits.** At most `MAX_RUNNING` sandboxes at once and `MAX_TASKS_PER_HOUR`
  new tasks; an alert is investigated once until it resolves.
- **Reconciliation.** A task whose sandbox crashed, vanished or stopped
  mid-turn, or that idles past `RUN_TIMEOUT`, is closed with a message instead
  of holding a slot. Unused workspaces and untracked tasks are deleted hourly.
- **Tools over MCP.** The agent's `notify`, `ask` and `propose_restart` are MCP
  tools at `/mcp`; `axh agent loop` registers them with Claude Code alongside
  the Workspace's own MCP servers.
- **Kinds.** Each kind of task has its own workspace (image, files, setup),
  gateway (what it can reach) and command.

## Commands

```
axh serve                          the harness, in the cluster
axh agent <command>                inside a sandbox; workspaces download it from axh
axh run [-kind k] [-repo o/r] goal start a task          (AXH_SERVER, AXH_ADMIN_TOKEN)
axh tasks                          list tasks
```

## Kinds

`CONFIG_DIR` (default `/config`) has one directory per kind:

```
oncall/
  kind.yaml        gateway, command, env, agent name, PR branch prefix
  workspace.yaml   AX Workspace; WORKSPACE_NAME, AXH_URL and AXH_VERSION are substituted
  *.yaml           AX Gateways, applied as they are
```

```yaml
# kind.yaml
gateway: oncall-agent
agent: on-call agent
branchPrefix: oncall/
command: [/workspace/bin/axh, agent, loop]
repos: [dr00tb/kubernetes]      # first is the default; empty: GITHUB_REPO
prPaths: [apps/, system/]       # unset: PR_PATH_PREFIXES; []: anything outside .github/
prNote: Merging deploys it through ArgoCD.
env:
  CLAUDE_CODE_OAUTH_TOKEN: sk-ant-oat01-placeholder   # the gateway swaps in the real one
  CLAUDE_CONFIG_DIR: /workspace/.claude
```

A workspace gets axh in its setup:

```yaml
commands:
- mkdir -p bin && curl -fsSL -o bin/axh "AXH_URL/bin/axh?v=AXH_VERSION" && chmod +x bin/axh
```

A Workspace is immutable, so its name is the kind plus a hash of the rendered
manifest. Changing the file, or upgrading axh, creates a new one.

## HTTP API

| Path | Caller | |
|---|---|---|
| `POST /alertmanager[/{kind}]` | Alertmanager | one task per firing alert; `oncall` without a kind |
| `GET, POST /api/tasks` | owner | `Authorization: Bearer $AXH_ADMIN_TOKEN` |
| `/mcp` | sandboxes | MCP tools, `X-Task-Token` |
| `/task/*` | sandboxes | `X-Task-Token`; `axh agent` and the agent loop |
| `GET /bin/axh` | workspace setup | this binary |
| `GET /healthz`, `GET /status` | | |

## Configuration

Environment variables, with defaults:

| Variable | Default |
|---|---|
| `AX_SERVER` | `http://ax-server.ax-system.svc.cluster.local:8080` |
| `ATESPACE` | `ax-agents` |
| `SELF_URL` | `http://axh.axh.svc.cluster.local:8080` |
| `DB_PATH` | `/state/axh.db` (SQLite) |
| `MAX_RUNNING`, `MAX_TASKS_PER_HOUR` | `2`, `6` |
| `DONE_TTL`, `AWAITING_TTL`, `REINVESTIGATE_AFTER` | `48h`, `168h`, `168h` |
| `RUN_TIMEOUT` | `45m` with no activity stops a running task |
| `MAX_MESSAGE_CHARS` | `450` |
| `OWNER_NAME` | `the owner` |
| `AXH_ADMIN_TOKEN` | unset: `/api` refuses every request |
| `SIGNAL_URL`, `SIGNAL_RPC_ADDR` | signal-cli REST API and daemon JSON-RPC relay |
| `SIGNAL_BOT_ACI`, `SIGNAL_ME_ACI` | required |
| `GITHUB_REPO`, `GITHUB_TOKEN`, `PR_PATH_PREFIXES` | `dr00tb/kubernetes`, unset (PRs off), `apps/,system/` |
| `PROTECTED_NAMESPACES` | `kube-system,longhorn-system` |
| `TASK_DEBUG` | `false`: `true` allows `ax ssh` into tasks |

## Releases

See [CHANGELOG.md](CHANGELOG.md). Add the version's section, then push a
`vX.Y.Z` tag: the release workflow publishes `ghcr.io/dr00tb/axh:X.Y.Z` and a
GitHub release with that section as its notes.

## Development

```
go test -race ./...
CGO_ENABLED=0 go build ./cmd/axh
```

The AX client package is alpha; axh pins its version in `go.mod`.
