# Software Factory Design (`FACTORY.md`)

## 1. Factory Architecture & Seat Ownership

Our factory operates as a three-seat autonomous engineering team inside **Band Desktop**, powered by `Claude Code` (`claude-sonnet-5-5`):

1. **Lead Coordinator (`mandates/coordinator.md`)**
   - Owns stage orchestration, strict sequential progression (`stage-1/` -> `stage-4/`), and Git hygiene.
   - Enforces stage isolation by never reading or referencing later specifications prior to independent approval of the preceding stage.
   - Delivers self-contained, multi-part handoffs containing the full verbatim specification text, exact filesystem paths, and explicit acceptance criteria.

2. **Builder & Optimizer (`mandates/implementer.md`)**
   - Owns service implementation, performance engineering, and dispatch optimization.
   - Copies forward each verified stage cleanly (asserting zero nested `.git` directories) before extending functionality.
   - Builds an independent verification harness alongside the service: a day simulator (`cmd/daysim`), a multi-worker load and `SIGKILL` crash tester (`cmd/loadtest`), a cross-version upgrade verifier (`cmd/upgradecheck`), and a headless Chromium browser check (`tests/console/check_console.py`).

3. **Independent Auditor (`mandates/reviewer.md`)**
   - Owns adversarial black-box and white-box specification auditing with read-only repository discipline.
   - Builds standalone HTTP edge-case probes, randomized twin-comparison fuzzers across restarts and exports, disk-stall correlation tests, and Playwright UI audits.
   - Publishes formal `REJECTED` verdicts with minimal reproduction scripts on any defect, and `APPROVED` verdicts only after full regression verification.

## 2. Key Design Choices & Rationale

- **Pure Go (`golang:1.25`) Single-Binary Service:** Chosen over interpreted runtimes to guarantee sub-second p99 latency under 50-concurrent-request load on 2 vCPUs, true multi-core execution without GIL contention, and a ~9 MB `FROM scratch` Docker image with zero external runtime dependencies.
- **Single-Lock In-Memory State Machine + Group-Committed Journal:** All domain state lives in memory behind a single lock (`internal/engine`), separated from optimization heuristics (`internal/planner`). Every acknowledged response waits for a preallocated binary write-ahead log (`internal/journal`) synced via group-committed `fdatasync`, cleanly truncating torn frames after `SIGKILL`.
- **Marginal Opportunity-Cost Dispatch Policy:** Evaluates interleaved multi-order courier stop plans and prices scarce courier time by real-time marginal opportunity cost, closing **+32% to +53%** of the value gap over the starting policies while bounding per-request stop evaluations for deterministic replay.

## 3. How the Factory Catches Bad Results

- **Adversarial Review Loops:** Every stage undergoes independent specification probing before progression:
  - *Stage 1:* Rejected on first review (`a7914fa`) when the reviewer's binary-key probe exposed non-UTF-8 `Idempotency-Key` corruption across container restarts and `/_test/import`. Remediated and re-verified.
  - *Stage 2:* Rejected on first review (`4920267`) due to tick latency spikes under storm load and console layout overlap. Remediated via bounded evaluation work and CSS grid fixes.
  - *Stage 3:* Rejected on first review (`b9ad936`) due to console row alignment on courier shift badges. Remediated and re-verified.
  - *Stage 4:* Passed first review (`ac83e72`) including full cross-stage isolated verification (`s4-rev-all-iso-01`).
- **Dual-Mode Harness Gates:** Every stage is verified via `python -m harness run` in both host and `--mode isolated` (no outbound network) modes, plus next-stage overshoot checks to ensure no stage folder leaks future behavior.

## 4. What We Tried, Challenges & Measured Costs

- **Rolling 5-Hour Rate Limit Windows:** Running three `claude-sonnet-5-5` seats across four stages with full-scale `SIGKILL` stress tests hit Anthropic's rolling 5-hour usage cap several times. In-flight sessions interrupted mid-check required clean room resume prompts so `@coordinator` could re-issue self-contained handoffs without losing state.
- **Torn JSONL Telemetry Recovery:** Because rate-limit cutoffs truncated mid-line JSONL records in session logs, `usage.json` extraction required filtering truncated lines while preserving valid Unicode line separators (`splitlines()`).
- **Measured Footprint (`usage.json`):**
  - **Active Competition Sessions:** 3 seat sessions (`coordinator`, `implementer`, `reviewer`)
  - **Model:** `claude-sonnet-5-5`
  - **Output Tokens:** 1,913,008 tokens
  - **Cache Read / Write:** 431,917,545 read / 14,223,823 write tokens
  - **Wall-Clock Span:** Nov 26, 2026 15:13 UTC – Nov 29, 2026 20:47 UTC
