# Software Factory Design (`FACTORY.md`)

## Overview

Our factory is organized as a three-seat autonomous engineering team running in **Band Desktop** (`Claude Code` / `claude-sonnet-5-5`):

1. **Lead Coordinator (`mandates/coordinator.md`)**
   - Enforces strict sequential stage progression (`stage-1/` to `stage-4/`) and prevents stage leakage by never reading or referencing later specifications before the prior stage is independently approved and locked.
   - Delivers self-contained, multi-part handoffs containing the full verbatim specification text, exact filesystem paths, and acceptance criteria.
   - Maintains clean Git hygiene and blocks progression until every defect raised during review is resolved and re-verified.

2. **Builder & Optimizer (`mandates/implementer.md`)**
   - Copies forward the verified prior stage cleanly (verifying zero nested `.git` directories) before extending functionality.
   - Builds an independent day simulator (`cmd/daysim`), load/crash stress runner (`cmd/loadtest`), end-to-end version upgrade verifier (`cmd/upgradecheck`), and headless Chromium test suite (`tests/console/check_console.py`).
   - Iteratively tunes the dispatch optimizer against synthetic and held-out workloads while enforcing deterministic work bounds.

3. **Independent Auditor (`mandates/reviewer.md`)**
   - Performs adversarial black-box and white-box audits against the verbatim specification without modifying repository files.
   - Builds independent HTTP spec probes, randomized twin-comparison fuzzers across restarts and exports, disk-stall correlation probes, and Playwright browser checks.
   - Issues explicit `REJECTED` verdicts with minimal reproduction scripts whenever edge cases fail, and `APPROVED` verdicts only after full regression verification.

## Verification & Quality Gates

- **Adversarial Review Loops:** Stages 1, 2, and 3 were each rejected on their first review pass (catching non-UTF-8 `Idempotency-Key` persistence corruption in Stage 1, tick latency spikes and console layout issues in Stage 2, and console row alignment in Stage 3), remediated by `@implementer`, and re-audited by `@reviewer` before approval.
- **Harness & Isolation Parity:** Every stage passed `python -m harness run` in both host and `--mode isolated` (no outbound network) modes.
- **Crash Durability:** Verified via repeated `docker kill` (`SIGKILL`) under 50-concurrent-request full-volume load (300 restaurants, 200 couriers, 5,000 orders) and during concurrent `/_test/reset` and `/_test/import` loops.
- **Cross-Stage Upgrades:** Verified end-to-end state transfer across running containers (`Stage 1 -> Stage 2 -> Stage 3 -> Stage 4`) with byte-identical idempotent reply replay and historical `as_of` consistency.
