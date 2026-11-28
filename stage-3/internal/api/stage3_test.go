package api_test

import (
	"fmt"
	"strings"
	"testing"
)

// kitchen is a world in which every choice is forced: one restaurant and the
// couriers a test adds to it.
func kitchen(traffic string, couriers ...string) string {
	if traffic != "" {
		traffic = `"traffic":` + traffic + `,`
	}
	return `{` + traffic + `"restaurants":[{"restaurant_id":"r1","location":{"x":10,"y":10},"prep_seconds":600}],
	 "couriers":[` + strings.Join(couriers, ",") + `],
	 "customers":[{"customer_id":"u1","token":"tu1"}],"ops_token":"ops"}`
}

// rider is a courier ten blocks from the restaurant, with extra fields.
func rider(id string, extra ...string) string {
	return `{"courier_id":"` + id + `","location":{"x":10,"y":0},"token":"t` + id + `"` + strings.Join(extra, "") + `}`
}

func shift(start, end int) string {
	return fmt.Sprintf(`,"shift":{"start":%d,"end":%d}`, start, end)
}

// meal is an order for a customer ten blocks from the restaurant.
func meal(at int64, extra ...string) string {
	return fmt.Sprintf(`{"restaurant_id":"r1","dropoff":{"x":10,"y":20},"price":8000,"at":%d%s}`, at, strings.Join(extra, ""))
}

func wanted(t int64) string { return fmt.Sprintf(`,"scheduled_for":%d`, t) }

// slowThenFast is 20 s a block, 40 from 1000 and 10 from 2000.
const slowThenFast = `[{"from":0,"seconds_per_block":20},{"from":1000,"seconds_per_block":40},{"from":2000,"seconds_per_block":10}]`

func (s *service) order(at int64, extra ...string) map[string]any {
	s.t.Helper()
	r := s.post("/orders", "tu1", meal(at, extra...))
	expect(s.t, r, 201, "")
	return r.body["order"].(map[string]any)
}

func (s *service) look(order any) map[string]any {
	s.t.Helper()
	r := s.get(fmt.Sprintf("/orders/%s", order), "ops")
	expect(s.t, r, 200, "")
	return r.body
}

func (s *service) tick(at int64) []any {
	s.t.Helper()
	r := s.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, at))
	expect(s.t, r, 200, "")
	return r.body["dispatches"].([]any)
}

func (s *service) tell(courier, event string, order any, at int64) reply {
	s.t.Helper()
	return s.post("/couriers/"+courier+"/reports", "t"+courier,
		fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, order, at))
}

func TestTrafficValidation(t *testing.T) {
	s := newService(t)
	s.reset(world)
	s.placed(5)
	before := s.snapshotReads()
	for _, bad := range []string{
		`null`, `{}`, `[]`, `"20"`, `[null]`, `[[0,20]]`,
		`[{"from":1,"seconds_per_block":20}]`,
		`[{"from":0}]`, `[{"seconds_per_block":20}]`,
		`[{"from":0,"seconds_per_block":4}]`, `[{"from":0,"seconds_per_block":121}]`,
		`[{"from":0,"seconds_per_block":20.0}]`, `[{"from":0,"seconds_per_block":"20"}]`,
		`[{"from":0.0,"seconds_per_block":20}]`, `[{"from":-0.5,"seconds_per_block":20}]`,
		`[{"from":0,"seconds_per_block":20,"to":5}]`,
		`[{"from":0,"seconds_per_block":20},{"from":0,"seconds_per_block":30}]`,
		`[{"from":0,"seconds_per_block":20},{"from":10,"seconds_per_block":30},{"from":10,"seconds_per_block":30}]`,
		`[{"from":0,"seconds_per_block":20},{"from":10,"seconds_per_block":30},{"from":9,"seconds_per_block":30}]`,
		`[{"from":0,"seconds_per_block":20},{"from":-1,"seconds_per_block":30}]`,
		`[{"from":0,"seconds_per_block":20},{"from":9007199254740992,"seconds_per_block":30}]`,
	} {
		expect(t, s.do("POST", "/_test/reset", "", "", kitchen(bad, rider("c1"))), 422, "validation_failed")
		if got := s.snapshotReads(); got != before {
			t.Fatalf("%s changed the state", bad)
		}
	}
	for _, good := range []string{
		`[{"from":0,"seconds_per_block":5}]`, `[{"seconds_per_block":120,"from":0}]`, slowThenFast,
		`[{"from":0,"seconds_per_block":20},{"from":9007199254740991,"seconds_per_block":30}]`,
	} {
		s.reset(kitchen(good, rider("c1")))
	}
}

func TestShiftValidationAndRecord(t *testing.T) {
	s := newService(t)
	for _, bad := range []string{
		`null`, `{}`, `[0,5]`, `{"start":0}`, `{"end":5}`, `{"start":5,"end":5}`, `{"start":6,"end":5}`,
		`{"start":-1,"end":5}`, `{"start":0,"end":5.0}`, `{"start":"0","end":5}`, `{"start":0,"end":5,"break":1}`,
		`{"start":0,"end":9007199254740992}`,
	} {
		expect(t, s.do("POST", "/_test/reset", "", "", kitchen("", rider("c1", `,"shift":`+bad))), 422, "validation_failed")
	}
	s.reset(kitchen("", rider("c1", shift(3600, 28800)), rider("c2", `,"capacity":2`), rider("c3", shift(0, 1), `,"capacity":4`)))
	for id, want := range map[string]string{
		"c1": `"shift":{"start":3600,"end":28800}`, "c2": `"shift":null`, "c3": `"shift":{"start":0,"end":1}`,
	} {
		if r := s.get("/couriers/"+id, "ops"); !strings.Contains(r.raw, want) {
			t.Fatal(r.raw)
		}
	}
}

func TestTravelFollowsTheTraffic(t *testing.T) {
	s := newService(t)
	s.reset(kitchen(slowThenFast, rider("c1")))
	// Ready at 700, when a block takes 20 s.
	first := s.order(100)
	if num(first["ready_at"]) != 700 || num(first["promised_by"]) != 700+200+900 {
		t.Fatal(first)
	}
	// Dispatched at once: the courier leaves at 100, arrives at 300, waits until
	// 700 and is at the door at 900.
	if first["status"] != "dispatched" || num(first["eta"]) != 900 || first["scheduled_for"] != nil {
		t.Fatal(first)
	}
	// The rate at ready_at counts for the promise: 40 at 1000 and 10 at 2000.
	for ready, rate := range map[int64]int64{999: 20, 1000: 40, 1999: 40, 2000: 10} {
		o := s.order(100, wanted(ready))
		if num(o["ready_at"]) != ready || num(o["scheduled_for"]) != ready || num(o["promised_by"]) != ready+10*rate+900 {
			t.Fatalf("%d: %v", ready, o)
		}
	}
}

func TestScheduledOrderValidation(t *testing.T) {
	s := newService(t)
	s.reset(kitchen("", rider("c1")))
	for _, bad := range []string{`699`, `0`, `-1`, `700.0`, `"700"`, `null`, `true`, `[700]`, `9007199254740992`} {
		expect(t, s.do("POST", "/orders", "tu1", "k", meal(100, `,"scheduled_for":`+bad)), 422, "validation_failed")
	}
	// It is part of the body, which is checked before the key and the time.
	s.tick(200)
	expect(t, s.do("POST", "/orders", "tu1", "k", meal(100, wanted(699))), 422, "validation_failed")
	expect(t, s.do("POST", "/orders", "tu1", "k", meal(100, wanted(700))), 409, "stale_time")
	expect(t, s.do("POST", "/orders", "tu1", "k", meal(100, wanted(699))), 422, "validation_failed")
	expect(t, s.do("POST", "/orders", "tu1", "k", meal(100)), 409, "idempotency_key_reuse")
	first := s.do("POST", "/orders", "tu1", "j", meal(200, wanted(5000)))
	expect(t, first, 201, "")
	o := first.body["order"].(map[string]any)
	// Wanted far ahead: nobody sets out yet, and there is no estimate.
	if o["status"] != "placed" || o["eta"] != nil || num(o["scheduled_for"]) != 5000 {
		t.Fatal(o)
	}
	if r := s.do("POST", "/orders", "tu1", "j", meal(200, wanted(5000))); r.raw != first.raw {
		t.Fatal(r.raw)
	}
	expect(t, s.do("POST", "/orders", "tu1", "j", meal(200, wanted(5001))), 409, "idempotency_key_reuse")
	expect(t, s.do("POST", "/orders", "tu1", "j", meal(200)), 409, "idempotency_key_reuse")
	// It is dispatched in good time, and delivered as wanted.
	var dispatched int64 = -1
	for at := int64(260); at <= 5000 && dispatched < 0; at += 60 {
		if len(s.tick(at)) > 0 {
			dispatched = at
		}
	}
	if dispatched < 2000 || dispatched > 4800 {
		t.Fatalf("dispatched at %d", dispatched)
	}
	if got := s.look(o["order_id"]); num(got["eta"]) != 5200 {
		t.Fatal(got)
	}
}

func TestShiftsLimitDispatches(t *testing.T) {
	s := newService(t)
	s.reset(kitchen("", rider("c1", shift(1000, 2000))))
	// Accepted before the shift, dispatched only once it has begun.
	o := s.order(100)
	if o["status"] != "placed" || o["eta"] != nil {
		t.Fatal(o)
	}
	if d := s.tick(999); len(d) != 0 {
		t.Fatal(d)
	}
	if d := s.tick(1000); len(d) != 1 {
		t.Fatal(d)
	}
	// It left at 1000, arrives at 1200 and is at the door at 1400.
	id := o["order_id"]
	if got := s.look(id); num(got["dispatched_at"]) != 1000 || num(got["eta"]) != 1400 {
		t.Fatal(got)
	}
	// The courier keeps the order when the shift ends and finishes its route.
	s.tick(2500)
	if got := s.look(id); num(got["eta"]) != 2500+200 {
		t.Fatal("a stop not reported is made no earlier than now", got)
	}
	// Nothing more is given to it, however long an order waits.
	r := s.post("/orders", "tu1", meal(2600))
	expect(t, r, 409, "no_capacity")
	expect(t, s.tell("c1", "picked_up", id, 2600), 200, "")
	after := s.tell("c1", "delivered", id, 2800)
	expect(t, after, 200, "")
	if len(after.body["dispatches"].([]any)) != 0 {
		t.Fatal(after.raw)
	}
}

func TestOverdueOrdersGoToCouriersOnShift(t *testing.T) {
	s := newService(t)
	s.reset(kitchen("", rider("c1", shift(0, 650)), rider("c2", shift(5000, 9000))))
	var ids []any
	for range 3 {
		if r := s.post("/orders", "tu1", meal(0)); r.status == 201 {
			ids = append(ids, r.body["order"].(map[string]any)["order_id"])
		}
	}
	if len(ids) < 2 {
		t.Fatal("expected two accepted orders", ids)
	}
	// Past promised_by (1800) with nobody on shift, nothing happens.
	if d := s.tick(3000); len(d) != 0 {
		t.Fatal(d)
	}
	waiting := s.get("/orders?status=placed", "ops").body["orders"].([]any)
	if len(waiting) == 0 {
		t.Fatal("an order should be waiting")
	}
	// The next courier on shift takes one at once.
	d := s.tick(5000)
	if len(d) != 1 || d[0].(map[string]any)["courier_id"] != "c2" {
		t.Fatal(d)
	}
}

func TestLateReports(t *testing.T) {
	s := newService(t)
	s.reset(kitchen("", rider("c1", `,"capacity":2`)))
	first := s.order(100)["order_id"]
	s.tick(3000)
	// Undelivered past promised_by + 1800 once the time is 3601: counted as lost.
	s.tick(3700)
	if r := s.get("/summary", "ops"); num(r.body["value"]) != -4000 {
		t.Fatal(r.raw)
	}
	// Older than the dispatch: stale. Not ready: refused as ever. Both leave the time.
	expect(t, s.tell("c1", "picked_up", first, 99), 409, "stale_time")
	expect(t, s.tell("c1", "picked_up", first, 699), 409, "not_ready")
	// The dispatch check comes before the state checks, for any order named.
	expect(t, s.tell("c1", "picked_up", "o999999999", 0), 409, "wrong_order")
	expect(t, s.tell("c1", "delivered", first, 0), 409, "wrong_state")
	pickup := s.tell("c1", "picked_up", first, 800)
	expect(t, pickup, 200, "")
	if got := s.look(first); num(got["picked_up_at"]) != 800 || num(got["eta"]) != 3700+200 {
		t.Fatalf("the courier leaves its stop at the highest accepted time: %v", got)
	}
	if r := s.get("/summary", "ops"); num(r.body["at"]) != 3700 {
		t.Fatal("a late report lowered the time", r.raw)
	}
	// Nothing may go back behind the courier's previous report.
	expect(t, s.tell("c1", "delivered", first, 799), 409, "stale_time")
	expect(t, s.tell("c1", "picked_up", first, 799), 409, "stale_time")
	expect(t, s.tell("c1", "picked_up", first, 800), 409, "wrong_state")
	// Ticks and orders may not go back at all.
	expect(t, s.post("/ticks", "ops", `{"at":3699}`), 409, "stale_time")
	expect(t, s.post("/orders", "tu1", meal(3699)), 409, "stale_time")
	// Delivered in time after all: the value follows delivered_at.
	expect(t, s.tell("c1", "delivered", first, 1000), 200, "")
	summary := s.get("/summary", "ops")
	if num(summary.body["value"]) != 8000 || num(summary.body["at"]) != 3700 || num(summary.body["delivered"]) != 1 {
		t.Fatal(summary.raw)
	}
	if got := s.look(first); num(got["delivered_at"]) != 1000 || got["eta"] != nil {
		t.Fatal(got)
	}
	// The past shows the stops where they happened.
	for asOf, want := range map[int]string{799: "dispatched", 800: "picked_up", 999: "picked_up", 1000: "delivered", 3700: "delivered"} {
		r := s.get(fmt.Sprintf("/orders/%s?as_of=%d", first, asOf), "ops")
		if r.body["status"] != want || r.body["eta"] != nil {
			t.Fatal(asOf, r.raw)
		}
		past := s.get(fmt.Sprintf("/summary?as_of=%d", asOf), "ops")
		delivered := int64(0)
		if asOf >= 1000 {
			delivered = 1
		}
		if num(past.body["delivered"]) != delivered || num(past.body["value"]) != delivered*8000 {
			t.Fatal(asOf, past.raw)
		}
	}
}

// The ledger keeps the order of acceptance, and the past is right even though
// that is not the order of delivery.
func TestLateDeliveriesAndTheLedger(t *testing.T) {
	s := newService(t)
	s.reset(kitchen("", rider("c1"), rider("c2")))
	// A drop-off so far away that one courier cannot serve two such orders.
	far := strings.Replace(meal(0), `"y":20`, `"y":110`, 1)
	ids := map[string]any{}
	for range 2 {
		r := s.post("/orders", "tu1", far)
		expect(t, r, 201, "")
		o := r.body["order"].(map[string]any)
		if id, ok := o["courier_id"].(string); ok {
			ids[id] = o["order_id"]
		}
	}
	if len(ids) != 2 {
		t.Fatal("both couriers should have an order", ids)
	}
	s.tick(2000)
	for _, c := range []string{"c1", "c2"} {
		expect(t, s.tell(c, "picked_up", ids[c], 700), 200, "")
	}
	// c1 delivered later than c2, but its report arrives first.
	expect(t, s.tell("c1", "delivered", ids["c1"], 1900), 200, "")
	expect(t, s.tell("c2", "delivered", ids["c2"], 900), 200, "")
	entries := s.get("/ledger", "ops").body["entries"].([]any)
	if len(entries) != 2 || entries[0].(map[string]any)["order_id"] != ids["c1"] {
		t.Fatal(entries)
	}
	for asOf, want := range map[int]int64{899: 0, 900: 1, 1899: 1, 1900: 2} {
		r := s.get(fmt.Sprintf("/summary?as_of=%d", asOf), "ops")
		if num(r.body["delivered"]) != want {
			t.Fatal(asOf, r.raw)
		}
	}
}

// Dispatches in the response to a late report are made at the highest accepted
// at, and the shift is judged at that time.
func TestDispatchesOfALateReport(t *testing.T) {
	for _, tc := range []struct {
		end    int
		dealt  bool
		reason string
	}{{9000, true, "still on shift"}, {1500, false, "shift over by the time of the dispatch"}} {
		s := newService(t)
		s.reset(kitchen("", rider("c1", shift(0, tc.end))))
		first := s.order(0)["order_id"]
		second := s.order(0)["order_id"]
		expect(t, s.tell("c1", "picked_up", first, 700), 200, "")
		s.tick(2000)
		r := s.tell("c1", "delivered", first, 900)
		expect(t, r, 200, "")
		dispatches := r.body["dispatches"].([]any)
		if (len(dispatches) == 1) != tc.dealt {
			t.Fatalf("%s: %s", tc.reason, r.raw)
		}
		if got := s.look(second); tc.dealt && num(got["dispatched_at"]) != 2000 {
			t.Fatal(got)
		}
	}
}

func TestEstimatesAlongARoute(t *testing.T) {
	s := newService(t)
	s.reset(kitchen(slowThenFast, rider("c1", `,"capacity":2`)))
	first := s.order(0)
	second := s.order(0, wanted(1500))
	// Only the first is under way.
	if num(first["eta"]) != 800 || second["eta"] != nil {
		t.Fatal(first, second)
	}
	// At the pickup the second order's food is far from ready.
	expect(t, s.tell("c1", "picked_up", first["order_id"], 600), 200, "")
	expect(t, s.tell("c1", "delivered", first["order_id"], 800), 200, "")
	var dispatched int64
	for at := int64(800); at <= 1500; at += 60 {
		if len(s.tick(at)) > 0 {
			dispatched = at
			break
		}
	}
	if dispatched == 0 {
		t.Fatal("never dispatched")
	}
	got := s.look(second["order_id"])
	// Ten blocks to the restaurant at the rate of the departure, a wait until
	// 1500, then ten blocks at the 40 s in force then.
	if num(got["eta"]) != 1500+400 {
		t.Fatal(dispatched, got)
	}
	// All reads of the present agree, and none of the past estimates.
	for _, path := range []string{"/orders", "/orders?status=dispatched"} {
		found := false
		for _, o := range s.get(path, "ops").body["orders"].([]any) {
			if v := o.(map[string]any); v["order_id"] == second["order_id"] {
				found = num(v["eta"]) == num(got["eta"])
			}
		}
		if !found {
			t.Fatal(path)
		}
	}
	r := s.get(fmt.Sprintf("/orders/%s?as_of=%d", second["order_id"], dispatched), "tu1")
	if r.body["eta"] != nil || r.body["status"] != "dispatched" {
		t.Fatal(r.raw)
	}
}

func TestStage3StateSurvivesRestartAndImport(t *testing.T) {
	s := newService(t)
	s.reset(kitchen(slowThenFast, rider("c1", shift(0, 4000), `,"capacity":3`), rider("c2", shift(1200, 9000))))
	first := s.order(0)["order_id"]
	s.order(0, wanted(3000))
	s.order(50)
	s.tick(1300)
	expect(t, s.tell("c1", "picked_up", first, 700), 200, "")
	reads := s.snapshotReads()
	s.restart()
	if got := s.snapshotReads(); got != reads {
		t.Fatalf("after a restart:\n%s\nbefore:\n%s", got, reads)
	}
	other := s.importFrom()
	if got := other.snapshotReads(); got != reads {
		t.Fatalf("after an import:\n%s\nbefore:\n%s", got, reads)
	}
	// Both go on alike: the rules of stale reports, traffic and shifts are state.
	for _, at := range []int64{1400, 2100, 3900, 4100, 5000} {
		a := s.do("POST", "/ticks", "ops", fmt.Sprintf("a%d", at), fmt.Sprintf(`{"at":%d}`, at))
		b := other.do("POST", "/ticks", "ops", fmt.Sprintf("a%d", at), fmt.Sprintf(`{"at":%d}`, at))
		if a.raw != b.raw {
			t.Fatalf("tick %d: %s != %s", at, a.raw, b.raw)
		}
		next := meal(at, wanted(at+2000))
		if a, b := s.do("POST", "/orders", "tu1", fmt.Sprintf("b%d", at), next),
			other.do("POST", "/orders", "tu1", fmt.Sprintf("b%d", at), next); a.raw != b.raw {
			t.Fatalf("order at %d: %s != %s", at, a.raw, b.raw)
		}
	}
	expect(t, other.tell("c1", "delivered", first, 699), 409, "stale_time")
	if a, b := s.snapshotReads(), other.snapshotReads(); a != b {
		t.Fatalf("states diverge:\n%s\n%s", a, b)
	}
	other.restart()
	if a, b := s.snapshotReads(), other.snapshotReads(); a != b {
		t.Fatalf("states diverge after a restart:\n%s\n%s", a, b)
	}
}
