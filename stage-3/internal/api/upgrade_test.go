package api_test

// testdata holds a document exported in the middle of a day by the stage 1
// service itself, with every response that service had sent and what its reads
// showed along the way. cmd/upgradecheck -fixture writes it from a running
// stage 1 container.

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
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
	// earlier removes from an order what the stage 1 service did not say of it,
	// checking that it says nothing there: nothing was scheduled, and only an
	// order under way has an estimate.
	earlier := func(o map[string]any, live bool) map[string]any {
		t.Helper()
		underway := live && (o["status"] == "dispatched" || o["status"] == "picked_up")
		if v, ok := o["scheduled_for"]; !ok || v != nil {
			t.Fatalf("%s: scheduled_for of %v", when, o)
		}
		if v, ok := o["eta"]; !ok || (v != nil) != underway {
			t.Fatalf("%s: eta of %v", when, o)
		}
		delete(o, "scheduled_for")
		delete(o, "eta")
		return o
	}
	present := list("/orders?limit=200", "orders")
	for _, o := range present {
		earlier(o, true)
	}
	if len(h.Orders) > 200 || len(h.Ledger) > 200 {
		t.Fatal("the fixture needs paging")
	}
	same("orders", present, h.Orders)
	same("ledger", list("/ledger?limit=200", "entries"), h.Ledger)
	same("summary", read("/summary"), h.Summary)
	couriers := list("/couriers", "couriers")
	same("courier count", len(couriers), len(h.Couriers))
	for i, c := range couriers {
		old := h.Couriers[i]
		for k, v := range old {
			same("courier "+k, c[k], v)
		}
		stop := func(action string) any { return map[string]any{"order_id": old["order_id"], "action": action} }
		ids, route := []any{}, []any{}
		switch old["status"] {
		case "to_pickup":
			ids, route = []any{old["order_id"]}, []any{stop("pickup"), stop("dropoff")}
		case "to_dropoff":
			ids, route = []any{old["order_id"]}, []any{stop("dropoff")}
		}
		same("shift", c["shift"], nil)
		same("capacity", c["capacity"], float64(1))
		same("order_ids", c["order_ids"], ids)
		same("route", c["route"], route)
	}
	for _, m := range h.Moments {
		same(fmt.Sprintf("summary as of %d", m.At), read(fmt.Sprintf("/summary?as_of=%d", m.At)), m.Summary)
		for _, o := range m.Orders {
			past := earlier(read(fmt.Sprintf("/orders/%s?as_of=%d", o["order_id"], m.At)), false)
			same(fmt.Sprintf("order as of %d", m.At), past, o)
		}
	}
}

func TestImportOfStage1Export(t *testing.T) {
	document, err := os.ReadFile("testdata/stage1-export.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/stage1-history.json")
	if err != nil {
		t.Fatal(err)
	}
	var h stage1History
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatal(err)
	}
	busy := map[any]int{}
	for _, c := range h.Couriers {
		busy[c["status"]]++
	}
	if len(h.Exchanges) == 0 || len(h.Moments) == 0 || len(h.Ledger) == 0 || busy["to_pickup"] == 0 || busy["to_dropoff"] == 0 {
		t.Fatal("the fixture does not cover a day in progress")
	}

	s := newService(t)
	if r := s.do("POST", "/_test/import", "", "", string(document)); r.status != 204 {
		t.Fatalf("import: %d %s", r.status, r.raw)
	}
	s.checkUpgraded(&h, "imported")
	s.restart()
	s.checkUpgraded(&h, "after a restart")
	target := s.importFrom()
	target.checkUpgraded(&h, "after a further export and import")
	target.restart()
	target.checkUpgraded(&h, "after that and a restart")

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
