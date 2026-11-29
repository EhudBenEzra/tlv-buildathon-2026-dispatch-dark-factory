package api_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestCapacityInReset(t *testing.T) {
	s := newService(t)
	with := func(capacity string) string {
		return strings.Replace(world, `"token":"tc1"`, `"token":"tc1","capacity":`+capacity, 1)
	}
	s.reset(world)
	for _, bad := range []string{`0`, `5`, `-1`, `"2"`, `2.0`, `1e0`, `null`, `true`, `[2]`} {
		expect(t, s.do("POST", "/_test/reset", "", "", with(bad)), 422, "validation_failed")
	}
	expect(t, s.do("POST", "/_test/reset", "", "", with(`2,"seats":2`)), 422, "validation_failed")
	for _, good := range []string{`1`, `4`} {
		s.reset(with(good))
		if r := s.get("/couriers/c1", "ops"); r.raw != `{"courier_id":"c1","status":"idle","location":{"x":10,"y":10},`+
			`"order_id":null,"delivered_count":0,"capacity":`+good+`,"order_ids":[],"route":[],"shift":null,"offline":false}` {
			t.Fatal(r.raw)
		}
		// A courier without a capacity has one.
		if r := s.get("/couriers/c2", "ops"); num(r.body["capacity"]) != 1 {
			t.Fatal(r.raw)
		}
	}
}

func TestListCouriers(t *testing.T) {
	s := newService(t)
	expect(t, s.get("/couriers", ""), 401, "unauthenticated")
	s.reset(world)
	expect(t, s.get("/couriers", "tu1"), 403, "forbidden")
	expect(t, s.get("/couriers", "tc1"), 403, "forbidden")
	s.placed(0)
	r := s.get("/couriers", "ops")
	expect(t, r, 200, "")
	list := r.body["couriers"].([]any)
	if len(r.body) != 1 || len(list) != 2 {
		t.Fatal(r.raw)
	}
	for i, id := range []string{"c1", "c2"} {
		listed := list[i].(map[string]any)
		single := s.get("/couriers/"+id, "ops").body
		if !reflect.DeepEqual(listed, single) || listed["courier_id"] != id || len(listed) != 10 {
			t.Fatalf("%v != %v", listed, single)
		}
	}
	s.reset(`{"restaurants":[],"couriers":[],"customers":[],"ops_token":"o"}`)
	if r := s.get("/couriers", "o"); r.raw != `{"couriers":[]}` {
		t.Fatal(r.raw)
	}
}

func TestResponsesCarryRoutes(t *testing.T) {
	s := newService(t)
	s.reset(world)
	r := s.post("/orders", "tu1", order(0))
	expect(t, r, 201, "")
	routes := r.body["routes"].([]any)
	dispatches := r.body["dispatches"].([]any)
	if len(dispatches) != 1 || len(routes) != 1 {
		t.Fatal(r.raw)
	}
	courier := dispatches[0].(map[string]any)["courier_id"].(string)
	id := dispatches[0].(map[string]any)["order_id"].(string)
	want := `"routes":[{"courier_id":"` + courier + `","stops":[{"order_id":"` + id + `","action":"pickup"},` +
		`{"order_id":"` + id + `","action":"dropoff"}]}]`
	if !strings.Contains(r.raw, want) {
		t.Fatal(r.raw)
	}
	tick := s.post("/ticks", "ops", `{"at":60}`)
	if tick.raw != `{"dispatches":[],"routes":[]}` {
		t.Fatal(tick.raw)
	}
	report := s.post("/couriers/"+courier+"/reports", "t"+courier, `{"event":"picked_up","order_id":"`+id+`","at":600}`)
	expect(t, report, 200, "")
	if len(report.body) != 3 || report.body["routes"] == nil || report.body["courier"] == nil {
		t.Fatal(report.raw)
	}
}

func TestReadingThePast(t *testing.T) {
	s := newService(t)
	s.reset(world)
	if r := s.get("/summary?as_of=0", "ops"); r.status != 200 {
		t.Fatal(r.raw)
	}
	expect(t, s.get("/summary?as_of=1", "ops"), 422, "validation_failed")

	o, d := s.placed(100)
	id := o["order_id"].(string)
	courier := d[0].(map[string]any)["courier_id"].(string)
	due := num(o["promised_by"])
	for _, step := range []string{
		fmt.Sprintf(`{"event":"picked_up","order_id":%q,"at":900}`, id),
		fmt.Sprintf(`{"event":"delivered","order_id":%q,"at":%d}`, id, due+900),
	} {
		expect(t, s.post("/couriers/"+courier+"/reports", "t"+courier, step), 200, "")
	}
	// A second order that is never delivered, placed later.
	second := s.post("/orders", "tu2", order(due+1000))
	expect(t, second, 201, "")
	other := second.body["order"].(map[string]any)["order_id"].(string)
	end := num(second.body["order"].(map[string]any)["promised_by"]) + 1801
	expect(t, s.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, end)), 200, "")

	view := func(asOf int64) map[string]any {
		t.Helper()
		r := s.get(fmt.Sprintf("/orders/%s?as_of=%d", id, asOf), "tu1")
		expect(t, r, 200, "")
		return r.body
	}
	expect(t, s.get("/orders/"+id+"?as_of=99", "tu1"), 404, "not_found")
	expect(t, s.get("/orders/"+id+"?as_of=99", "ops"), 404, "not_found")
	for _, tc := range []struct {
		asOf                         int64
		status                       string
		courier, dispatched, picked  bool
		delivered                    bool
		accepted, count, value, paid int64
	}{
		{100, "dispatched", true, true, false, false, 1, 0, 0, 0},
		{899, "dispatched", true, true, false, false, 1, 0, 0, 0},
		{900, "picked_up", true, true, true, false, 1, 0, 0, 0},
		{due + 899, "picked_up", true, true, true, false, 1, 0, 0, 0},
		{due + 900, "delivered", true, true, true, true, 1, 1, 4200, 8400},
		{due + 999, "delivered", true, true, true, true, 1, 1, 4200, 8400},
		{due + 1000, "delivered", true, true, true, true, 2, 1, 4200, 8400},
		{end, "delivered", true, true, true, true, 2, 1, 0, 8400},
	} {
		v := view(tc.asOf)
		if v["status"] != tc.status || (v["courier_id"] != nil) != tc.courier || (v["dispatched_at"] != nil) != tc.dispatched ||
			(v["picked_up_at"] != nil) != tc.picked || (v["delivered_at"] != nil) != tc.delivered || len(v) != 19 || v["eta"] != nil {
			t.Fatalf("as of %d: %v", tc.asOf, v)
		}
		r := s.get(fmt.Sprintf("/summary?as_of=%d", tc.asOf), "ops")
		expect(t, r, 200, "")
		total := num(r.body["restaurant_total"]) + num(r.body["courier_total"]) + num(r.body["platform_total"])
		if num(r.body["at"]) != tc.asOf || num(r.body["accepted"]) != tc.accepted || num(r.body["delivered"]) != tc.count ||
			num(r.body["value"]) != tc.value || total != tc.paid {
			t.Fatalf("as of %d: %s", tc.asOf, r.raw)
		}
	}
	// An undelivered order costs only once the time is past promised_by + 1800.
	late := s.get(fmt.Sprintf("/summary?as_of=%d", end-1), "ops")
	if num(late.body["value"]) != 4200 {
		t.Fatal(late.raw)
	}
	if got, plain := s.get(fmt.Sprintf("/summary?as_of=%d", end), "ops").raw, s.get("/summary", "ops").raw; got != plain {
		t.Fatalf("%s != %s", got, plain)
	}
	// The order is delivered, so the present has no estimate either.
	if got, plain := view(end), s.get("/orders/"+id, "tu1").body; !reflect.DeepEqual(got, plain) {
		t.Fatalf("%v != %v", got, plain)
	}

	for _, bad := range []string{"", "-1", "+1", "1.0", "x", "%201", fmt.Sprint(end + 1), "99999999999999999999", "1&as_of=1", "%zz"} {
		expect(t, s.get("/summary?as_of="+bad, "ops"), 422, "validation_failed")
		expect(t, s.get("/orders/"+id+"?as_of="+bad, "tu1"), 422, "validation_failed")
		// The token, the caller and the order id come first.
		expect(t, s.get("/orders/zzz?as_of="+bad, "tu1"), 404, "not_found")
		expect(t, s.get("/orders/"+other+"?as_of="+bad, "tu1"), 404, "not_found")
		expect(t, s.get("/orders/"+id+"?as_of="+bad, "tc1"), 403, "forbidden")
		expect(t, s.get("/summary?as_of="+bad, "tu1"), 403, "forbidden")
		expect(t, s.get("/summary?as_of="+bad, "nobody"), 401, "unauthenticated")
	}
	expect(t, s.get("/orders/"+id+"?as_of=0100", "tu1"), 200, "")
}

// A response is repeated byte for byte even though the day has moved on.
func TestRepeatKeepsRoutes(t *testing.T) {
	s := newService(t)
	s.reset(world)
	first := s.do("POST", "/orders", "tu1", "k", order(0))
	expect(t, first, 201, "")
	for i := range 5 {
		s.post("/orders", "tu1", order(int64(i)))
	}
	if r := s.do("POST", "/orders", "tu1", "k", order(0)); r.raw != first.raw {
		t.Fatal(r.raw)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(first.raw), &parsed); err != nil || parsed["routes"] == nil {
		t.Fatal(first.raw)
	}
}
