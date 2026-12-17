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
         │  └──────┬───────┘ └──────┬──────┘  │   │  - Deterministic 14,336B assembler │
         │         └────────┬───────┘         │   │  - Spine-only egress filtering     │
         │                  ▼                 │   │  - Optional Preprocess + Compactor │
         │    Deterministic Safety Gates:     │   │  - Main Inference Adapter          │
         │    1. Validation before confidence │   │    (internal/model: mock|http|     │
         │    2. Multi-call escalation        │   │     ollama)                        │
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

Runs the router unit **without constructing a backend or main inference model adapter**, outputting the JSON `RouteDecision`. The subcommand uses `local` when the mode is unset or `off`; it also accepts `jev` and `http`. Use `-router-tools tools.json` to supply a tool catalog.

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
| `-router-mode` | `HARNESS_ROUTER_MODE` | `off` | `off` \| `local` \| `jev` \| `http` |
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
