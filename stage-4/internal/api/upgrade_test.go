package api_test

// testdata holds documents exported in the middle of a day by the services of the
// earlier stages themselves, each with every response sent until then, what the
// reads showed along the way and, for stage 2, when the courier apps expect each
// order under way to arrive: a stage 1 day, a stage 2 day with couriers of every
// capacity, and a stage 2 day that had begun in stage 1. cmd/upgradecheck
// -fixture writes them from running containers.

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

type stage1History struct {
	Exchanges []struct {
		Path, Token, Body, Reply string
		Key                      []byte
		Status                   int
	}
	Moments []struct {
		At      int64
		Summary map[string]any
		Orders  []map[string]any
	}
	Orders, Ledger, Couriers []map[string]any
	Summary                  map[string]any
	ETA                      map[string]int64
}

// plain re-reads JSON with ordinary numbers, as the history was read.
func plain(t *testing.T, raw string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
	return v
}

func (s *service) checkUpgraded(h *stage1History, when string) {
	t := s.t
	t.Helper()
	for _, x := range h.Exchanges {
		r := s.do("POST", x.Path, x.Token, string(x.Key), x.Body)
		if r.status != x.Status || r.raw != x.Reply {
			t.Fatalf("%s: repeat of %s %s: %d %s, first %d %s", when, x.Path, x.Body, r.status, r.raw, x.Status, x.Reply)
		}
	}
	read := func(path string) map[string]any {
		t.Helper()
		r := s.get(path, "ops")
		expect(t, r, 200, "")
		return plain(t, r.raw)
	}
	same := func(what string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %s: got %v, want %v", when, what, got, want)
		}
	}
	list := func(path, field string) []map[string]any {
		t.Helper()
		var all []map[string]any
		for _, v := range read(path)[field].([]any) {
			all = append(all, v.(map[string]any))
		}
		return all
	}
	// added removes from a view the fields the earlier service did not have,
	// checking that each says that nothing of the kind has happened.
	added := func(got, old, defaults map[string]any) map[string]any {
		t.Helper()
		for field, want := range defaults {
			if _, had := old[field]; had {
				continue
			}
			if v, ok := got[field]; !ok || v != want {
				t.Fatalf("%s: %s of %v", when, field, got)
			}
			delete(got, field)
		}
		return got
	}
	orderDefaults := map[string]any{"scheduled_for": nil, "cancelled_at": nil, "second_restaurant_id": nil,
		"second_ready_at": nil, "second_picked_up_at": nil}
	// earlier does so for an order; only an order under way has an estimate, which
	// must be the courier apps' own where the history knows it.
	earlier := func(o, old map[string]any, live bool) map[string]any {
		t.Helper()
		underway := live && (o["status"] == "dispatched" || o["status"] == "picked_up")
		if v, ok := o["eta"]; !ok || (v != nil) != underway {
			t.Fatalf("%s: eta of %v", when, o)
		}
		if want, known := h.ETA[o["order_id"].(string)]; live && underway && h.ETA != nil &&
			(!known || o["eta"] != float64(want)) {
			t.Fatalf("%s: eta of %v, the courier apps expect %d", when, o, want)
		}
		if _, had := old["eta"]; !had {
			delete(o, "eta")
		}
		return added(o, old, orderDefaults)
	}
	if len(h.Orders) > 200 || len(h.Ledger) > 200 {
		t.Fatal("the fixture needs paging")
	}
	present := list("/orders?limit=200", "orders")
	same("order count", len(present), len(h.Orders))
	for i, o := range present {
		earlier(o, h.Orders[i], true)
	}
	same("orders", present, h.Orders)
	ledger := list("/ledger?limit=200", "entries")
	same("ledger count", len(ledger), len(h.Ledger))
	for i, e := range ledger {
		added(e, h.Ledger[i], map[string]any{"second_restaurant_id": nil, "second_restaurant": float64(0)})
	}
	same("ledger", ledger, h.Ledger)
	counted := map[string]any{"cancelled": float64(0)}
	same("summary", added(read("/summary"), h.Summary, counted), h.Summary)
	couriers := list("/couriers", "couriers")
	same("courier count", len(couriers), len(h.Couriers))
	for i, c := range couriers {
		old := h.Couriers[i]
		for k, v := range old {
			same("courier "+k, c[k], v)
		}
		if _, had := old["shift"]; !had {
			same("shift", c["shift"], nil)
		}
		same("offline", c["offline"], false)
		if _, later := old["capacity"]; later {
			continue
		}
		stop := func(action string) any { return map[string]any{"order_id": old["order_id"], "action": action} }
		ids, route := []any{}, []any{}
		switch old["status"] {
		case "to_pickup":
			ids, route = []any{old["order_id"]}, []any{stop("pickup"), stop("dropoff")}
		case "to_dropoff":
			ids, route = []any{old["order_id"]}, []any{stop("dropoff")}
		}
		same("capacity", c["capacity"], float64(1))
		same("order_ids", c["order_ids"], ids)
		same("route", c["route"], route)
	}
	for _, m := range h.Moments {
		same(fmt.Sprintf("summary as of %d", m.At),
			added(read(fmt.Sprintf("/summary?as_of=%d", m.At)), m.Summary, counted), m.Summary)
		for _, o := range m.Orders {
			past := earlier(read(fmt.Sprintf("/orders/%s?as_of=%d", o["order_id"], m.At)), o, false)
			same(fmt.Sprintf("order as of %d", m.At), past, o)
		}
	}
}

// loadFixture reads the document and the history of an earlier service.
func loadFixture(t *testing.T, name string) (string, *stage1History) {
	t.Helper()
	document, err := os.ReadFile("testdata/" + name + "-export.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/" + name + "-history.json")
	if err != nil {
		t.Fatal(err)
	}
	h := &stage1History{}
	if err := json.Unmarshal(data, h); err != nil {
		t.Fatal(err)
	}
	return string(document), h
}

func TestImportOfStage2Export(t *testing.T) {
	for _, name := range []string{"stage2", "stage2-mixed"} {
		t.Run(name, func(t *testing.T) {
			document, h := loadFixture(t, name)
			if len(h.Exchanges) == 0 || len(h.Moments) == 0 || len(h.Ledger) == 0 || len(h.ETA) == 0 {
				t.Fatal("the fixture does not cover a day in progress")
			}
			s := newService(t)
			if r := s.do("POST", "/_test/import", "", "", document); r.status != 204 {
				t.Fatalf("import: %d %s", r.status, r.raw)
			}
			s.checkUpgraded(h, "imported")
			s.restart()
			s.checkUpgraded(h, "after a restart")
			target := s.importFrom()
			target.checkUpgraded(h, "after a further export and import")
			target.restart()
			target.checkUpgraded(h, "after that and a restart")
			target.checkContinues(h)
		})
	}
}

// checkContinues has every courier under way report its next stop: first with an
// at before its last report of the earlier service, which is stale, then as late
// as can be: with the time of that last report or of the dispatch, which is
// accepted and changes the highest accepted at by nothing.
func (s *service) checkContinues(h *stage1History) {
	t := s.t
	t.Helper()
	tokens := map[string]string{}
	for _, x := range h.Exchanges {
		if id, ok := strings.CutPrefix(x.Path, "/couriers/"); ok {
			tokens[strings.TrimSuffix(id, "/reports")] = x.Token
		}
	}
	now := int64(h.Summary["at"].(float64))
	last := map[string]int64{}
	for _, o := range h.Orders {
		for _, field := range []string{"picked_up_at", "delivered_at"} {
			if at, ok := o[field].(float64); ok {
				id := o["courier_id"].(string)
				last[id] = max(last[id], int64(at))
			}
		}
	}
	refused, accepted := 0, 0
	for _, c := range h.Couriers {
		id := c["courier_id"].(string)
		route := c["route"].([]any)
		if len(route) == 0 || tokens[id] == "" {
			continue
		}
		stop := route[0].(map[string]any)
		order := plain(t, s.get("/orders/"+stop["order_id"].(string), "ops").raw)
		event, earliest := "delivered", last[id]
		if stop["action"] == "pickup" {
			event = "picked_up"
			earliest = max(earliest, int64(order["dispatched_at"].(float64)))
		}
		report := func(at int64) reply {
			return s.post("/couriers/"+id+"/reports", tokens[id],
				fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, order["order_id"], at))
		}
		if earliest > 0 {
			expect(t, report(earliest-1), 409, "stale_time")
			refused++
		}
		at := max(earliest, int64(order["ready_at"].(float64)))
		if at > now {
			continue
		}
		r := report(at)
		expect(t, r, 200, "")
		accepted++
		after := plain(t, s.get("/orders/"+order["order_id"].(string), "ops").raw)
		if after[event+"_at"] != float64(at) || plain(t, s.get("/summary", "ops").raw)["at"] != float64(now) {
			t.Fatalf("after a late report at %d: %v", at, after)
		}
	}
	if refused == 0 || accepted == 0 {
		t.Fatalf("%d reports refused, %d accepted", refused, accepted)
	}
}

func TestImportOfStage1Export(t *testing.T) {
	document, h := loadFixture(t, "stage1")
	busy := map[any]int{}
	for _, c := range h.Couriers {
		busy[c["status"]]++
	}
	if len(h.Exchanges) == 0 || len(h.Moments) == 0 || len(h.Ledger) == 0 || busy["to_pickup"] == 0 || busy["to_dropoff"] == 0 {
		t.Fatal("the fixture does not cover a day in progress")
	}

	s := newService(t)
	if r := s.do("POST", "/_test/import", "", "", document); r.status != 204 {
		t.Fatalf("import: %d %s", r.status, r.raw)
	}
	s.checkUpgraded(h, "imported")
	s.restart()
	s.checkUpgraded(h, "after a restart")
	target := s.importFrom()
	target.checkUpgraded(h, "after a further export and import")
	target.restart()
	target.checkUpgraded(h, "after that and a restart")

	// The day goes on: a courier on its way finishes with the pay of its one leg.
	for _, c := range h.Couriers {
		if c["status"] != "to_dropoff" {
			continue
		}
		id, order := c["courier_id"].(string), c["order_id"].(string)
		var token string
		for _, x := range h.Exchanges {
			if x.Path == "/couriers/"+id+"/reports" {
				token = x.Token
			}
		}
		now := int64(h.Summary["at"].(float64))
		r := target.post("/couriers/"+id+"/reports", token,
			fmt.Sprintf(`{"event":"delivered","order_id":%q,"at":%d}`, order, now+3000))
		expect(t, r, 200, "")
		entry := target.get("/ledger?limit=200", "ops").body["entries"].([]any)
		last := entry[len(entry)-1].(map[string]any)
		placed := plain(t, target.get("/orders/"+order, "ops").raw)
		from, to := c["location"].(map[string]any), placed["dropoff"].(map[string]any)
		blocks := abs(from["x"].(float64)-to["x"].(float64)) + abs(from["y"].(float64)-to["y"].(float64))
		price := int64(placed["price"].(float64))
		if want := min(600+10*int64(blocks), price-price*70/100); num(last["courier"]) != want || last["order_id"] != order {
			t.Fatalf("%v: the courier should get %d", last, want)
		}
		// And the past is still the past.
		past := target.get(fmt.Sprintf("/orders/%s?as_of=%d", order, now), "ops")
		if past.body["status"] != "picked_up" || past.body["delivered_at"] != nil {
			t.Fatal(past.raw)
		}
		return
	}
}

func abs(v float64) float64 {
	return max(v, -v)
}
