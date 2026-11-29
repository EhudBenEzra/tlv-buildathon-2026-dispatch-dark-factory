package api_test

import (
	"fmt"
	"strings"
	"testing"
)

func TestSecondRestaurantValidation(t *testing.T) {
	s := newService(t)
	s.reset(world)
	body := func(extra string) string {
		return `{"restaurant_id":"r1","dropoff":{"x":30,"y":18},"price":8400,"at":0` + extra + `}`
	}
	for _, bad := range []string{`"r1"`, `"r9"`, `""`, `null`, `1`, `["r2"]`, `true`} {
		expect(t, s.post("/orders", "tu1", body(`,"second_restaurant_id":`+bad)), 422, "validation_failed")
	}
	expect(t, s.post("/orders", "tu1", body(`,"second_restaurant_ids":"r2"`)), 422, "validation_failed")
	// r2 is far: the order is refused or accepted, never invalid.
	if r := s.post("/orders", "tu1", body(`,"second_restaurant_id":"r2"`)); r.status != 201 && r.status != 409 {
		t.Fatal(r.raw)
	}
	near := strings.Replace(world, `"location":{"x":200,"y":200},"prep_seconds":0`,
		`"location":{"x":14,"y":12},"prep_seconds":900`, 1)
	s.reset(near)
	r := s.post("/orders", "tu1", body(`,"second_restaurant_id":"r2"`))
	expect(t, r, 201, "")
	o := r.body["order"].(map[string]any)
	// ready = max(600, 900); r1 to r2 is 4 blocks, r2 to the customer 22.
	if o["second_restaurant_id"] != "r2" || num(o["ready_at"]) != 600 || num(o["second_ready_at"]) != 900 ||
		num(o["promised_by"]) != 900+20*4+20*22+900 || o["second_picked_up_at"] != nil || o["cancelled_at"] != nil {
		t.Fatalf("%v", o)
	}
	// The earliest scheduled_for follows from the first restaurant alone, and a
	// scheduled order has both ready then.
	expect(t, s.post("/orders", "tu1", body(`,"second_restaurant_id":"r2","scheduled_for":599`)), 422, "validation_failed")
	r = s.post("/orders", "tu1", body(`,"second_restaurant_id":"r2","scheduled_for":600`))
	expect(t, r, 201, "")
	o = r.body["order"].(map[string]any)
	if num(o["ready_at"]) != 600 || num(o["second_ready_at"]) != 600 || num(o["promised_by"]) != 600+20*26+900 {
		t.Fatalf("%v", o)
	}
}

func TestStage4Bodies(t *testing.T) {
	s := newService(t)
	s.reset(world)
	o, dispatches := s.placed(0)
	id := o["order_id"].(string)
	courier := dispatches[0].(map[string]any)["courier_id"].(string)
	token := "t" + courier
	reports := "/couriers/" + courier + "/reports"
	for _, bad := range []string{
		`{"event":"offline","order_id":"` + id + `","at":10}`,
		`{"event":"offline","order_id":null,"at":10}`,
		`{"event":"offline","order_id":"","at":10}`,
		`{"event":"offline"}`,
		`{"event":"offline","at":-1}`,
		`{"event":"offline","at":10,"x":1}`,
		`{"event":"undo","at":10}`,
		`{"event":"undo","order_id":null,"at":10}`,
		`{"event":"undo","order_id":7,"at":10}`,
		`{"event":"second_picked_up","at":10}`,
		`{"event":"online","at":10}`,
		`{"at":10}`,
	} {
		expect(t, s.post(reports, token, bad), 422, "validation_failed")
	}
	cancel := "/orders/" + id + "/cancel"
	for _, bad := range []string{``, `{}`, `[]`, `{"at":-1}`, `{"at":"5"}`, `{"at":5.0}`, `{"at":null}`,
		`{"at":5,"reason":"x"}`, `{"at":5}{}`} {
		expect(t, s.post(cancel, "tu1", bad), 422, "validation_failed")
	}
	expect(t, s.do("POST", cancel, "tu1", "", `{"at":5}`), 422, "validation_failed")
	expect(t, s.do("POST", cancel, "tu1", strings.Repeat("k", 201), `{"at":5}`), 422, "validation_failed")
	expect(t, s.post(cancel, "", `{`), 401, "unauthenticated")
	expect(t, s.post(cancel, "ops", `{`), 403, "forbidden")
	expect(t, s.post(cancel, token, `{`), 403, "forbidden")
	expect(t, s.post(cancel, "tu2", `{`), 404, "not_found")
	expect(t, s.post("/orders/o9/cancel", "tu1", `{`), 404, "not_found")
	expect(t, s.post("/orders//cancel", "tu1", `{"at":5}`), 404, "not_found")
	if r := s.get(cancel, "tu1"); r.status != 404 && r.status != 405 {
		t.Fatal(r.status, r.raw)
	}
	// A report for another courier is forbidden before its body is read.
	other := map[string]string{"c1": "tc2", "c2": "tc1"}[courier]
	expect(t, s.post(reports, other, `{`), 403, "forbidden")
	// Dispatched: too late to cancel, and the refusal is repeated under its key.
	expect(t, s.do("POST", cancel, "tu1", "late", `{"at":5}`), 409, "too_late")
	expect(t, s.do("POST", cancel, "tu1", "late", `{"at":5}`), 409, "too_late")
	expect(t, s.do("POST", cancel, "tu1", "late", `{"at":6}`), 409, "idempotency_key_reuse")
	expect(t, s.do("POST", cancel, "tu1", "late", `{"at":-6}`), 422, "validation_failed")
	// Keys are the caller's, across paths.
	expect(t, s.do("POST", "/orders", "tu1", "late", order(5)), 409, "idempotency_key_reuse")

	// An offline report, repeated, gives its first answer; the order goes back.
	first := s.do("POST", reports, token, "off", `{"event":"offline","at":10}`)
	expect(t, first, 200, "")
	for _, field := range []string{"courier", "dispatches", "routes"} {
		if _, ok := first.body[field]; !ok {
			t.Fatalf("no %s: %s", field, first.raw)
		}
	}
	if c := first.body["courier"].(map[string]any); c["offline"] != true || c["status"] != "idle" {
		t.Fatal(first.raw)
	}
	if again := s.do("POST", reports, token, "off", `{"event":"offline","at":10}`); again.raw != first.raw {
		t.Fatal(again.raw)
	}
	expect(t, s.do("POST", reports, token, "off", `{"event":"offline","at":11}`), 409, "idempotency_key_reuse")
	expect(t, s.post(reports, token, `{"event":"offline","at":9}`), 409, "stale_time")
	expect(t, s.post(reports, token, `{"event":"offline","at":10}`), 409, "wrong_state")
	expect(t, s.post(reports, token, fmt.Sprintf(`{"event":"undo","order_id":%q,"at":10}`, id)), 409, "wrong_state")
	expect(t, s.post(reports, token, fmt.Sprintf(`{"event":"second_picked_up","order_id":%q,"at":10}`, id)), 409, "wrong_order")

	// All of it is kept across a restart.
	before := s.snapshotReads()
	s.restart()
	if s.snapshotReads() != before {
		t.Fatal("a restart changed the state")
	}
	if again := s.do("POST", reports, token, "off", `{"event":"offline","at":10}`); again.raw != first.raw {
		t.Fatal(again.raw)
	}
	for _, status := range []string{"cancelled", "placed"} {
		expect(t, s.get("/orders?status="+status, "ops"), 200, "")
	}
	expect(t, s.get("/orders?status=canceled", "ops"), 422, "validation_failed")
}

// A day with everything stage 4 adds reads the same after a restart and after a
// move by export and import, and the two go on alike.
func TestStage4StateSurvivesRestartAndImport(t *testing.T) {
	s := newService(t)
	near := strings.Replace(world, `"location":{"x":200,"y":200},"prep_seconds":0`,
		`"location":{"x":14,"y":12},"prep_seconds":300`, 1)
	near = strings.Replace(near, `"token":"tc1"`, `"token":"tc1","capacity":3`, 1)
	s.reset(near)
	two := `{"restaurant_id":"r1","second_restaurant_id":"r2","dropoff":{"x":30,"y":18},"price":9000,"at":%d}`
	place := func(body string) string {
		r := s.post("/orders", "tu1", body)
		expect(t, r, 201, "")
		return r.body["order"].(map[string]any)["order_id"].(string)
	}
	first := place(fmt.Sprintf(two, 0))
	place(order(0))
	waiting := place(`{"restaurant_id":"r1","dropoff":{"x":12,"y":12},"price":9000,"at":0,"scheduled_for":20000}`)
	expect(t, s.post("/orders/"+waiting+"/cancel", "tu1", `{"at":5}`), 200, "")
	// Whoever has the first order makes its first stop, takes that back, makes it
	// again; the other courier stops working.
	o := s.get("/orders/"+first, "ops").body
	courier, ok := o["courier_id"].(string)
	if !ok {
		t.Fatal("the first order was not dispatched", o)
	}
	reports, token := "/couriers/"+courier+"/reports", "t"+courier
	stop := s.get("/couriers/"+courier, "ops").body["route"].([]any)[0].(map[string]any)
	event := map[string]string{"pickup": "picked_up", "second_pickup": "second_picked_up"}[stop["action"].(string)]
	report := func(event string, at int) reply {
		return s.post(reports, token, fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, stop["order_id"], at))
	}
	expect(t, report(event, 700), 200, "")
	other := map[string]string{"c1": "c2", "c2": "c1"}[courier]
	expect(t, s.post("/couriers/"+other+"/reports", "t"+other, `{"event":"offline","at":710}`), 200, "")

	same := func(a, b *service) {
		t.Helper()
		for _, path := range []string{"/orders?limit=200", "/couriers", "/ledger", "/summary",
			"/summary?as_of=3", "/summary?as_of=705", "/orders/" + first + "?as_of=702", "/orders/" + waiting + "?as_of=4"} {
			if x, y := a.get(path, "ops").raw, b.get(path, "ops").raw; x != y {
				t.Fatalf("%s: %s != %s", path, x, y)
			}
		}
	}
	moved := s.importFrom()
	same(s, moved)
	s.restart()
	same(s, moved)
	moved.restart()
	same(s, moved)
	// The report made before the move can be taken back after it, with the same
	// effect.
	undo := fmt.Sprintf(`{"event":"undo","order_id":%q,"at":720}`, stop["order_id"])
	x, y := s.do("POST", reports, token, "u", undo), moved.do("POST", reports, token, "u", undo)
	expect(t, x, 200, "")
	if x.raw != y.raw {
		t.Fatalf("%s != %s", x.raw, y.raw)
	}
	same(s, moved)
	s.restart()
	same(s, moved)
	again := s.importFrom()
	same(s, again)
	for at := 780; at < 3000; at += 60 {
		body := fmt.Sprintf(`{"at":%d}`, at)
		key := fmt.Sprint("t", at)
		x, y := s.do("POST", "/ticks", "ops", key, body), again.do("POST", "/ticks", "ops", key, body)
		if x.raw != y.raw {
			t.Fatalf("%s != %s", x.raw, y.raw)
		}
	}
	same(s, again)
}
