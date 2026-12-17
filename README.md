# pancakes-harness

![pancakes-harness: four circuit-etched layers feeding a single speaker](https://res.cloudinary.com/de1eajx01/image/upload/f_auto,q_auto,w_1200/assets/repos/pancakes-harness)

pancakes-harness is a local-first context and egress kernel. It reconstructs local consult context, shapes a bounded model-facing artifact, persists a replayable consult record for every resolved consult, and exposes a thin ingress API. It is intentionally not the full agent execution/control plane.

The public promise is:

**typed ingress → deterministic consult identity → replayable consult record → stable serializers**

This repository provides a thin core that:

- persists session/branch/consult state locally
- routes requests through an **inference-independent router unit** (`internal/router`) with pluggable decision models and tool-call models
- rebuilds context from local state
- assembles small model packets with a 14,336-byte HTTP cap and a separate local RPC limit
- exposes a small [local HTTP API](SPEC.md#http-endpoints-harness-serve) for routing, turns, consults, branch forks, session replay, memory consolidation, health, and metrics

Release line: `v0.4.0` (see [`SPEC.md`](SPEC.md) for the authoritative reconciled specification).

This repository does not provide the full agent policy layer (approvals, sandbox policy, orchestration strategy, cluster scheduler, or UI).

## What This Is

- Context broker for local agents/users.
- Model egress gateway with deterministic packet assembly and budget enforcement.
- Replayable local event graph with branch support.
- Swappable backend/model/tool boundaries.

## What This Is Not

- Full autonomous agent policy/control plane.
- Transcript-forwarding layer that ships full conversation history by default.
- Distributed scheduler or fleet coordinator.
- Heavy observability stack.

## What a Consult Leaves Behind

Every resolved `/v1/agent-call` leaves a **durable consult event** on the local event spine. A consult event is summary-grade, not an artifact dump. It captures:

- session/branch identity and normalized fingerprint
- consult event schema version and agent-call contract version
- resolved vs unresolved outcome
- leader vs follower coalescing role
- selected refs and byte accounting
- compact selector explanation for inclusion, exclusion, and budget-pressure signals
- consult manifest serializer version when a manifest exists

The response artifact (the immediate answer) answers the caller. The consult event is the receipt — the first-class replayable object. Session replay returns the recorded consult summaries for review without re-executing the full step.

Consult manifest generation remains deterministic and stable, but it is a renderer-grade artifact derived from the same normalized boundary that produces the durable consult event.

In `v0.2.3`, unresolved consults are durably recorded when the request has a stable branch identity. A branchless unresolved request such as missing `scope` remains response-local for now so the event spine does not fabricate branch identity or relax core event invariants.

In `v0.2.4`, resolved consults also expose explainable egress selection. Each consult manifest and replayable consult event can now show:

- which selected items entered the packet and why
- a bounded excluded-item sample and why those items stayed out
- dominant inclusion and exclusion reasons for the consult
- whether budget pressure mattered before the final packet was sent

The reason taxonomy stays compact and deterministic. This is explainable egress selection, not a retrieval framework.

## Architectural Invariants

- Locally stateful, remotely stateless.
- Outbound HTTP model requests fit in 14,336 bytes including the request line, headers and encoded body. This includes Ollama's schema and prompts.
- Local JSON-RPC uses a configurable packet limit. Every transport starts from the same selected working set and compacts only under pressure.
- Source of truth is local event/branch graph, not provider context window.
- Branches are pointer-based (not transcript copies).
- Packet assembly/compaction is deterministic.
- No silent truncation.
- Tools are external to core harness.

## Quick Start

### 1) Mock (one-shot)

```bash
CGO_ENABLED=0 go run ./cmd/harness -model-mode mock "hello harness"
```

### Local JSON-RPC inference

Point the CLI or `harness serve` at a running Unix socket model service.

```bash
harness -model-mode rpc -model-endpoint /run/user/1000/model.sock -rpc-packet-bytes 65536 "hello"
```

The limit defaults to 64 KiB and counts the selected UTF-8 JSON packet in
`params`. Each connection carries one newline-terminated JSON-RPC 2.0 request
and reply. The service implements `model.statelessCall` and returns a structured
model response in `result`, for example
`{"jsonrpc":"2.0","id":1,"result":{"decision":"answer","answer":"Hello"}}`.
The harness supplies the client. The model service runs separately.

This option controls the main inference adapter. Hermes planning, HTTP
classification and HTTP tool binding each use the HTTP limit independently.

### Hermes planner with local SQL recall

Enable the planner for a server that keeps branch history across turns. Use the
same session and branch on successive requests to `/v1/turn` or `/v1/agent-call`.

```bash
go run ./cmd/harness serve -router-mode hermes
```

Each step sends one stateless message. The planner can answer immediately,
search the current branch by keyword, request one tool, or escalate. The next
step gets the question, the latest observation and an optional 256-byte note.
A sufficient tool summary can end a turn immediately. By default a turn has
four reasoning steps and four total Hermes attempts, including retries.
Set `-hermes-max-requests` to change the attempt limit. The last remaining
step or attempt is for an answer or escalation. Repeating an operation stops
the turn. A recall that adds no new facts leaves one final decision.

The planner follows the [20 Hermes fallbacks](internal/hermes/providers.go)
pinned from `shaoyanji/nixconfig` at `f97efe0`. Set `ORCAROUTER_API_KEY` or
`OPENFERENCE_API_KEY` in the process environment to start with DeepSeek.
The client skips missing keys and tries the next eligible provider on timeout,
HTTP failure or invalid planner output. The APISFreeLLM fallback accepts
requests without a key, so enabling Hermes can send data remotely even with
an empty environment. Sail and HiAPI require `-hermes-allow-paid` and their
respective keys. The default Hermes turn timeout is 90 seconds.

SQL recall uses Python 3 with standard-library SQLite, included by Nix.
The first lookup builds a private temporary index from eligible branch events.
Each query returns up to three complete facts in 1,024 JSON bytes. The harness
removes the index at the end of the turn. See [the planner contract](SPEC.md#hermes-planner)
for selection limits and packet receipts.

#### Choose the model for each lane

- **Decision** — Start a request with `/tool head first line of notes.txt` to
  select a read locally. For natural language, `-hermes-decision jev` or
  `-hermes-decision http -router-decision-endpoint URL` lets a classifier
  choose one available read when the summary alone would answer the question.
- **Tool arguments** — Use a local Needle engine or `-router-caller-endpoint URL`
  for an HTTP caller. Either receives the selected schema and subtask.
  A direct read skips Hermes entirely. Separate decision and caller requests
  count against their own providers' quotas.
- **Reasoning** — Hermes handles uncertain choices, recall and multi-step
  synthesis. Use `-router-preferences user.md -router-preferences design.md`
  to load optional Markdown rules at startup. For example,

  ```markdown
  - [style:*] Use British spelling.
  - [style:chart] Label the axes with units.
  ```

  Only tagged bullets with a matching whole word or `*` enter the reasoning
  prompt. The harness selects complete rules in file order within 256 bytes.
  The current request takes priority. Untagged notes stay local.

#### Go Task tools

Run from the repository root with Go Task, Python 3, grep and coreutils on
`PATH`. The Nix development shell provides these dependencies.

```bash
go run ./cmd/harness serve -router-mode hermes -router-taskfile Taskfile.yml \
  -router-needle-engine needle3 -router-needle-weights /path/to/weights
```

The harness discovers the `cactus:` tasks once at startup. Each task's `desc`
describes the operation and its JSON `summary` defines the parameter schema
and read-only flag. Any configured tool caller can use this catalog. Task runs the fixed
command with the harness request on stdin. To exercise a task directly or
run the tests without model credentials, use

```bash
printf '%s' '{"tool":"grep","call_id":"check","args":{"path":"go.mod","pattern":"module"}}' | task --silent cactus:grep
nix develop -c go test ./cmd/harness -run Task -count=1 -v
```

| Tool | Arguments | Result |
|---|---|---|
| `grep` | `path`, `pattern`, optional `additional_paths` array (up to 7) | Numbered literal matches, `Binary file matches.` or `No matches.` per file |
| `head`, `tail` | `path`, optional integer `lines` (1–50, default 10) | First or last lines |
| `wc` | `path` | Newline count |

The supplied tasks read regular, non-hidden files relative to the Taskfile
directory. The adapter marks outputs over 1,024 bytes with `[more output omitted]`.
One `grep` call can search eight files with a share of that budget for each.
Add another `cactus:<name>` task with its schema and a JSON adapter to extend
the catalog, then restart the server.

#### Workspace tmux jobs

Use `-router-taskfile Taskfile.tmux.yml` in the server example above to add
tmux to the file tools. Add `-router-allow-write` to let Hermes start or
control jobs. The two reads also work with direct requests such as
`/tool tmux_list show workspace jobs` and `/tool tmux_capture last 10 lines of %0`.

Each workspace uses a dedicated tmux server shared by harness sessions in
that directory. Jobs run detached and keep their panes after exit. Use
`task -t Taskfile.tmux.yml tmux:attach` to watch them and Ctrl-b then d to
detach. The interactive `demo` job connects to a running local harness on
port 8080. The other jobs are the repository's `test`, `vet`, `check` and
`build` tasks.

The [Bagua theme](https://gist.github.com/shaoyanji/f82dee15acf675059ff32daccaf75e75)
uses live captions such as `☱ [test running]`, `☰ [vet passed] — exit 0`
and `☶ [build failed] — exit 1`. The pane border also marks a running
action (☳), pending exit status (☵), paused input (☴) and scrollback
inspection (☲). The status bar shows the detach shortcut (☷) when it fits.
These labels live outside the captured text. Start a fresh workspace
server to pick up the theme.

For Linux desktop notifications, run `export PANCAKES_TMUX_NOTIFY=1` in
your desktop session before starting the harness and the first workspace
job. The tmux server reads this setting at startup. If it is already
running, close its sessions when finished and start a new job to apply it.
The Linux Nix shell supplies libnotify's `notify-send` and GNU `timeout`.
Each job exit, including a rerun, sends the job name, session, pane ID and
exit status. A jade ☰ icon marks normal success and a coral ☶ icon marks
critical failure. Your desktop notification service controls the framing.
For matching Dunst frames, append the application rules from
`scripts/pancakes-bagua.conf` to your `dunstrc` and reload Dunst.
The hook runs in the background with a three-second timeout. Pane output
stays in tmux until requested through capture.

| Tool | Arguments |
|---|---|
| `tmux_list` | Optional `offset` from the previous page. Each row includes session, window and pane IDs, names, size, focus and status. |
| `tmux_capture` | `pane`, optional `lines` (1–100, default 20) and `wait_seconds` (0–5). Wait locally for exit and return status and recent output together. |
| `tmux_new_session`, `tmux_new_window` | `job` and either a new session `name` or an existing `session` ID, respectively. |
| `tmux_split` | `pane`, `job` and `direction` (`right` or `down`). |
| `tmux_send` | Job `pane`, Unicode `text` (1–256 characters excluding ASCII controls) and optional boolean `enter`. |
| `tmux_interrupt`, `tmux_rerun`, `tmux_select` | `pane` to interrupt, rerun after exit, or focus. |
| `tmux_resize` | `pane`, `direction` (left, right, up, down) and `cells` (1–50). |
| `tmux_rename` | Session or window `target` and new `name`. |
| `tmux_close` | Pane, window or session `target`. Closing the last session stops the workspace server. |

Try a job without model credentials. Use the IDs returned by the first
command in place of the example `$0` (session), `@0` (window) and `%0` (pane).

```bash
printf '%s' '{"tool":"tmux_new_session","call_id":"start","args":{"name":"checks","job":"vet"}}' | task -s -t Taskfile.tmux.yml cactus:tmux_new_session
printf '%s' '{"tool":"tmux_capture","call_id":"read","args":{"pane":"%0","wait_seconds":5}}' | task -s -t Taskfile.tmux.yml cactus:tmux_capture
printf '%s' '{"tool":"tmux_close","call_id":"close","args":{"target":"$0"}}' | task -s -t Taskfile.tmux.yml cactus:tmux_close
nix develop -c go test ./cmd/harness -run Tmux -count=1 -v
```

#### Separate catalog and command map

Give Cactus Needle 3 a tool catalog and bind executable adapters separately.
For example, a catalog in `tools.json` could contain

```json
[{"name":"host_name","description":"Current hostname","read_only":true,"parameters":{"type":"object","properties":{}}}]
```

Map each allowed tool to a local executable and fixed arguments in `commands.json`.

```json
{"host_name":{"path":"/opt/tools/host-name-adapter","args":[]}}
```

The adapter reads a [tool request](internal/tools/types.go) from stdin and writes
a JSON response with the same `call_id`, `ok`, `result`, `summary` and `artifacts`.
Use paths to your installed adapter, Needle executable and weights.

```bash
go run ./cmd/harness serve -router-mode hermes \
  -router-tools tools.json -router-commands commands.json \
  -router-needle-engine needle3 -router-needle-weights /path/to/weights
```

The planner sees available names and descriptions. Needle receives just the
selected schema and subtask. An HTTP caller can fill the same role through
`-router-caller-endpoint`. Agent calls require `allow_tools: true` for execution.
Writable tools also require `-router-allow-write`. Use `harness route -router-mode hermes`
with a question to inspect a single decision without executing it.

### 2) Ollama + memory backend (one-shot)

Start Ollama and pull a model:

```bash
ollama serve
ollama pull qwen3:0.6b
```

Run harness:

```bash
CGO_ENABLED=0 go run ./cmd/harness \
  -model-mode ollama \
  -ollama-endpoint http://127.0.0.1:11434 \
  -ollama-model qwen3:0.6b \
  -backend-mode memory \
  -session-id demo \
  -branch-id main \
  "hello harness"
```

### 2b) Local fast sidecar (no API key)

The ingress sidecar runs a 2-bit Needle 3 extraction locally and gates it with
laya. Install the model once, then serve:

```bash
python3 -m venv ~/needle-venv && ~/needle-venv/bin/pip install cactus-needle
HARNESS_BIN=$(nix build .#harness --no-link --print-out-paths)/bin/harness \
  NEEDLE_PYTHON=~/needle-venv/bin/python scripts/ritual_demo.sh
```

`HARNESS_PREPROCESS=needle` is the env form of `-preprocess needle`. Details and
measured behaviour: `HARNESS.md` §9.

### 3) Ollama + xs backend (one-shot)

```bash
CGO_ENABLED=0 go run ./cmd/harness \
  -model-mode ollama \
  -ollama-endpoint http://127.0.0.1:11434 \
  -ollama-model qwen3:0.6b \
  -backend-mode xs \
  -xs-command xs \
  -session-id demo \
  -branch-id main \
  "hello harness"
```

### 4) Serve mode

```bash
CGO_ENABLED=0 go run ./cmd/harness serve \
  -model-mode ollama \
  -ollama-endpoint http://127.0.0.1:11434 \
  -ollama-model qwen3:0.6b \
  -backend-mode memory \
  -bind 127.0.0.1 \
  -port 8080
```

### 5) Nix

The flake defines the canonical Go toolchain for this project.
Use `nix develop` for a consistent development environment.

```bash
# Enter the canonical development environment
nix develop

# Run harness binary
nix run .#harness -- -model-mode mock "hello harness"

# Run demo-cli
nix run .#demo-cli -- --addr http://127.0.0.1:8080 --session-id demo --branch-id main

# Run tests
nix flake check

# Build binaries
nix build .#harness .#demo-cli .#dream .#vox
```

The flake packages:

- `.#harness` (also `.#default`) - main harness binary
- `.#demo-cli` - demo CLI shell
- `.#dream` - `dream-daemon` memory consolidation binary
- `.#vox` - `vox` explainer CLI

The `tests` flake check runs `go vet ./...` and `go test -p 1 ./...`.
Run it and the binary checks with `nix flake check`.

Note: `nix develop` sets up the authoritative Go 1.23 toolchain matching `go.mod`.

## Demo CLI (`cmd/demo-cli`)

Small line-oriented demo surface over existing HTTP seams. It does not add runtime logic and is intentionally just a thin shell over the local HTTP API.

Help and version:

```bash
go run ./cmd/demo-cli --help
go run ./cmd/demo-cli --version
```

Run:

```bash
go run ./cmd/demo-cli --addr http://127.0.0.1:8080 --session-id demo --branch-id main
```

Commands:

- plain text: sends `/v1/turn` (or `/v1/agent-call` if mode is `agent`)
- `:help` -> show command help
- `:json on|off` -> toggle raw JSON output
- `:manifest` -> show last agent-call consult manifest
- `:trace`, `:last` -> show last agent-call raw JSON result
- `:agent <text>` -> `/v1/agent-call`
- `:fork <name>` -> `/v1/branch/fork`
- `:replay` -> `/v1/session/{id}/replay` including durable consult events
- `:status`
- `:mode <turn|agent>`
- `:quit`

The CLI defaults to `turn` mode. Use `--mode agent` or `:mode agent` to send plain text to `/v1/agent-call` instead.

Raw JSON mode:

```bash
go run ./cmd/demo-cli --addr http://127.0.0.1:8080 --session-id demo --branch-id main --json
```

### Demo flow: normal turn

```bash
go run ./cmd/demo-cli --addr http://127.0.0.1:8080 --session-id demo --branch-id main <<'EOF'
hello harness
:quit
EOF
```

### Demo flow: agent-call resolved (compact kernel summary)

```bash
go run ./cmd/demo-cli --addr http://127.0.0.1:8080 --session-id demo --branch-id main --mode agent <<'EOF'
summarize latest state in one sentence
:quit
EOF
```

Example compact agent line:

```text
[demo/main] agent resolved fp=4fb0d5a1e2c3 contract=agent_call.v1 consult=yes bytes=640/14336 selector[in=recent_turn ex=non_local pressure=yes] answer=...
```

### Demo flow: agent-call unresolved

```bash
go run ./cmd/demo-cli --addr http://127.0.0.1:8080 --session-id demo --branch-id "" --mode agent <<'EOF'
summarize latest state in one sentence
:quit
EOF
```

Example compact unresolved line:

```text
[demo/] agent unresolved fp=- contract=agent_call.v1 consult=no missing=scope
```

## HTTP API

See the [complete endpoint table](SPEC.md#http-endpoints-harness-serve) for routes beyond the turn and consult examples below.

### `POST /v1/turn`

Request:

```json
{
  "session_id": "demo",
  "branch_id": "main",
  "text": "hello harness"
}
```

Response:

```json
{
  "session_id": "demo",
  "branch_id": "main",
  "answer": "demo response",
  "decision": "answer",
  "envelope_bytes": 225
}
```

Example:

```bash
curl -sS -X POST http://127.0.0.1:8080/v1/turn \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"demo","branch_id":"main","text":"hello harness"}'
```

### `POST /v1/agent-call`

Request:

```json
{
  "session_id": "demo",
  "branch_id": "main",
  "task": "Summarize the latest tool result for the user in one sentence.",
  "refs": ["branch:head", "tool:last"],
  "constraints": {
    "reply_style": "brief",
    "max_sentences": 1
  },
  "allow_tools": false
}
```

Response (abridged):

```json
{
  "session_id": "demo",
  "branch_id": "main",
  "decision": "answer",
  "resolved": true,
  "fingerprint": "stable-normalized-fingerprint",
  "reason": "Reply in one brief sentence.",
  "answer": "...",
  "tool_calls": [],
  "envelope_bytes": 225,
  "contract": "agent_call.v1",
  "trace": {
    "packet_event_id": "...",
    "response_event_id": "...",
    "consult_manifest": {
      "session_id": "demo",
      "branch_id": "main",
      "fingerprint": "stable-normalized-fingerprint",
      "mode": "agent_call",
      "scope": "main",
      "refs": ["branch:head", "tool:last"],
      "constraints": {
        "max_sentences": "1",
        "reply_style": "\"brief\""
      },
      "byte_budget": 14336,
      "actual_bytes": 640,
      "compacted": false,
      "truncated": false,
      "serializer_version": "consult.v1",
      "task_summary": "Reply in one brief sentence."
    }
  }
}
```

Example:

```bash
curl -sS -X POST http://127.0.0.1:8080/v1/agent-call \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"demo","branch_id":"main","task":"Reply in one brief sentence.","refs":["branch:head"],"constraints":{"reply_style":"brief","max_sentences":1},"allow_tools":false}'
```

Notes:

- `refs` are optional hints in v1.
- `allow_tools=false` blocks tool execution; if the model requests tools, the API returns `422` with `error.code = tools_disabled`.
- `branch_id` is required for a resolved agent-call path; empty scope stays valid but unresolved and does not fabricate a consult manifest.

#### Agent-call contract invariants

- malformed consult intent (for example, an empty task) returns structured `400` JSON (`error.code = malformed_boundary_input`); invalid JSON or a missing session ID returns `bad_request`.
- valid unresolved intent returns `200` with `decision = unresolved`, `resolved = false`, populated `missing`, and no fabricated consult artifact.
- resolved intent computes `fingerprint` from normalized post-preflight intent (not raw request ordering/spacing).
- normalized-equivalent requests produce identical fingerprints.
- concurrent normalized-equivalent requests coalesce to one execution; all waiters receive the exact same completed payload bytes.
- resolved responses include a consult manifest aligned to stabilized identity/normalized intent (`session_id`, `branch_id`, `fingerprint`, `mode`, `scope`, `refs`, `constraints`) with explicit byte accounting (`byte_budget`, `actual_bytes`).
- `/v1/turn` contract remains unaffected by `/v1/agent-call` ingress/coalescing behavior.

## Metrics

`GET /metrics` returns local JSON metrics (no Prometheus dependency).

Example:

```bash
curl -sS http://127.0.0.1:8080/metrics
```

Typical fields include:

- `requests_total` by route
- `errors_total` by route
- `packet_budget_rejections_total`
- `compaction_stage_counts`
- `latencies_ms` (for example, `turn_latency_ms`, `agent_call_latency_ms`, `replay_latency_ms`)
- `envelope_bytes`, `body_bytes`
- `backend_mode`, `model_mode`

## Benchmark Scripts

The `scripts/` directory contains helpers for comparing harness egress against direct naive model calls:

| Script | Purpose |
|--------|---------|
| `benchmark_compare.sh` | Simple latency comparison (direct Ollama vs `/v1/turn` vs `/v1/agent-call`) |
| `benchmark_context_growth.sh` | Context-growth benchmark across scenarios (`linear`, `noisy`, `tool_heavy`, `branched`) |
| `benchmark_context_growth_reduced.sh` | Reduced matrix for repeatable larger runs |
| `benchmark_report.sh` | Post-processes CSV output into a markdown report |

The benchmark runners compare three paths: direct Ollama, harness `/v1/turn`, and harness `/v1/agent-call`. The simple comparison reports average and maximum latency. The context-growth runs also record egress envelope bytes, direct request body bytes, correctness (loose/strict), and compaction-stage hints. The report script summarizes the context-growth CSV.

See the [Benchmark Methodology](#benchmark-methodology) and [Benchmark Caveats](#benchmark-caveats-and-interpretation) sections below for interpretation guidance.

### Quick start

```bash
# Simple comparison (N=3)
N=3 OLLAMA_ENDPOINT=http://127.0.0.1:11434 OLLAMA_MODEL=qwen3:0.6b HARNESS_URL=http://127.0.0.1:8080 ./scripts/benchmark_compare.sh

# Context growth report
HARNESS_URL=http://127.0.0.1:8080 OLLAMA_ENDPOINT=http://127.0.0.1:11434 OLLAMA_MODEL=qwen3:0.6b SCENARIOS="linear noisy tool_heavy" SIZES="4 8 16" RUNS=1 OUTPUT_FILE=/tmp/context_growth.csv ./scripts/benchmark_context_growth.sh
./scripts/benchmark_report.sh /tmp/context_growth.csv /tmp/context_growth_report.md
```

## Benchmark Methodology

- Warm model once before timing.
- Build synthetic history before measured calls for each scenario/size.
- Compare three paths: direct naive full-context Ollama, harness `/v1/turn`, harness `/v1/agent-call`.
- Evaluate correctness via loose (token present) and strict (exact expected token only) checks.
- Collect latency, egress envelope bytes, direct request body bytes, and compaction-stage hints.

## Benchmark Caveats And Interpretation

- Absolute latency alone is insufficient; direct and harness are intentionally different egress strategies.
- Strict correctness is the stronger signal; loose correctness can mask extra-text behavior.
- Timeout spikes dominate medians at low run counts; use larger `RUNS` for stable comparisons.
- Non-ASCII and language-drift anomaly flags are heuristics, not definitive quality judgments.
- Compaction stage dominance identifies when context growth forces aggressive egress reduction.

## Troubleshooting

### `CGO_ENABLED=0`

If your environment/toolchain is inconsistent, use:

```bash
CGO_ENABLED=0 go run ./cmd/harness ...
```

This often avoids local linker/cgo friction for operator demos.

### Ollama timeouts

- Increase `HARNESS_MODEL_TIMEOUT` (or `-model-timeout`) for slower local models.
- Keep model warm (`ollama serve` running; benchmark warmup enabled).
- Reduce scenario sizes in benchmark scripts (`SIZES`, `RUNS`) if host is constrained.

### Malformed model response

If adapter output is not valid internal schema JSON, runtime will reject it cleanly (e.g. malformed/invalid-schema paths). Verify:

- adapter mode and endpoint/model are correct
- Ollama model is compatible with strict JSON output requirements
- no proxy/middleware is rewriting response payload

## Known-Good Baseline Config

Minimal reliable baseline for local operators:

- model: Ollama `qwen3:0.6b`
- backend: `memory` for quick tests, `xs` for backend-integration checks
- serve bind: `127.0.0.1`
- timeout: `120s` for local CPU-only setups

Example environment (see `.env.example`):

```bash
HARNESS_MODEL_MODE=ollama
HARNESS_OLLAMA_ENDPOINT=http://127.0.0.1:11434
HARNESS_OLLAMA_MODEL=qwen3:0.6b
HARNESS_BACKEND_MODE=memory
HARNESS_MODEL_TIMEOUT=120s
HARNESS_SERVE_BIND=127.0.0.1
HARNESS_SERVE_PORT=8080
```

## Binary Help

All four shipped binaries expose help and version output:

```bash
go run ./cmd/harness -h
go run ./cmd/harness -version
go run ./cmd/harness serve -h
go run ./cmd/demo-cli --help
go run ./cmd/demo-cli --version
go run ./cmd/dream -h
go run ./cmd/dream -version
go run ./cmd/vox -h
go run ./cmd/vox -version
```

## Operator Guidance

Treat this repo as a thin context/egress harness:

- pass intent + handles/refs into harness APIs
- let runtime reconstruct and compact context locally
- keep high-level agent policy and orchestration outside this repo

This separation is the main maintenance advantage for fleet operations.

### Vox chat lanes (v0.2.0)

Vox can route and speak in-process without `jev-decide` or `cpg`:

```sh
VOX_DECISION=chat nix develop -c go run ./cmd/vox decide -choices "apple,brick,cloud" "which one is a fruit?"
VOX_VOICE=chat nix develop -c go run ./cmd/vox say "Say hello in one sentence."
VOX_DECISION=chat VOX_VOICE=chat nix develop -c go run ./cmd/vox doctor
```

Both lanes are explicit opt-ins. Otherwise the existing `VOX_JEV`/`jev-decide`
and `VOX_CPG`/`cpg` discovery and missing-lane behavior are unchanged. `-voice=false`
still disables explanations. The voice sends one stateless packet per call;
tool explanations use the existing bounded `ExplainPrompt`.

| Environment | Default | Meaning |
| --- | --- | --- |
| `VOX_DECISION` | jev discovery | `chat` selects the in-process router |
| `VOX_VOICE` | cpg discovery | `chat` selects the in-process voice |
| `VOX_CHAT_URL` | `https://api.apisfreellm.com/v1` | OpenAI-compatible base URL |
| `VOX_CHAT_MODEL` | `free-ai` | Model for both chat lanes |
| `VOX_CHAT_KEY` | none | Optional bearer key; not sent by default |
| `VOX_CHAT_SAMPLES` | `3` | Positive sequential sample count (nonpositive/invalid uses default) |

The router sends state, question, instructions and labeled choice text. Since
this endpoint has no logprobs, confidence is **sample agreement**, not a calibrated
model probability: probability is top votes / all samples; margin is
(top - second) / all samples. Only an exact label (after whitespace trimming)
is valid. Invalid votes lower confidence; all-invalid replies fail. A strict
majority of all samples yields `selected`, otherwise `needs_review` (ties follow
choice order). Engine `VOX_MIN_PROB` (0.8) and `VOX_MIN_MARGIN` (0.15) gates still
apply, so by default all three samples must agree before acting.

Calls from a shared client are sequential and spaced at least one second apart;
an Engine shares its client between router and voice. HTTP 503 and HTTP 429 with
a short numeric `Retry-After` (0–5 seconds) retry at most three times, waiting
2, 4, then 5 seconds (or a longer short `Retry-After`). Daily-limit 429 errors
fail immediately. Each HTTP call has a 120-second timeout. Chat `decide` defaults
to a ten-minute whole-call timeout, chat `say` to three minutes; `-timeout`
overrides these. Provider errors remain visible; no transcript is retained.

### Highlights

- Added a typed preflight boundary for `/v1/agent-call`
- Normalized-equivalent requests now derive the same stabilized fingerprint
- In-flight coalescing now returns the exact leader-completed payload to equivalent waiters
- Added deterministic consult manifest generation with byte accounting
- Resolved `/v1/agent-call` responses now attach a consult manifest in trace output
- Froze and documented the current `/v1/agent-call` contract invariants
- Added `cmd/demo-cli`, a small turn-based demo shell over the HTTP API
- Added explicit `--help` and `--version` behavior for harness and demo-cli
- Added a minimal Nix flake packaging surface for cacheable CI builds
