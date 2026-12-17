# pancakes-harness Specification (`v0.4.0`)

Status: **Authoritative reconciled specification** for `pancakes-harness` (`v0.4.0`), `vox` (`v0.2.0`), `dream-daemon` (`v0.3.1`), and `demo-cli` (`v0.2.4`).

## 1. Purpose and Core Invariants

`pancakes-harness` is a Go-first, local-first context, routing, and egress kernel.

Non-negotiable invariants:

1. **Locally stateful, remotely stateless.** All conversation, branch, consult, routing, compaction, and tool state is persisted locally on the event spine. Every remote model call is stateless.
2. **No default full-transcript shipping.** Outbound packets are assembled deterministically from selected local state, summaries, and refs.
3. **Strict outbound HTTP envelope budget.** Every outbound HTTP request (main inference or remote router models) is bounded to **14,336 bytes total** (`MAX_ENVELOPE_BYTES = 14336`, `SAFETY_MARGIN_BYTES = 768`). No silent truncation.
4. **Pointer-based branch DAG.** Branches fork by parent event pointers, never by copying transcripts.
5. **External tools.** Tools are language-agnostic subprocesses or external services invoked through typed schemas; they are not embedded in the kernel.
6. **Inference-independent routing.** Decision models and tool-call models live in their own router unit (`internal/router`) and MUST NOT depend on or invoke the main inference adapter (`internal/model`).

---

## 2. System Architecture

```text
                      ┌──────────────────────────────────────────────┐
                      │         HTTP / CLI Ingress Surface           │
                      │  /v1/route   /v1/turn   /v1/agent-call       │
                      │  harness route | harness serve | vox         │
                      └───────────┬──────────────────────┬───────────┘
                                  │                      │
                                  ▼                      ▼
         ┌────────────────────────────────────┐   ┌────────────────────────────────────┐
         │   Router Unit (internal/router)    │   │   Runtime & Context Kernel         │
         │   INDEPENDENT OF INFERENCE         │   │   (internal/runtime, assembler,    │
         │                                    │   │    egress, consult, replay)        │
         │  ┌──────────────┐ ┌─────────────┐  │   │                                    │
         │  │ ToolCaller   │ │ Decision    │  │   │  - Event Spine + Branch DAG        │
         │  │ (propose)    │ │ Model (lane)│  │   │  - Per-branch serialization lock   │
         │  └──────┬───────┘ └──────┬──────┘  │   │  - Transport-aware assembly       │
         │         └────────┬───────┘         │   │  - Spine-only egress filtering     │
         │                  ▼                 │   │  - Optional Preprocess + Compactor │
         │    Deterministic Safety Gates:     │   │  - Main Inference Adapter          │
         │    1. Validation before confidence │   │    (internal/model: mock|http|     │
         │    2. Multi-call escalation        │   │     ollama|rpc)                    │
         │    3. Optional tooling.Gate AST    │   └────────────────────────────────────┘
         │    4. Prob/margin confidence gate  │
         │    5. Write-safety gate            │
         └────────────────────────────────────┘
```

### 2.1 Router Unit (`internal/router`)

The router unit is a first-class, standalone component that owns all **decision-model** and **tool-call-model** interactions independently of the main inference adapter (`internal/model`).

#### Model Interfaces

- **`ToolCaller`** (`internal/router/caller.go`):
  - `Name() string`
  - `Propose(ctx context.Context, prompt string, catalog Catalog) (ProposedCall, bool, error)`
  - Built-in implementations:
    - `NeedleToolCaller` — local tiny tool-calling engine (`needle3` binary + weights)
    - `ReplayToolCaller` — deterministic JSON fixture replay for CI/x86_64/testing
    - `HTTPToolCaller` — stateless HTTP tool-call model endpoint enforcing the 14,336-byte envelope
    - `StaticToolCaller` — in-process test/deterministic caller
- **`DecisionModel`** (`internal/router/decision.go`):
  - `Name() string`
  - `Decide(ctx context.Context, req DecisionRequest) (Verdict, error)`
  - Built-in implementations:
    - `JevDecisionModel` — local `jev-decide` calibrated probability classifier
    - `HTTPDecisionModel` — stateless HTTP decision model endpoint enforcing the 14,336-byte envelope
    - `RuleDecisionModel` — zero-dependency deterministic local fallback
    - `FixedDecisionModel` — deterministic test double

#### Deterministic Routing & Safety Pipeline (`Router.Route`)

1. **Tool proposal (`ToolCaller`)**: if tools are enabled and a `ToolCaller` is configured, sends only the prompt and minimal tool schemas (never full transcripts or harness internals).
2. **Validation before confidence**:
   - `ErrUnknownTool` or `ErrMissingArg` → **`decline`** immediately regardless of caller score.
   - `ErrUngrounded` → drops the ungrounded call and routes without a tool proposal.
   - `Calls > 1` → **`escalate`** (multi-call requests belong to a planner, not a single-shot router).
   - `ErrNoToolCaller` → records a failed `tool_caller` check and routes without a tool call.
3. **Deterministic AST/type gate (optional `tooling.Gate`)**: if attached, checks the proposed call before consulting the decision model. If the gate abstains, routing continues without a tool proposal.
4. **Lane classification (`DecisionModel`)**: classifies over bounded choices (`run_tool`, `answer_directly`, `escalate`). A model verdict is a **signal, not authorization**.
5. **Confidence & margin gate**: if the verdict is not selected, `Probability < MinProbability` (default `0.80`), or `Margin < MinMargin` (default `0.15`), returns **`confirm`**.
6. **Write-safety gate**: if the chosen tool is not `ReadOnly` and `AllowWrite` is false, returns **`confirm`** even when confidence is high.

#### Route Actions

| Action | Meaning | Runtime Behavior |
|---|---|---|
| `execute_tool` | Validated, confident, permitted tool call | Runtime executes the call before inference if the tool runner has the tool; `vox ask` can pass tool output to voice |
| `direct_inference` | Decision model chose to answer directly | Proceeds to main inference adapter (`internal/model`) |
| `confirm` | Low confidence/margin or write-safety gate | Short-circuits before main inference; returns confirmation request |
| `escalate` | Multi-call or decision model chose escalate | Short-circuits before main inference; hands off for planning |
| `decline` | Unknown tool or missing required argument | Short-circuits before main inference; refuses invalid call |

#### Hermes planner

With `-router-mode hermes`, `Router.Next` first checks for an explicit
`/tool <read-only name> <task>` at turn entry. Optionally Jev or an HTTP
classifier can select a read with a confident verdict from descriptions alone
for questions up to 1,024 bytes without external context. Classifier failures
fall back to Hermes while the turn context is active. Both paths use
`Router.Bind`, apply the execution gates and return a compact result directly.
The `router.decision` receipt has `hermes_attempts: 0` for these reads.

Other requests use the ordered Hermes provider snapshot to choose a single
JSON action before tool binding. Every attempt measures its
HTTP/1.1 request line, headers and encoded body against 14,336 bytes. The client
skips oversized requests and rejects a step when no eligible request fits.
Completions request at most 512 tokens. The per-attempt deadline is 12 seconds,
with 60 seconds per decision and the enclosing turn deadline taking precedence.

- `answer` finishes a turn directly. Standalone `route` and `/v1/route` offer
  `direct_inference` instead and perform no lookups or execution.
- `recall` accepts up to 128 bytes of keywords. SQLite ranks by matching terms,
  rarity and recency within the session and branch before the current turn.
  User and agent turns and checkpoint summaries qualify up to 512 encoded bytes
  each. The index excludes blobs, tools, operational events, marked private
  records and recognized credential patterns. At most three distinct facts fit
  in the 1,024-byte JSON result. External context up to 1,024 bytes accompanies
  the first decision. Longer context contributes eligible whole lines to the
  temporary index. Selected lines get local `packet.context` receipts with the zero-based line index and SHA-256 digest.
- `execute_tool` requires a configured caller and, for execution, a local command
  binding. `Router.Bind` passes a single schema and a subtask up to 1,024 bytes to
  the caller. The existing gates use the planner's self-reported probability and
  margin. Ungrounded proposals produce `decline`. A tool summary of up to 1,024
  bytes can be returned directly or become the next observation. Larger results
  stay local and the planner receives a status message.
- Repeated normalized queries or identical bound calls produce `escalate`.
  Each step replaces the previous evidence and can retain a note up to 256 bytes.
  Calls with different arguments can return equal summaries. A recall with
  no new facts or a failed tool leaves only `answer` and `escalate` for the
  next decision. The same applies on the final reasoning step or
  final Hermes attempt. Both limits default to four. Retries consume attempts,
  skipped providers do not. A fallback that uses the last attempt on a
  nonterminal action causes escalation before any further work.

In reasoning requests, optional `style` contains whole guidance lines selected
from explicitly configured Markdown files in argument and line order.
`- [style:word] guidance` matches a case-insensitive word (letters and digits)
in the current question. `*` matches every question. Each line must contain
1–256 bytes of guidance. Skip rules that would exceed 256 bytes total including
newlines. Packet receipts store `style_sha256` when guidance was selected.

Each successful decision records `packet.sent` with input references, step,
provider, model, attempts, winning `envelope_bytes` and `total_envelope_bytes`
across attempts. It also records `response.received` and `router.decision` with
the action. The latter includes the step, recall query and `return_summary` flag.
Exhausting the attempt budget records the last attempted envelope and an
`exhausted` route status without a successful response event. If all eligible
providers fail before the limit, the receipt records `failed` and the API
returns the planner error. The API reports
the last attempted envelope size.

#### Go Task binding

With `-router-taskfile`, startup reads `task --taskfile <path> --list --json`.
Only named `cactus:<name>` tasks with descriptions are eligible. Their
JSON `summary` supplies `parameters` and `read_only` (default false). Task names
and descriptions come from the listing. Execution invokes
`task --silent --taskfile <path> cactus:<name>` with the normal JSON request on
stdin. The supplied tasks bind arguments as data and limit summaries to 1,024
bytes with an explicit omission marker. For `grep`, the optional
`additional_paths` array adds up to seven files to the required `path`.
The adapter validates every file before searching and divides the summary
budget across labelled files. Taskfiles are trusted local configuration.

The optional `Taskfile.tmux.yml` includes the file tools and 12 tmux tools.
Only `tmux_list` and `tmux_capture` are read-only among the tmux tools.
The adapter selects a separate tmux socket by workspace path. Session,
window and pane IDs are local to that server's lifetime. Start, new-window
and split return the three IDs in order. Jobs come from a fixed list of
Go Task entries. The launcher returns immediately. Capture can wait up to
five seconds locally and reports the pane process status separately from
tool success. Lists page by row offset and captures retain the most recent
UTF-8 output within the 1,024-byte summary budget. Captures preserve row
spaces when they fit. On overflow the adapter marks any removal of trailing
spaces before dropping and marking older output as needed. A failed job can be
inspected and rerun until the pane is closed.

The first line of a capture is the pane ID and a status. `running` means
the terminal is live. `status pending` means tmux has observed the terminal
close but has yet to report an exit code or signal. During a bounded wait,
a second pending observation starts one background no-op on the tmux
server to prompt collection of exited children. The deadline still applies.
A final result is `exited=N` or, when tmux exposes the signal, `signal=N`.
The tool's `ok` flag describes the capture operation.

Bagua captions use tmux pane borders and the status bar, outside the text
returned by `tmux_capture`. The server reads `PANCAKES_TMUX_NOTIFY=1` at
startup to enable the `pane-died` hook for named jobs. Each exit, including
a rerun, sends the job, session, pane ID and exit status to libnotify.
The background notifier has a three-second timeout. Notification failure
does not change the pane result.

#### Spine Durability and Egress Isolation

- When the router runs inside a runtime turn, the kernel appends a durable `router.decision` event (`eventlog.KindRouterDecision`) to the local event spine.
- The egress selector (`internal/egress/selector.go`) excludes all spine-only prefixes (`router.`, `preprocess.`, `compaction.`, `ast.`) from outbound inference packets so internal control records never bloat or leak into remote model prompts.

---

### 2.2 Runtime, Consult, and Concurrency (`internal/runtime`, `internal/server`)

- **Branch serialization**: `internal/server` acquires a per-`(session_id, branch_id)` mutex for `/v1/turn` and `/v1/agent-call` to prevent overlapping concurrent requests on the same branch from cross-bleeding answers or racing branch heads.
- **Consult kernel**: `/v1/agent-call` produces a deterministic consult fingerprint, coalesces concurrent normalized-equivalent requests, attaches explainable selector rationale, and persists durable `consult.resolved` and branch-scoped `consult.unresolved` events with schema version `consult.v1`.
- **Preprocessing & Compaction**: optional pre-egress summarization (`internal/preprocess`), Fibonacci-tier AST compaction (`internal/compactor`), and background consolidation (`cmd/dream`, `internal/dream`).

---

### 2.3 Explainer Layer (`internal/vox`, `cmd/vox`)

`vox` delegates its routing and safety gates directly to `internal/router` (`voxCallerAdapter` and `voxDecisionAdapter`) rather than maintaining a duplicate router implementation. Its CLI commands are `ask`, `decide`, `say`, `tools`, `battery`, and `doctor`. Exit codes, chat transport (`VOX_DECISION=chat`, `VOX_VOICE=chat`), and voice fallback behavior remain backward-compatible.

---

### Outbound model transport

The outbound adapter selects the budget independently of CLI or HTTP ingress.
HTTP assembly measures the encoded body, including any Ollama wrapper, with
768 bytes of headroom. The transport checks the serialized HTTP/1.1 request
against 14,336 bytes before sending and disables redirect replay. Hermes and
other HTTP model lanes enforce the same hard ceiling independently.

`-model-mode rpc` requires an absolute Unix socket path in `-model-endpoint`.
Each connection carries a newline-delimited JSON-RPC 2.0 call to
`model.statelessCall`, ID 1. The named parameters are the selected packet.
`-rpc-packet-bytes` is a positive limit on those bytes (default 65,536),
excluding RPC framing. The peer returns a matching ID and a structured model
response in `result` within a 1 MiB response line. Timeout or cancellation
closes the connection. Both transports use deterministic compaction and reject
irreducible oversize packets.

Packet candidate and sent events add `adapter` and `byte_budget` metadata.
`envelope_bytes` counts HTTP request bytes or RPC parameter bytes. The consult
manifest records the active budget and measures the manifest itself in
`actual_bytes`.

## 3. CLI and HTTP Surfaces

### CLI Binaries (all built and checked by `flake.nix`)

| Binary | Package | Role |
|---|---|---|
| `harness` | `cmd/harness` | One-shot turn, HTTP server (`harness serve`), standalone router (`harness route`) |
| `vox` | `cmd/vox` | Explainer CLI backed by `internal/router` |
| `dream-daemon` | `cmd/dream` | Background memory consolidation daemon |
| `demo-cli` | `cmd/demo-cli` | Local demo/replay runner |

### Standalone Router CLI

```bash
harness route -router-mode local "status check"
```

Runs the router unit **without constructing a backend or main inference model adapter**, outputting the JSON `RouteDecision`. The subcommand uses `local` when the mode is unset or `off`; it also accepts `jev`, `http`, and `hermes`. Use `-router-tools tools.json` to supply a tool catalog.

### HTTP Endpoints (`harness serve`)

| Endpoint | Method | Description |
|---|---|---|
| `/v1/route` | `POST` | Standalone router endpoint; invokes only `internal/router` (never `internal/model`). Returns `503` if router is disabled. |
| `/v1/turn` | `POST` | Stateful branch turn; runs an optional router pre-check that can short-circuit before context assembly and inference. |
| `/v1/agent-call` | `POST` | Typed consult ingress with deterministic identity and durable consult events. |
| `/v1/branch/fork` | `POST` | Forks a child branch by reference from a parent branch in the same session. |
| `/v1/session/{id}/replay` | `GET` | Reconstructs the session's branch state and returns durable consult records from the local event spine. |
| `/v1/dream` | `POST` | Runs memory consolidation when the dream daemon is enabled (`-dream-enabled`) and its thresholds are met. Send `{"trigger": true}` to bypass the thresholds. |
| `/healthz` | `GET` | Backend health and `router` status: model names when configured, tool counts, and policy. |
| `/metrics` | `GET` | Latency and counter metrics. |

### Router Configuration Flags & Environment Variables

| Flag | Env Var | Default | Description |
|---|---|---|---|
| `-router-mode` | `HARNESS_ROUTER_MODE` | `off` | `off` \| `local` \| `jev` \| `http` \| `hermes` |
| `-router-taskfile` | `HARNESS_ROUTER_TASKFILE` | `""` | Discover and run local `cactus:` tasks in Hermes mode. Mutually exclusive with `-router-tools` and `-router-commands`. |
| `-router-commands` | `HARNESS_ROUTER_COMMANDS` | `""` | Hermes execution map from tool names to local paths and fixed arguments |
| `-hermes-allow-paid` | `HARNESS_HERMES_ALLOW_PAID` | `false` | Enable Sail and HiAPI fallback with configured credentials |
| `-hermes-decision` | `HARNESS_HERMES_DECISION` | `local` | Explicit reads locally, optional `jev` or `http` for natural language |
| `-hermes-max-requests` | `HARNESS_HERMES_MAX_REQUESTS` | `4` | Total Hermes provider attempts per turn including fallback |
| `-router-preferences` | — | disabled | Repeatable path to tagged Markdown guidance for Hermes reasoning |
| `-router-tools` | `HARNESS_ROUTER_TOOLS` | `""` | Path to JSON tool catalog |
| `-router-decision-endpoint` | `HARNESS_ROUTER_DECISION_ENDPOINT` | `""` | Required HTTP endpoint for `DecisionModel` in `http` mode |
| `-router-caller-endpoint` | `HARNESS_ROUTER_CALLER_ENDPOINT` | `""` | Optional HTTP endpoint for `ToolCaller` in any enabled router mode |
| `-router-jev-bin` | `HARNESS_ROUTER_JEV_BIN` | `""` | Binary path for `JevDecisionModel`; when unset, looks for `jev-decide` on `PATH` |
| `-router-jev-provider` | `HARNESS_ROUTER_JEV_PROVIDER` | `""` | Provider flag passed to `jev-decide` |
| `-router-needle-engine` | `HARNESS_ROUTER_NEEDLE_ENGINE` | `""` | Local `needle3` engine binary |
| `-router-needle-weights` | `HARNESS_ROUTER_NEEDLE_WEIGHTS` | `""` | Local `needle3` weights path |
| `-router-replay` | `HARNESS_ROUTER_REPLAY` | `""` | Deterministic caller replay fixture path |
| `-router-min-prob` | `HARNESS_ROUTER_MIN_PROB` | `0.8` | Minimum decision probability threshold |
| `-router-min-margin` | `HARNESS_ROUTER_MIN_MARGIN` | `0.15` | Minimum top-2 probability margin threshold |
| `-router-allow-write` | `HARNESS_ROUTER_ALLOW_WRITE` | `false` | Permit non-read-only tools without `confirm` |
| `-router-auth-header` | `HARNESS_ROUTER_AUTH_HEADER` | `Authorization` | HTTP auth header name for router endpoints |
| `-router-auth-key` | `HARNESS_ROUTER_AUTH_KEY` | `""` | HTTP auth header value; mutually exclusive with a bearer token |
| `-router-bearer-token` | `HARNESS_ROUTER_BEARER_TOKEN` | `""` | HTTP auth value sent as `Bearer <token>` |

---

## 4. Verification and Release Contract

A release build is green when all of the following pass:

```bash
nix develop -c go vet ./...
nix develop -c go test -race -p 1 ./...
nix flake check
nix build .#harness .#vox .#dream .#demo-cli
```

CI & Releases:
- `.github/workflows/ci.yml` runs `go vet ./...`, `go test -race -p 1 ./...`, and cross-compiles all four binaries (`harness`, `vox`, `dream-daemon`, `demo-cli`) for `linux/amd64`, `linux/arm64`, `darwin/amd64`, and `darwin/arm64` on every push/PR to `master`.
- `.github/workflows/release.yml` builds static tarballs + `checksums.txt` and publishes a GitHub Release on `v*` tag push or `workflow_dispatch`.
- `Taskfile.yml` exposes `task check`, `task build`, `task build:all`, `task release:dry-run`, `task release` (tags & pushes `v<releaseVersion>`), and `task release:dispatch`.
