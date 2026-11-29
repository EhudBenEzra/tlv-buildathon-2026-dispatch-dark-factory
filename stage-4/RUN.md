# Dispatch, stage 4

## Build and run

From this directory:

```sh
docker build -t dispatch-stage-4 . && docker run --rm -e PORT=8080 -p 8080:8080 dispatch-stage-4
```

`GET http://localhost:8080/health` answers `200` once the service is ready (about a second).
The service listens on `PORT` (default `8080`). It needs no network access at run time and no
configuration. Load a world with `POST /_test/reset` before calling anything else. The
operations console is at `http://localhost:8080/console`.

To keep the container for restarts, name it instead of removing it on exit:

```sh
docker run -d --name dispatch -e PORT=8080 -p 8080:8080 dispatch-stage-4
docker kill dispatch && docker start dispatch   # state survives
```

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | listening port |
| `DATA_DIR` | `/data` | where the journal lives (declared as a volume) |

To upgrade from stage 1, 2 or 3, export from the old service and import into this one:

```sh
curl -s http://old:8080/_test/export | curl -s -X POST --data-binary @- http://new:8080/_test/import
```

## Layout

| Path | Contents |
|---|---|
| `cmd/dispatch` | the server |
| `internal/api` | routing, headers, strict body validation |
| `internal/engine` | state, check order, orders, cancellations, reports, undo, routes, shifts, shared pay, estimates, reads of the past, idempotency, export, import and the upgrades |
| `internal/journal` | the durable log: group commit, atomic replacement, recovery |
| `internal/planner` | the dispatch policy |
| `internal/console` | the operations console: one page, its style and its script |
| `internal/model` | domain types, route validity, traffic, money arithmetic |
| `internal/sim` | day simulator, the starting policy of the specification, rule checks |
| `cmd/daysim` | compares the planner with the starting policy |
| `cmd/loadtest` | load, latency and kill-recovery checks against a running server |
| `cmd/upgradecheck` | end-to-end upgrade checks against running servers of all four stages |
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

**Cancellations, offline couriers, undo.** An order a courier gives back (it went offline, or
took back a report) returns to `placed` and keeps the span for which the courier had it. A
courier keeps what its last report of a stop changed: where it was, the pay it added and to
whom, the place a delivered order held among the others and how many orders it held before
the response dispatched more. An undo restores exactly that, so it needs no replay of the
day. `offline` and `undo` are never late, and count as the courier's previous report for the
late-report rule.

**Two restaurants** add a third stop. The order is on board, and past cancelling or being
given back, from its first pickup, and `picked_up` once both are made. The restaurants' 70%
is split between them, the first receiving the odd agora.

**Estimates** are not stored: an `eta` is worked out when an order is read, from the
courier's route, the time it set out and the traffic table.

**Durability.** A response is sent only after the journal is synced up to the state the
response reflects, reads and refusals included. Concurrent requests share one `fdatasync`
(group commit). The journal file is preallocated in zero-filled chunks, which keeps syncs
short. Reset and import write a new journal and rename it over the old one. A torn write at
the end of the log is cut off on start. If the disk fails, the process stops rather than
answer without durability.

**Reading the past.** Every order keeps the times of its dispatch, pickups, delivery and
cancellation, and the spans for which couriers it no longer belongs to had it, so an order or
the summary `as_of` a time follows from the current state. A report that was taken back
leaves no trace in the past. The ledger stays in the order the deliveries were reported.

**Export** is a JSON envelope around the compressed state, with a SHA-256 digest. The state
is one opaque string, so a client may re-serialise the document; anything else that differs
from what a service produced is refused. Exports in flight together share one encoding, since
a hundred requests for the same state need it only once. Version 5 is this service's. Versions 2, 3 and 4, the
documents of stages 1 to 3, are converted on import: a stage 1 courier gets capacity 1 and
its order becomes its route; stored responses are kept byte for byte, and what each courier's
last report changed is worked out from them, so that it can be taken back.

One thing no earlier document holds is where a courier set out from for the first stop it
ever reported: an earlier service kept only each courier's present location. If that first
report is taken back after an upgrade, the courier is placed as far from the restaurant as it
could travel in the time the leg took (exactly the right distance unless it had waited for
the food, though not necessarily in the right direction). Every later report is undone
exactly.

**Exact storage.** An `Idempotency-Key` is a raw header value that need not be UTF-8, so it
is stored as bytes. Strings in request bodies must be Unicode text: invalid UTF-8, or an
escape for half of a surrogate pair, makes the body malformed (`422`). An optional field
(`traffic`, `shift`, `capacity`, `scheduled_for`, `second_restaurant_id`) is either left out
or has its type: `null` is malformed.

**Dispatch policy.** Each courier has a plan of stops: those of its route, interleaved with
the pickups and drop-offs of orders not yet dispatched to it. The two pickups of an order may
stand up to four stops apart, in either order. A plan scores the value its
orders will earn minus the price of the courier time it uses.

- A new order's stops go where a plan's score rises most. It is refused if even there it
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
- Once customers have cancelled (at least one order in a hundred offered), an order left
  waiting may be lost that way, so a courier that is carrying, or about to, is dispatched the
  planned orders it has room for that are ready within half an hour. On days without
  cancellations nothing changes.
- Orders given back by a courier are planned afresh at once, and no plan counts on a courier
  that is offline.

The work per request is bounded by counting evaluated stops, not by a timer, so decisions
are reproducible after a restart or an import. The bounds also set how long a request holds
the engine, so 50 queued ticks stay inside the one-second limit.

## Tests and tools

All Go commands run in the Go image, from this directory:

```sh
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go test ./...
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25 go test -race -short ./internal/api ./internal/journal ./internal/engine ./internal/sim
docker run --rm -v "$PWD":/src:ro -w /src golang:1.25-alpine go run ./cmd/daysim -suite disruptions -seeds 5
```

`-suite` is `disruptions` or `disruptions-unseen` (days with cancellations, offline couriers,
undone reports and two-restaurant orders), `conditions` or `unseen` (traffic, shifts,
scheduled orders, late reports), or `plain` or `holdout` (days with none of these). The tests
of `internal/sim` play both of the first two kinds, scaled down, under both policies, check
every response against the rules and every estimate against the courier apps, and read the
past of each day back against the apps' own record.

Load test against a running container (it resets the service):

```sh
docker run --rm --network host -v "$PWD":/src:ro -w /src golang:1.25-alpine \
  go run ./cmd/loadtest -url http://localhost:8080 -scenario all-four-full \
  -traffic secondly -exports 2
```

`-capacity 4` gives every courier that capacity, `-storm 300` adds ticks in flight together,
`-two`, `-cancels`, `-offline` and `-undo` set the shares of the stage 4 events.
For the durability check add `-crash`, and while it runs execute
`docker kill dispatch && docker start dispatch`. The tool waits for the service, repeats
every acknowledged request, and fails if any answer differs or any acknowledged state is
missing.

Upgrade check, with stage 1, 2 and 3 containers and two stage 4 containers on ports 8001 to
8005, the fourth named `s4` (it resets and overwrites all of them). It needs a Go toolchain
where `docker` is available, for the restart command:

```sh
CGO_ENABLED=0 go build -o upgradecheck ./cmd/upgradecheck
./upgradecheck -path 1-2-3-4 -stage1 http://localhost:8001 -stage2 http://localhost:8002 \
  -stage3 http://localhost:8003 -new http://localhost:8004 -second http://localhost:8005 \
  -restart 'docker kill s4 && docker start s4'
```

`-path` may be any ascending run of stages that ends in 4, such as `3-4`, `1-4` or `2-4`.

Console checks in a real browser, with Python, Playwright and Chromium (they reset the
service):

```sh
python3 tests/console/check_console.py --url http://localhost:8080 --shots /tmp/console-shots
```
