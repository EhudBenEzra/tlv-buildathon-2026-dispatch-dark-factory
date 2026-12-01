# Dispatch — Dark Factory Submission

A high-performance, crash-durable food-delivery dispatch service and operations console built autonomously across all four stages (`stage-1/` through `stage-4/`) by a three-seat multi-agent software factory in Band Desktop.

## Repository Structure

| Path | Description |
|---|---|
| `stage-1/` | Core HTTP API, strict validation & check ordering, write-ahead group-committed journal, binary-safe idempotency, state export/import, and demand-aware dispatch optimizer |
| `stage-2/` | Multi-order courier capacity (1–4) and dynamic routes, shared-travel courier pay, historical `as_of` queries, Stage 1 export upgrade path, and embedded Operations Console (`/console`) |
| `stage-3/` | Time-of-day traffic speed tables, courier working shifts, scheduled orders, offline/late courier reports, and live delivery `eta` projections |
| `stage-4/` | Order cancellations, courier offline/online transitions, report undo (`POST /couriers/{id}/reports/undo`), and two-restaurant combined orders |
| `mandates/` | Generic, reusable role mandates (`coordinator.md`, `implementer.md`, `reviewer.md`) governing the factory |
| `FACTORY.md` | Architecture and operational workflow of the three-seat Band Desktop factory |
| `room.json` | Complete exported Band room transcript including all handoffs, tool calls, rejections, remediations, and approvals |
| `usage.json` | Token and session usage telemetry generated via `python -m harness usage` |

## Architecture Highlights

- **Language & Runtime:** Pure Go (`golang:1.25`) standard library with zero external runtime dependencies, packaged into a ~9 MB `FROM scratch` Docker image.
- **Single-Lock In-Memory State Machine:** All domain state resides in memory behind a single read/write lock, executing specification checks in exact order and isolating business rule enforcement (`internal/engine`) from optimization heuristics (`internal/planner`).
- **Crash Durability & Group Commit:** Every acknowledged response (including reads and refusals) waits for a custom binary write-ahead journal (`internal/journal`) preallocated in zero-filled 32 MiB chunks and synced via group-committed `fdatasync`. Torn frames after `SIGKILL` are truncated cleanly on startup.
- **Opportunity-Cost Dispatch Optimizer:** Models courier stops dynamically and prices scarce courier time by real-time marginal opportunity cost, closing **+32% to +53%** of the value gap over the starting baseline policies while bounding per-request evaluation work for deterministic replay across restarts and imports.
- **Self-Contained Operations Console:** Embedded directly into the Go binary (`//go:embed`) with strict CSP headers (`default-src 'none'`), zero external network requests, XSS-safe DOM rendering, and stale-response protection.

## Quick Start

Each stage directory contains its own `Dockerfile` and detailed `RUN.md`. To build and run Stage 4:

```bash
cd stage-4
docker build -t dispatch-stage-4 .
docker run --rm -e PORT=8080 -p 8080:8080 dispatch-stage-4
```

Verify health and open the operations console:
- Health check: `GET http://localhost:8080/health`
- Operations console: `http://localhost:8080/console`
