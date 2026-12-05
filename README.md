# NullByte

> **An evidence-native agent for security work and everything around it.**
> Give it a goal; it acts, observes, and leaves a timeline you can audit.

**English** · [简体中文](README.zh-CN.md)

`Go 1.23+` · `React 18` · `SQLite` · `single binary` · `AGPL-3.0`

---

NullByte is a local-first, general-purpose agent. It is not tied to a single domain or a
fixed workflow: CTF, AWD, penetration testing, vulnerability research, or any other task
of the form *known origin → unknown path → checkable goal*.

It is built around one idea: **the world, not the model, decides what is true**. Every
step produces an observation; every conclusion has to point at the observation behind it.

---

## The philosophy

Most agent frameworks start from a prompt and a mutable scratchpad. NullByte starts from
an **append-only timeline** and forces itself to live with what it can observe.

**1. The world has veto power.**
A plan is a prediction. A tool result is the reply. Only the reply can confirm or refute
the prediction. The agent is allowed to be wrong; it is not allowed to pretend it was
never wrong.

**2. Evidence over assertion.**
A finding is a *record*, not a truth. It cites evidence from the same run. Findings
without valid evidence are marked `[unverified]` and cannot be used as the source fact of
the next assignment. `verified` means **evidence-linked** — the evidence exists, belongs
to this run, and actually supports a citation. It does not mean the natural-language
claim has been semantically proven; that judgment stays with the planner and the human.

**3. Append-only memory.**
The timeline is the shared world. Nothing is edited in place: corrections are new
records, dead ends stay visible, achieved goals can be reopened with a reason. A per-run
genesis anchor and a hash chain make silent edits detectable.

**4. Attention is scarce.**
The commander does not receive the whole timeline. It sees a compact overview and pulls
`frontier / get / search / neighbors` on demand. Tool-level detail goes to a separate
**subtimeline** — for humans and for fallback models — not into the commander's context.

**5. Failure is data.**
A timeout, a dead end, a rejected hypothesis: all are first-class findings. When a soft
budget expires, the worker's recent tool observations are summarized into an inventory
instead of being thrown away.

**6. Time, not turns.**
There is no arbitrary step cap. Work stops on a checkable goal, an empty queue, a wall
clock, or a real error. Streaming calls have first-token and idle watchdogs with bounded
retries, so a dead connection does not burn the whole budget.

**7. Teams are cooperative, not adversarial.**
Workers are teammates sharing a war room, not mutually hostile processes. Private
messages, broadcasts, credentials, attack vectors and dead ends are coordination signals.
Trust routes attention; it never overrides an observation. We do not claim OS-level
isolation between workers — and we do not need it to cooperate.

---

## How it works

```text
             ┌─────────────────────────────┐
             │  Web UI  ·  CLI  ·  HTTP    │
             └──────────────┬──────────────┘
                            │
                   ┌────────▼────────┐
                   │   Service.Run   │
                   │  planner loop   │
                   └───┬─────────┬───┘
                       │         │
        bounded reads  │         │  assignments
                       │         │
              ┌────────▼───┐  ┌──▼──────────────┐
              │  Planner   │  │  Worker (child)  │
              │  timeline  │  │  shell/files/    │
              │  tool      │  │  HTTP/MCP tools  │
              └────────┬───┘  └──┬───────────────┘
                       │         │
              ┌────────▼─────────▼───────────┐
              │  Append-only timeline (SQLite)│
              │  events · evidence · findings │
              │  goals · assignments          │
              │  subtimeline · war room       │
              └───────────────────────────────┘
```

- **Timeline** — immutable events, each linked into a hash chain. Evidence, findings,
  assignments, goal decisions and team messages all live here.
- **Planner** — reads a bounded projection of the run and emits a JSON plan: next
  assignments, provisional findings, and a goal decision. It has exactly one read-only
  tool for the main timeline; it cannot execute shell.
- **Worker** — one assignment per child process. It uses a full toolset (shell, files,
  HTTP, MCP), writes evidence and findings back, and can publish coordination messages to
  the war room.
- **Subtimeline** — every tool call is kept as a compact, redacted observation per
  assignment (retention-bounded). Used by humans and for on-demand fallback reads, never
  injected into the planner's prompt.
- **War room** — team messages (`credential`, `bridge`, `dead_end`, `finding_claim`,
  `ask`, `attack_vector`, `exploit_found`, `opponent_patched`, `flag_format`, `score`)
  with broadcast/private scope and AWD objective kinds.

### Lifecycle

1. A run is created with a goal and a scope.
2. The first attempt is a bootstrap: either solve it or leave a compact inventory.
3. The planner reads the bounded view, creates assignments, and may publish leads.
4. Workers claim assignments, act, and write evidence/findings back.
5. A verified result or flag emits a **goal candidate**. The planner decides whether to
   accept it; nothing is auto-achieved.
6. When the goal is achieved, the run stops. Every step stays in the timeline.

---

## Features

- **Evidence-linked findings** with `verified` / `[unverified]` states and per-run
  evidence ownership checks.
- **Hash-chained audit trail** plus a genesis anchor for each run.
- **Bounded planner reads**: `overview`, `frontier`, `get`, `search`, `neighbors` — no
  full-timeline dump.
- **Subtimeline console**: per-assignment tool calls, SSE live tail, retention and
  truncation metadata.
- **Streaming stability**: first-token / idle / attempt watchdogs, exponential backoff,
  cumulative retry budget, and no double-execution of tool calls.
- **Soft budgets with real summaries**: on timeout, the worker's latest observations are
  passed to a tool-less conclude phase that writes an inventory instead of "no evidence".
- **Team and AWD mode**: war room, private/broadcast intel, trust-weighted routing,
  `objective_kind` (attack / defend / recon), and attack vectors that can be reused by
  the other side.
- **Web console**: bounded timeline, frontier, record detail, war room, subtimeline,
  settings.
- **Local-first**: one binary + SQLite + embedded React UI; OpenAI-compatible and
  Anthropic providers; no external database.

---

## Quick start

Requirements: Go 1.23+ and Node 20+.

```bash
git clone <repo>
cd nullbyte

# build the UI, embed it, and produce a CGO-free binary
bash scripts/build.sh

# run
./bin/nullbyte-linux-amd64 -l 0.0.0.0:8787
```

Open the UI, configure a provider (base URL, model, API key) in **Settings**, then create
a run with a goal, a scope, and an attachment or URL.

CLI mode, against the same data directory:

```bash
./bin/nullbyte-linux-amd64 timeline -run <run-id> -worker cli-worker
```

Development:

```bash
go run ./cmd/nullbyte -l 127.0.0.1:8787
cd web && npm run dev   # optional UI dev server
```

Release builds are Linux-only:

```bash
GOOS=linux GOARCH=amd64 bash scripts/build.sh
```

> Worker subprocesses share the same OS user as the server, but each run now has
> its own workspace at `workspace/<runID>/`. Put any starting attachment there;
> runs created before per-run isolation fall back to the shared workspace.

---

## Forensic archive

The database is always the core: the agent's reads, writes, scheduling, queries
and evidence chain all live in SQLite. The raw archive is **an optional,
write-only artifact for humans**, never a source the agent reads.

- **Off by default.** A run only writes raw sessions when it is created with
  **Full session archive (competition / forensics)** in the UI (API:
  `"sessionArchive": true`). Normal runs create no directory and pay no cost.
- **Per-run workspace.** Every new run executes in `workspace/<runID>/`;
  `ProcessWorker`'s cwd and the file tools' root both point there, so two runs
  cannot see each other's files. The run records an explicit isolated/legacy
  marker at creation: an isolated run whose directory disappeared is an error,
  not a silent fallback to the shared root. Deleting a run (or its project)
  removes only that run's directory.
- **Archive location is server-owned.** The raw archive lives in
  `data/archives/<runID>/`, not in the worker workspace. The worker never gets
  that path: it streams records over an inherited stdout pipe
  (`cmd.Stdout`, not a worker-writable file) and the parent process is the only
  writer of the authoritative file. The directory is `0700` and files are
  `0600`; symlinks, hard links and non-regular files are refused, and the
  directory is re-checked (including ancestors) before every append.
- **What is archived**:
  - `planner.jsonl` — complete planner requests (system, messages, tools) and
    responses, including reasoning;
  - `<assignmentID>.jsonl` — complete worker model requests/responses, every
    tool call with full arguments, and every tool result with the output, exit
    code, stdout/stderr and duration; tool-level caps (`read_file` window,
    `grep`/`list_dir` limits) are recorded as `truncations`;
  - for archived runs the full pre-truncation shell stdout/stderr are written
    as content-addressed `*.raw` files next to the JSONL and referenced by
    name/sha256/size (the `.raw` file is marked truncated if it exceeded the
    32 MiB capture cap). The model still sees the normal clipped output.
  Each LLM call is one atomic `llm_exchange` record (request and response
  together), lines are written in one atomic write and fsynced, and each line
  carries `prevHash`/`hash` (a sha256 hash chain). A per-run manifest records
  the expected files, record counts, last hashes and sizes **and** is mirrored
  into the database, so deletion/truncation is detectable. The manifest anchor
  is monotonic: reopening an archive can raise it when the file grew, but a
  shorter/changed file never shrinks the anchor and is reported as
  `partial`/`truncated`. The child stream and parent drain are bounded
  (64 MiB total, adaptive drain timeout); hitting the cap marks the archive
  incomplete. There is **no redaction**; the subtimeline stays
  summarized/redacted.
- **0a legacy archives are preserved, not migrated.** A run migrated from
  `0a781a4` keeps its old `workspace/<runID>/.nullbyte/sessions` directory
  exactly where it is. Full export adds a separate `legacyArchive` section with
  `legacy: true` and `verified: false`; those files are shown read-only, never
  re-encoded, never merged into `sessions`, and the source directory is never
  deleted. `archiveVerified` is false whenever a legacy section is present.
- **Two exports** (`GET /api/runs/{id}/export`):
  - `scope=timeline` (default, unchanged): run/goal/events/findings/assignments
    from the database. This is the everyday export.
  - `scope=full` (competition / forensics): the same database data plus the
    subtimeline, genesis/meta anchors, team trust/deliveries, brief/checkpoint,
    `teamMessages` (including private messages), `privateEvidence`, and
    `sessions` (readable raw JSONL plus raw-file metadata). If the run opted in
    at creation, a stopped run returns `200` even if the archive is damaged:
    DB primary data is complete and the archive section reports
    `archiveStatus: ok|partial|missing`, `archiveVerified`, `missingFiles`,
    `truncatedFiles` and `archiveError`. A running run returns `409` because a
    consistent DB+archive snapshot cannot be taken while it advances (the
    default timeline export still returns `200`). Only a run created without
    the archive also returns `409`. It deliberately
    **does not include workspace files, attachments or generated artifacts**.
- **Full-export access.** Full exports contain unredacted exchanges and private
  data. By default the login account must be enabled and a valid session
  presented; `fullExportAllowLoopback` is an explicit opt-in for loopback-only
  use, and requests carrying forwarding headers never qualify. Every
  allow/deny is recorded in the run's audit log. Same-OS-user filesystem
  attacks (swapping `data/archives` for a symlink between checks) remain an
  accepted residual: the server revalidates every ancestor before each
  open/read/delete, but it cannot fully close a TOCTOU window against the same
  user; a different service user or container is required for that.
  the run's audit log.

The full export is a forensic bundle, not an agent input: nothing in
`planner.jsonl` or `<assignmentID>.jsonl` is ever injected into the planner's or
a worker's context.

---

## Configuration

`config.json` lives next to the binary (or under `-data`). The data directory holds
`nullbyte.sqlite`, the workspace and run artifacts. Sensitive local files are ignored by
git.

Runtime knobs (0 means "not set" unless stated):

| Key | Meaning |
|---|---|
| `timelineWorkers` | parallel worker slots |
| `timelineEvents` | event window passed to the planner |
| `maxOutputTokens` | runtime fallback for the per-reply output cap (0 = default 32,768); `providers[].maxTokens` wins when set |
| `contextWindow` | runtime fallback context budget (0 = default 1,000,000); `providers[].contextWindow` wins when set |
| `timelineAssignmentSoftSeconds` | soft budget per assignment (0 = none) |
| `timelineAssignmentHardSeconds` | hard timeout per assignment (0 = none) |
| `timelineRunWallSeconds` | wall clock for the whole run (0 = none) |
| `timelineBootstrapSeconds` | bootstrap budget (default 300) |
| `plannerReadSeconds` | planner read loop budget (0 = none) |
| `streamFirstTokenSeconds` | first-token watchdog (default 60) |
| `streamIdleSeconds` | idle watchdog (default 90) |
| `streamMaxRetries` | transport retries (default 3) |
| `streamRetryBudgetSeconds` | cumulative retry budget (default 900) |
| `streamAttemptMaxSeconds` | max silence per attempt (default 300) |

Per-provider model settings: `providers[].contextWindow`, `providers[].maxTokens`
and `providers[].temperature`. A zero context/output value inherits the runtime
fallback above (then the built-in default); explicit values are validated in
the `4096–1,000,000` (context) and `256–200,000` (output) ranges. `temperature`
is `0–2`; `temperatureSet=true` makes an explicit `0` really send `0` (otherwise
the field is omitted and the model default applies). The planner and every
worker share the same resolved values; there is no worker-only context clamp.
Hand-edited invalid configs fail at startup (`config.Load` validates), and the
UI/API rejects them with `400`.

---

## API (selected)

All endpoints require the normal auth/same-origin middleware.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/runs/{id}/timeline/overview` | goal, counts, open work |
| `GET` | `/api/runs/{id}/timeline/frontier` | open assignments and recent findings |
| `GET` | `/api/runs/{id}/timeline/get` | one event/finding/assignment with context |
| `GET` | `/api/runs/{id}/timeline/search` | bounded text/kind/actor search |
| `GET` | `/api/runs/{id}/subtimeline/{assignmentId}` | tool console for one assignment |
| `GET` | `/api/runs/{id}/team/messages` | war-room messages (scope/kinds/limit) |
| `POST` | `/api/runs/{id}/timeline/run` | start the planner/worker loop |
| `POST` | `/api/runs/{id}/timeline/cancel` | stop the run / release claims |
| `POST` | `/api/runs/{id}/timeline/reopen` | reopen an achieved goal with a reason |
| `POST` | `/api/runs/{id}/timeline/pause-batch` | stop claiming new work, keep running workers |
| `GET` | `/api/runs/{id}/export` | download the run as JSON (`scope=timeline` default, `full` for the forensic bundle) |
| `DELETE` | `/api/runs/{id}` | delete the run and all run-scoped data |

---

## Project layout

```text
cmd/nullbyte/            entrypoint, CLI, worker child
internal/timeline/       timeline kernel: store, planner, worker, service,
                         goal candidate, subtimeline, war room, console
internal/llm/            OpenAI-compatible / Anthropic clients, streaming + retry
internal/tool/           shell, files, HTTP, MCP integration
internal/server/         HTTP API, auth, embedded UI
internal/config/         config schema, defaults, validation, migrations
web/                     React console (timeline, war room, subtimeline, settings)
scripts/build.sh         build UI + embed + cross-compile
```

---

## Status and limits

NullByte is under active development. It has been exercised against live providers and
real CTF targets, but treat it as a research-grade tool:

- Workers are not container-isolated; the threat model is a cooperative team, not
  mutually hostile processes.
- `verified` is **evidence-linked**, not a semantic proof of a natural-language claim.
- The console and API are evolving; legacy fields may still exist for compatibility.
- SQLite is single-writer; very large runs benefit from periodic export/rotation.
- The default prompt set is tuned for offensive security; other domains may need prompt
  and tool adjustments.

---

## Contributing

Issues and pull requests are welcome. By submitting a contribution you agree that it may
be licensed under both AGPL-3.0 and the project's commercial license.

---

## Acknowledgements

- **coolmoon** — for the philosophical sparks, the long conversations about what an agent
  should be, the support across many projects, and for believing in these ideas before any
  of them worked. She did not write the code; a lot of the direction is hers.

---

## License

Copyright (C) 2026 **guaidao2**.

**"Author Group"** means the original author, together with any company, team, or other
entity that the original author owns, controls, is employed by, or is affiliated with —
now or in the future, including entities whose names or structures change. The Author
Group is not required to be named or enumerated.

For everyone outside the Author Group, this project is licensed under the **GNU Affero
General Public License v3.0 (AGPL-3.0)**. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
If you modify, distribute, or make this project available over a network, you must comply
with AGPL-3.0, including making the complete corresponding source code available under
the same license.

The Author Group is not bound by the AGPL-3.0 obligations above and retains all rights,
including the right to use, license, and distribute the project under other terms
(including closed-source or commercial terms). Commercial or closed-source use outside
the Author Group requires a separate license from the author.
