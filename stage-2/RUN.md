# Dispatch, stage 2

## Build and run

From this directory:

```sh
docker build -t dispatch-stage-2 . && docker run --rm -e PORT=8080 -p 8080:8080 dispatch-stage-2
```

`GET http://localhost:8080/health` answers `200` once the service is ready (about a second).
The service listens on `PORT` (default `8080`). It needs no network access at run time and no
configuration. Load a world with `POST /_test/reset` before calling anything else. The
operations console is at `http://localhost:8080/console`.

To keep the container for restarts, name it instead of removing it on exit:

```sh
docker run -d --name dispatch -e PORT=8080 -p 8080:8080 dispatch-stage-2
docker kill dispatch && docker start dispatch   # state survives
```

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | listening port |
| `DATA_DIR` | `/data` | where the journal lives (declared as a volume) |

To upgrade from stage 1, export from the stage 1 service and import into this one:

```sh
curl -s http://old:8080/_test/export | curl -s -X POST --data-binary @- http://new:8080/_test/import
```

## Layout

| Path | Contents |
|---|---|
| `cmd/dispatch` | the server |
| `internal/api` | routing, headers, strict body validation |
| `internal/engine` | state, check order, reports, routes, shared pay, reads of the past, idempotency, export, import and the stage 1 upgrade |
| `internal/journal` | the durable log: group commit, atomic replacement, recovery |
| `internal/planner` | the dispatch policy |
| `internal/console` | the operations console: one page, its style and its script |
| `internal/model` | domain types, route validity, travel, value and money arithmetic |
| `internal/sim` | day simulator, the starting policy of the specification, rule checks |
| `cmd/daysim` | compares the planner with the starting policy |
| `cmd/loadtest` | load, latency and kill-recovery checks against a running server |
| `cmd/upgradecheck` | end-to-end upgrade check against running stage 1 and stage 2 servers |
| `tests/console` | browser checks of the console |

## Design

**One state machine.** All state is in memory behind one lock. Each request runs the checks
in the order of the specification, applies its effects, and appends one journal record that
holds the new value of everything it changed, including the policy's plan and the stored
idempotent response. Replaying records involves no business logic.

**The rules do not depend on the policy.** The engine applies a policy's dispatches and
routes only if they are allowed: room for the order, exactly the stops the held orders need,
pickups before drop-offs, one route per courier and response, and the same next stop for a
courier on its way. It also gives any order past `promised_by` to a courier that holds
nothing before a response leaves.

**Durability.** A response is sent only after the journal is synced up to the state the
response reflects, reads and refusals included. Concurrent requests share one `fdatasync`
(group commit). The journal file is preallocated in zero-filled chunks, which keeps syncs
short. Reset and import write a new journal and rename it over the old one. A torn write at
the end of the log is cut off on start. If the disk fails, the process stops rather than
answer without durability.

**Reading the past.** Every order keeps the times of its dispatch, pickup and delivery, and
the ledger is in delivery order, so an order or the summary `as_of` a time follows from the
current state.

**Export** is a JSON envelope around the compressed state, with a SHA-256 digest. The state
is one opaque string, so a client may re-serialise the document; anything else that differs
from what a service produced is refused. Version 3 is this service's, and its digest covers
the version label too; version 2, the stage 1 document, is converted on import: each courier
gets capacity 1, its order becomes its route, and stored responses are kept byte for byte.

**Exact storage.** An `Idempotency-Key` is a raw header value that need not be UTF-8, so it
is stored as bytes. Strings in request bodies must be Unicode text: invalid UTF-8, or an
escape for half of a surrogate pair, makes the body malformed (`422`).

**Dispatch policy.** Each courier has a plan of stops: those of its route, interleaved with
the pickups and drop-offs of orders not yet dispatched to it. A plan scores the value its
orders will earn minus the price of the courier time it uses.

- A new order's two stops go where a plan's score rises most. It is refused if even there it
  adds less than 45% of its price, or, while courier time is scarce, does not pay for the
  time it takes.
- While demand fits the fleet courier time has only a token price, which chooses between
  places that earn the same. Under load its price is the earnings per second of the last
  recent order that still fits when the best paying work is taken first, allowing for the
  time orders save by sharing trips, and scaled down while many couriers have room.
- Undispatched orders move between plans, and a courier's stops are re-sequenced, when that
  raises the total.
- An order is dispatched when its courier is about to leave for its pickup. Under load an
  empty courier waits until it must leave.

The work per request is bounded by counting evaluated stops, not by a timer, so decisions
are reproducible after a restart or an import. The bounds also set how long a request holds
the engine: even with every plan full, a tick takes a few milliseconds, so 50 queued ticks
stay well inside the one-second limit.

## Tests and tools

All Go commands run in the Go image, from this directory:

```sh
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go test ./...
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25 go test -race -short ./internal/api ./internal/journal ./internal/engine
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -seeds 5
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -holdout -seeds 5
```

Load test against a running container (it resets the service):

```sh
docker run --rm --network host -v "$PWD":/src:ro -w /src golang:1.25-alpine \
  go run ./cmd/loadtest -url http://localhost:8080 -scenario full-local
```

`-capacity 4` gives every courier that capacity. For the durability check add `-crash`, and
while it runs execute `docker kill dispatch && docker start dispatch`. The tool waits for the
service, repeats every acknowledged request, and fails if any answer differs or any
acknowledged state is missing.

Upgrade check, with the stage 1 image on port 8001 and two stage 2 containers on 8002
(named `s2`) and 8003 (it resets and overwrites all three). It needs a Go toolchain where
`docker` is available, for the restart command:

```sh
CGO_ENABLED=0 go build -o upgradecheck ./cmd/upgradecheck
./upgradecheck -old http://localhost:8001 -new http://localhost:8002 \
  -second http://localhost:8003 -restart 'docker kill s2 && docker start s2'
```

Console checks in a real browser, with Python, Playwright and Chromium (they reset the
service):

```sh
python3 tests/console/check_console.py --url http://localhost:8080 --shots /tmp/console-shots
```
