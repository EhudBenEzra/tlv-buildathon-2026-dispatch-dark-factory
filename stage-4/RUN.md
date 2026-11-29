# Dispatch, stage 3

## Build and run

From this directory:

```sh
docker build -t dispatch-stage-3 . && docker run --rm -e PORT=8080 -p 8080:8080 dispatch-stage-3
```

`GET http://localhost:8080/health` answers `200` once the service is ready (about a second).
The service listens on `PORT` (default `8080`). It needs no network access at run time and no
configuration. Load a world with `POST /_test/reset` before calling anything else. The
operations console is at `http://localhost:8080/console`.

To keep the container for restarts, name it instead of removing it on exit:

```sh
docker run -d --name dispatch -e PORT=8080 -p 8080:8080 dispatch-stage-3
docker kill dispatch && docker start dispatch   # state survives
```

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | listening port |
| `DATA_DIR` | `/data` | where the journal lives (declared as a volume) |

To upgrade from stage 1 or stage 2, export from the old service and import into this one:

```sh
curl -s http://old:8080/_test/export | curl -s -X POST --data-binary @- http://new:8080/_test/import
```

## Layout

| Path | Contents |
|---|---|
| `cmd/dispatch` | the server |
| `internal/api` | routing, headers, strict body validation |
| `internal/engine` | state, check order, reports, routes, shifts, shared pay, estimates, reads of the past, idempotency, export, import and the upgrades |
| `internal/journal` | the durable log: group commit, atomic replacement, recovery |
| `internal/planner` | the dispatch policy |
| `internal/console` | the operations console: one page, its style and its script |
| `internal/model` | domain types, route validity, traffic, money arithmetic |
| `internal/sim` | day simulator, the starting policy of the specification, rule checks |
| `cmd/daysim` | compares the planner with the starting policy |
| `cmd/loadtest` | load, latency and kill-recovery checks against a running server |
| `cmd/upgradecheck` | end-to-end upgrade checks against running servers of all three stages |
| `tests/console` | browser checks of the console |

## Design

**One state machine.** All state is in memory behind one lock. Each request runs the checks
in the order of the specification, applies its effects, and appends one journal record that
holds the new value of everything it changed, including the policy's plan and the stored
idempotent response. Replaying records involves no business logic.

**The rules do not depend on the policy.** The engine applies a policy's dispatches and
routes only if they are allowed: a courier on shift with room for the order, exactly the
stops the held orders need, pickups before drop-offs, one route per courier and response,
and the same next stop for a courier on its way. It also gives any order past `promised_by`
to a courier on shift that holds nothing before a response leaves.

**Traffic.** The rate of a trip is that of the moment the courier leaves; a promise uses the
rate at `ready_at`. Long tables are expanded into a flat one, so a lookup costs the same
however finely the day is divided.

**Late reports.** A report is stale only if it goes back behind the courier's previous
accepted report or, for a pickup, behind the order's dispatch. It takes effect at its own
`at` without lowering the highest accepted one. Whatever its response dispatches happens at
the highest accepted `at`, so the shift of a dispatched courier, and the rule about idle
couriers, are judged at that time; the courier leaves its stop then.

**Estimates** are not stored: an `eta` is worked out when an order is read, from the
courier's route, the time it set out and the traffic table.

**Durability.** A response is sent only after the journal is synced up to the state the
response reflects, reads and refusals included. Concurrent requests share one `fdatasync`
(group commit). The journal file is preallocated in zero-filled chunks, which keeps syncs
short. Reset and import write a new journal and rename it over the old one. A torn write at
the end of the log is cut off on start. If the disk fails, the process stops rather than
answer without durability.

**Reading the past.** Every order keeps the times of its dispatch, pickup and delivery, so an
order or the summary `as_of` a time follows from the current state. The ledger stays in the
order the deliveries were reported.

**Export** is a JSON envelope around the compressed state, with a SHA-256 digest. The state
is one opaque string, so a client may re-serialise the document; anything else that differs
from what a service produced is refused. Exports in flight together share one encoding, since
a hundred requests for the same state need it only once. Version 4 is this service's. Versions 2 and 3, the
documents of stages 1 and 2, are converted on import: a stage 1 courier gets capacity 1 and
its order becomes its route; every courier's last report is the latest pickup or delivery on
record for it; stored responses are kept byte for byte.

**Exact storage.** An `Idempotency-Key` is a raw header value that need not be UTF-8, so it
is stored as bytes. Strings in request bodies must be Unicode text: invalid UTF-8, or an
escape for half of a surrogate pair, makes the body malformed (`422`). An optional field
(`traffic`, `shift`, `capacity`, `scheduled_for`) is either left out or has its type: `null`
is malformed.

**Dispatch policy.** Each courier has a plan of stops: those of its route, interleaved with
the pickups and drop-offs of orders not yet dispatched to it. A plan scores the value its
orders will earn minus the price of the courier time it uses.

- A new order's two stops go where a plan's score rises most. It is refused if even there it
  adds less than 45% of its price, or, while courier time is scarce, does not pay for the
  time it takes.
- While demand fits the couriers on duty courier time has only a token price, which chooses
  between places that earn the same. Under load its price is the earnings per second of the
  last recent order that still fits when the best paying work is taken first, allowing for
  the time orders save by sharing trips, and scaled down while many couriers have room.
- Undispatched orders move between plans, and a courier's stops are re-sequenced, when that
  raises the total.
- An order is dispatched when its courier is about to leave for its pickup. Under load an
  empty courier waits until it must leave.
- Nobody sets out for a scheduled order until about seven minutes before it must; the wait
  before that costs nothing, so other work fills it. Orders wanted far apart in time do not
  compete for room in a plan, and time for a distant one is charged at half price.
- A courier is planned for only as far as it can be given orders: in the last 90 seconds of
  its shift it receives what its plan holds, including pickups it will set out for up to 30
  minutes after the end, since a courier finishes its route.
- From the reports it accepts, the policy learns how long couriers usually wait for their
  reports to get through, and assumes that wait after every stop it plans.

The work per request is bounded by counting evaluated stops, not by a timer, so decisions
are reproducible after a restart or an import. The bounds also set how long a request holds
the engine, so 50 queued ticks stay inside the one-second limit.

## Tests and tools

All Go commands run in the Go image, from this directory:

```sh
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go test ./...
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25 go test -race -short ./internal/api ./internal/journal ./internal/engine ./internal/sim
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -suite conditions -seeds 5
```

`-suite` is `plain` or `holdout` (days without traffic, shifts, scheduled orders or late
reports) or `conditions` or `unseen` (days with them).

Load test against a running container (it resets the service):

```sh
docker run --rm --network host -v "$PWD":/src:ro -w /src golang:1.25-alpine \
  go run ./cmd/loadtest -url http://localhost:8080 -scenario full-local \
  -traffic secondly -shifts mixed -scheduled 0.3 -late 0.2
```

`-capacity 4` gives every courier that capacity, `-storm 300` adds ticks in flight together.
For the durability check add `-crash`, and while it runs execute
`docker kill dispatch && docker start dispatch`. The tool waits for the service, repeats
every acknowledged request, and fails if any answer differs or any acknowledged state is
missing.

Upgrade check, with stage 1, stage 2 and two stage 3 containers on ports 8001 to 8004, the
third named `s3` (it resets and overwrites all of them). It needs a Go toolchain where
`docker` is available, for the restart command:

```sh
CGO_ENABLED=0 go build -o upgradecheck ./cmd/upgradecheck
./upgradecheck -path 1-2-3 -stage1 http://localhost:8001 -stage2 http://localhost:8002 \
  -new http://localhost:8003 -second http://localhost:8004 \
  -restart 'docker kill s3 && docker start s3'
```

`-path` may also be `1-3` or `2-3`.

Console checks in a real browser, with Python, Playwright and Chromium (they reset the
service):

```sh
python3 tests/console/check_console.py --url http://localhost:8080 --shots /tmp/console-shots
```
