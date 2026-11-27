# Dispatch, stage 1

## Build and run

From this directory:

```sh
docker build -t dispatch-stage-1 . && docker run --rm -e PORT=8080 -p 8080:8080 dispatch-stage-1
```

`GET http://localhost:8080/health` answers `200` once the service is ready (well under a
second). The service listens on `PORT` (default `8080`). It needs no network access at run
time and no configuration. Load a world with `POST /_test/reset` before calling anything else.

To keep the container for restarts, name it instead of removing it on exit:

```sh
docker run -d --name dispatch -e PORT=8080 -p 8080:8080 dispatch-stage-1
docker kill dispatch && docker start dispatch   # state survives
```

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | listening port |
| `DATA_DIR` | `/data` | where the journal lives (declared as a volume) |

## Layout

| Path | Contents |
|---|---|
| `cmd/dispatch` | the server |
| `internal/api` | routing, headers, strict body validation |
| `internal/engine` | state, check order, state transitions, idempotency, export and import |
| `internal/journal` | the durable log: group commit, atomic replacement, recovery |
| `internal/planner` | the dispatch policy |
| `internal/model` | domain types, travel, value and money arithmetic |
| `internal/sim` | day simulator, the section 12 baseline, rule checks |
| `cmd/daysim` | compares the planner with the baseline |
| `cmd/loadtest` | load, latency and kill-recovery checks against a running server |

## Design

**One state machine.** All state is in memory behind one lock. Each request runs the checks
in the order of the specification, applies its effects, and appends one journal record that
holds the new value of everything it changed, including the policy's plan and the stored
idempotent response. Replaying records involves no business logic.

**Durability.** A response is sent only after the journal is synced up to the state the
response reflects, reads and refusals included. Concurrent requests share one `fdatasync`
(group commit). The journal file is preallocated in zero-filled chunks, which keeps syncs
short. Reset and import write a new journal and rename it over the old one. A torn write at
the end of the log is cut off on start. If the disk fails, the process stops rather than
answer without durability.

**Export** is a JSON envelope around the compressed state, with a SHA-256 digest. The state
is one opaque string, so a client may re-serialise the document; anything else that differs
from what the service produced is refused.

**Exact storage.** The journal and the export are JSON, which holds only Unicode strings.
An `Idempotency-Key` is a raw header value that need not be UTF-8, so it is stored as bytes.
Strings in request bodies must be Unicode text: invalid UTF-8, or an escape for half of a
surrogate pair, makes the body malformed (`422`).

**Dispatch policy.** Accepted orders wait in a tentative queue per courier. A queue scores
the value its orders will earn minus the price of the courier time it uses.

- A new order goes to the position that raises the score most. It is refused if no position
  adds at least half its price, or if it does not pay for the courier time it takes.
- The price of courier time is zero while demand fits the fleet. Under load it is the
  earnings per second of the last recent order that still fits when the best paying work is
  taken first, scaled down while many couriers stand free.
- Queued orders are moved and swapped between couriers when that raises the total.
- Under load a courier is committed only when it must leave to reach the restaurant in time.
- Independently of the policy, the engine gives any order past `promised_by` to an idle
  courier before a response leaves.

The work per request is bounded by counting evaluated orders, not by a timer, so decisions
are reproducible after a restart or an import.

## Tests and tools

All of these run in the Go image, from this directory:

```sh
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go test ./...
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25 go test -race -short ./internal/api ./internal/journal
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -seeds 5
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -holdout -seeds 5
```

Load test against a running container (it resets the service):

```sh
docker run --rm --network host -v "$PWD":/src:ro -w /src golang:1.25-alpine \
  go run ./cmd/loadtest -url http://localhost:8080 -scenario full-local
```

For the durability check add `-crash`, and while it runs execute
`docker kill dispatch && docker start dispatch`. The tool waits for the service, repeats every
acknowledged request, and fails if any answer differs or any acknowledged state is missing.
