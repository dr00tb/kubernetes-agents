# kubernetes-agents

Agents that work in a Kubernetes cluster, on [AX](https://github.com/google/ax).
Each runs in an AX sandbox and keeps the owner in the loop over Signal. There
are two so far, built on one engine and shipped in one image:

- **[asre](#asre)**, an SRE agent: alerts are investigated, reported, and
  fixed by an approved restart or a pull request.
- **[ard](#ard)**, agentic R&D: an idea becomes a namespace where a developer
  agent builds and deploys a proof of concept and a reviewer agent checks it.

Most of this README describes asre; [ard](#ard) says what it does differently.

## asre

When an alert fires, asre starts an agent in an AX sandbox to investigate it
and keeps the owner in the loop over Signal: the agent reports what it found
and asks when it needs a decision, and the owner replies from their phone.
Anything with side effects (restarting a workload, opening a pull request with
the fix) goes through asre, which holds the credentials the sandboxes never
see.

```
Alertmanager ─┐                          ┌─> Signal (owner)
asre run ─────┼─> asre serve ─gRPC─> ax-server ─> task sandbox
              │      ^  │                           │
              │      │  └─ GitHub, Kubernetes       │ asre agent notify|ask|propose|
              │      └──────────────────────────────┘            repo|pull-request|loop
```

## What it does

- **Alerts become investigations.** Each firing Alertmanager alert gets one
  task, started within seconds: workspaces are built ahead of time. An alert
  is investigated once until it resolves, and a task still waiting for an
  answer when its alert resolves is closed.
- **Tasks that wait.** A task that asks a question is suspended, costing
  nothing, and resumed when the owner replies. Replies quoting a message reach
  that message's task.
- **Approvals.** An agent can propose restarting a workload; it happens only
  when the owner approves on Signal, with asre's credentials, as a rolling
  restart. The reply has to
  be an approval and nothing else (`yes`, `ok, go ahead`, 👍): anything more
  goes back to the agent as instructions.
- **Pull requests.** An agent edits a copy of the repository's default branch
  and asre opens or updates the task's pull request, limited to configured
  paths.
- **Limits.** At most `MAX_RUNNING` sandboxes at once and `MAX_TASKS_PER_HOUR`
  new tasks.
- **Reconciliation.** A task whose sandbox crashed, vanished or stopped
  mid-turn, or that idles past `RUN_TIMEOUT`, is closed with a message instead
  of holding a slot. Unused workspaces and untracked tasks are deleted hourly.
- **Tools.** Agents have built-in `Bash`, `Read`, `Write`, `Edit`, `Glob` and
  `Grep` tools (`Read` opens images and PDFs). The agent's `notify`, `ask` and
  `propose_restart` are MCP tools at `/mcp`; the loop also connects to the
  Workspace's own MCP servers (`AX_MCP_CONFIG_FILE`). MCP tools are exposed to
  the model as `mcp__<server>__<tool>` (for example `mcp__asre__notify`).
- **Cancel.** Reply `cancel` on Signal, quoting one of the task's messages
  (no quote needed when it is the only task), or run `asre cancel <task>`:
  the sandbox is deleted, whatever it was doing.
- **Status.** Send `status` on Signal for the list of active tasks, and for
  each running one how long its turn has run, its tool calls and tokens, and
  what it did last.
- **Progress.** A long turn sends that itself every `PROGRESS_EVERY`, and a
  warning if the agent makes the same call 8 times in a row.
- **Web pages.** With `FIRECRAWL_URL` set, agents have a `web_fetch` tool:
  asre fetches the page through Firecrawl, so the sandbox needs no internet
  access. Keep that Firecrawl away from internal addresses, since agents
  choose what it fetches.
- **Attachments.** Files sent on Signal, with a message or alone, are in the
  agent's `/workspace/attachments` when its turn starts.
- **Read receipts.** A message is marked read on Signal once it has been
  acted on: for one meant for an agent, when the agent picks it up.
- **Missed replies.** signal-cli keeps no history, so a reply sent while asre
  could not listen (a restart, signal-cli down) is lost. When a task is
  waiting for one, asre says so once it listens again.

## Commands

```
asre serve                     the server, in the cluster
asre agent <command>           inside a sandbox; the workspace downloads it from asre
asre run [-repo o/r] "<goal>"  start a task     (ASRE_SERVER, ASRE_ADMIN_TOKEN)
asre tasks                     list tasks
asre cancel <task>             stop a task and delete its sandbox
```

## The agent

`CONFIG_DIR` (default `/config`) describes the agent:

```
agent.yaml       gateway, command, env, repositories, pull request limits
workspace.yaml   AX Workspace; WORKSPACE_NAME, ASRE_URL and ASRE_VERSION are substituted
*.yaml           AX Gateways, applied as they are
```

```yaml
# agent.yaml
name: on-call agent             # in pull request footers
gateway: asre-oncall
command: [/workspace/bin/asre, agent, loop]
repos: [dr00tb/kubernetes]      # first is the default; none: no repository, no pull requests
branchPrefix: oncall/
prPaths: [apps/, system/]       # none: anything outside .github/
prNote: Merging deploys it through ArgoCD.
env:
  LLM_PROVIDER: openai
  LLM_BASE_URL: https://api.deepseek.com
  LLM_MODEL: deepseek-flash
  LLM_API_KEY: sk-placeholder   # the gateway swaps in the real one
```

### Model provider

The loop is built into `asre` and is provider-agnostic: it uses the OpenAI
Chat Completions wire protocol or the Anthropic Messages wire protocol over
plain HTTP, so switching models or providers is a change to `env` only. There
is no default provider, base URL or model.

| Variable | Meaning | Default |
|---|---|---|
| `LLM_PROVIDER` | `openai` (OpenAI Chat Completions compatible) or `anthropic` (Anthropic Messages compatible) | none: required |
| `LLM_BASE_URL` | base URL of the endpoint | none: required |
| `LLM_MODEL` | model name | none: required |
| `LLM_API_KEY` | API key; may be empty for local endpoints | none; the gateway swaps in the real value |
| `LLM_MAX_TOKENS` | positive integer cap on tokens per model reply | unset: omitted for OpenAI-compatible; `8192` for Anthropic-compatible |

Secrets stay in the AX Gateway: it injects the real `LLM_API_KEY` (the value
in `agent.yaml` is only a placeholder) and can set any of the other `LLM_*`
variables; the Gateway must allow egress to `LLM_BASE_URL`.

The example above is DeepSeek over the OpenAI-compatible protocol. DeepSeek
also offers an Anthropic-compatible endpoint at
`https://api.deepseek.com/anthropic`, with `LLM_PROVIDER: anthropic`; any
compatible endpoint works the same way.

Agent instructions are read from `AGENTS.md` (and `CLAUDE.md` for
compatibility) in the workspace, including `.claude/AGENTS.md` and
`.claude/CLAUDE.md`, and in the checked-out repository (`repo/AGENTS.md`,
`repo/CLAUDE.md`), and included in the system prompt.

The conversation is kept in `/workspace/.agent/conversation.json` across
suspends and resumes; `/workspace/.agent/transcript.log` records each turn's
events as JSON lines and `/workspace/.agent/errors.log` records errors.
If a conversation outgrows the model's context window, older history is
compacted locally and the request is retried, keeping the task goal and the
most recent work.

`LLM_*` settings are part of a task's environment and are fixed when the task
is created, so changing the provider takes effect for new tasks. Cancel and
restart older tasks (including tasks started before the Claude Code loop was
replaced) to pick up the new settings; their old Claude Code session is not
carried into `conversation.json`.

The workspace gets asre in its setup:

```yaml
commands:
- mkdir -p bin && curl -fsSL -o bin/asre "ASRE_URL/bin/asre?v=ASRE_VERSION" && chmod +x bin/asre
```

Claude Code no longer needs to be installed in the workspace: the loop and its
built-in tools are part of `asre`. The workspace must still provide the tools
the agents use, such as `git` and `kubectl`.

A Workspace is immutable, so its name is `asre-` plus a hash of the rendered
manifest. Changing the file, or upgrading asre, creates a new one; asre builds
it when it starts and deletes the old one once no task uses it.

## HTTP API

| Path | Caller | |
|---|---|---|
| `POST /alertmanager` | Alertmanager | one task per firing alert |
| `GET, POST /api/tasks`, `DELETE /api/tasks/{name}` | owner | list, start, cancel; `Authorization: Bearer $ASRE_ADMIN_TOKEN` |
| `/mcp` | sandboxes | MCP tools, `X-Task-Token` |
| `/task/*` | sandboxes | `X-Task-Token`; `asre agent` and the agent loop |
| `GET /bin/asre` | workspace setup | this binary |
| `GET /status` | owner | the workspace and every task with its last messages; same token |
| `GET /healthz` | probes | version and workspace |

## Configuration

Environment variables, with defaults:

| Variable | Default |
|---|---|
| `AX_SERVER` | `http://ax-server.ax-system.svc.cluster.local:8080` |
| `ATESPACE` | `ax-agents` |
| `SELF_URL` | `http://asre.asre.svc.cluster.local:8080` |
| `DB_PATH` | `/state/asre.db` (SQLite) |
| `MAX_RUNNING`, `MAX_TASKS_PER_HOUR` | `2`, `6`; at least 1 |
| `DONE_TTL`, `AWAITING_TTL`, `REINVESTIGATE_AFTER` | `48h`, `168h`, `168h` |
| `RUN_TIMEOUT` | `45m` with no activity stops a running task |
| `TURN_TIMEOUT` | `30m`: the longest one turn of the agent may take |
| `PROGRESS_EVERY` | `15m`: how often a running turn reports; `0` never |
| `MAX_MESSAGE_CHARS` | `450` |
| `OWNER_NAME` | `the owner` |
| `ASRE_ADMIN_TOKEN` | unset: `/api` refuses every request |
| `SIGNAL_URL`, `SIGNAL_RPC_ADDR` | signal-cli REST API and daemon JSON-RPC relay |
| `SIGNAL_BOT_ACI`, `SIGNAL_ME_ACI` | required |
| `GITHUB_TOKEN` | unset: no repository access, no pull requests |
| `FIRECRAWL_URL` | unset: no `web_fetch` tool |
| `PROTECTED_NAMESPACES` | `kube-system,longhorn-system` |
| `TASK_DEBUG` | `false`: `true` allows `ax ssh` into tasks |

The `LLM_*` variables are not server settings: each agent's model provider is
configured in its `agent.yaml` `env` and the AX Gateway. See
[Model provider](#model-provider).

## ard

The same engine runs a second application, `ard` (agentic R&D), from the same
image with the command `/usr/local/bin/ard`. Instead of alerts it takes
ideas: the owner sends its Signal account a message starting with `idea`
(or runs `ard run "<idea>"`), and agents build a proof of concept and deploy
it.

- **A namespace per idea.** When an idea's task starts, ard applies
  `namespace.yaml` from `CONFIG_DIR` as `ard-<name>`: the Namespace and
  whatever the template puts in it (quota, network policy, the service
  accounts the agents act as, a route). Cancelling the idea, or its task
  expiring after `DONE_TTL`, deletes the namespace and everything in it. ard
  never touches a namespace whose name does not start with `ard-`; hold its
  service account to that in the cluster as well.
- **Agents work in it through ard.** `kubectl` in a sandbox points at ard's
  proxy, which forwards to the API server as the service account `ard.yaml`
  names for the agent's role, so what an agent can do is what the template
  grants that account. The sandbox holds no cluster credential.
- **Its address, through ard too.** `$ARD_URL/site/$ARD_TASK_TOKEN/<path>`
  is `https://<the idea's host>/<path>`, so a sandbox's gateway does not have
  to allow the hosts proofs of concept are served at.
- **Images.** `ard agent build <image> <dir>` sends the directory to ard,
  which builds it in a rootless BuildKit Job in its own namespace and pushes
  `<registry>/<idea>/<image>:<build>`.
- **Two agents per idea.** The developer writes the code into `<name>/` of
  the repository and opens a pull request for it, deploys, then calls
  `request_review`. The reviewer, a second task with its own workspace and
  instructions, checks the pull request and the running deployment and calls
  `review`. Its verdict is posted on the pull request (as a review by a
  second GitHub account if `GITHUB_REVIEW_TOKEN` is set, else as a comment)
  and sent to the developer. Changes requested start another round, up to
  `maxRounds`; an approval merges the pull request, and the developer tells
  the owner.

`CONFIG_DIR` for ard holds one directory per agent, each laid out like
asre's (`developer/agent.yaml`, `developer/workspace.yaml`, gateways, and the
same for `reviewer/`), plus:

```yaml
# ard.yaml
host: NAMESPACE.example.com       # where a proof of concept is served
serviceAccounts:                  # per role: who the agent is in the namespace
  developer: agent
  reviewer: viewer
maxRounds: 5
build:
  registry: registry.example.com/ard
  secret: registry-push           # dockerconfigjson, in ard's namespace
```

`namespace.yaml` is YAML documents with the placeholders `NAMESPACE`, `NAME`
(the idea's) and `HOST`. Set `ARD_KUBECONFIG` in an agent's `env` to the
path where its kubeconfig should be written. ard reads the same environment
variables as asre, with `ARD_ADMIN_TOKEN` for its API; ideas take longer
than alerts, so raise `RUN_TIMEOUT`, `TURN_TIMEOUT` and `DONE_TTL`.

## Releases

See [CHANGELOG.md](CHANGELOG.md). Add the version's section, then push a
`vX.Y.Z` tag: the release workflow publishes
`ghcr.io/dr00tb/kubernetes-agents:X.Y.Z`, the image of both applications, and
a GitHub release with that section as its notes.

## Development

```
go test -race ./...
CGO_ENABLED=0 go build ./cmd/asre ./cmd/ard
```

`internal/harness` is the engine both applications share; `cmd/asre` and
`internal/ard` are what each adds to it through `harness.Options`.

The sandbox agent loop and its tools are in `internal/agent`; the model
provider adapters are in `internal/llm`.

The AX client package is alpha; asre pins its version in `go.mod`.
