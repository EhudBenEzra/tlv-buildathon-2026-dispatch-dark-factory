package engine_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// scripted is a policy that accepts every order and does exactly what the test
// says at each dispatch opportunity, rules or no rules.
type scripted struct {
	decide model.Decision
}

func (s *scripted) Admit(*model.World, int64, int) bool { return true }

func (s *scripted) Revise(*model.World, int64, model.Change) {}

func (s *scripted) Dispatch(w *model.World, _ int64, _ model.Trigger, _ int) model.Decision {
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	d := s.decide
	s.decide = model.Decision{}
	return d
}

type day struct {
	t      *testing.T
	e      *engine.Engine
	script *scripted
	keys   int
}

func at(x, y int) model.Location { return model.Location{X: x, Y: y} }

// newDay has one restaurant at the origin without preparation time and the given
// courier capacities, all couriers at the origin.
func newDay(t *testing.T, capacities ...int) *day {
	t.Helper()
	s := &scripted{}
	d := &day{t: t, e: engine.NewVolatile(s), script: s}
	body := engine.ResetBody{
		OpsToken:    "ops",
		Customers:   []model.Customer{{ID: "u", Token: "tu"}},
		Restaurants: []model.Restaurant{{ID: "r", Location: at(0, 0), PrepSeconds: 100}},
	}
	for i, c := range capacities {
		body.Couriers = append(body.Couriers, engine.CourierSeed{
			ID: fmt.Sprintf("c%d", i), Token: fmt.Sprintf("t%d", i), Location: at(0, 0), Capacity: c,
		})
	}
	if r := d.e.Reset(body); r.Status != 204 {
		t.Fatalf("reset: %s", r.Body)
	}
	return d
}

type effects struct {
	Dispatches []engine.DispatchView `json:"dispatches"`
	Routes     []engine.RouteView    `json:"routes"`
	Courier    *engine.CourierView   `json:"courier"`
}

func (d *day) call(token, path string) engine.Call {
	d.keys++
	return engine.Call{Token: token, Path: path, Keys: []string{strconv.Itoa(d.keys)}}
}

func (d *day) order(now int64, drop model.Location, price int64) string {
	d.t.Helper()
	r := d.e.PlaceOrder(d.call("tu", "/orders"), engine.PlaceOrderBody{RestaurantID: "r", Dropoff: drop, Price: price, At: now}, nil)
	var out struct {
		Order engine.OrderView `json:"order"`
	}
	if r.Status != 201 || json.Unmarshal(r.Body, &out) != nil {
		d.t.Fatalf("order: %d %s", r.Status, r.Body)
	}
	return out.Order.OrderID
}

func (d *day) decode(r engine.Response) effects {
	d.t.Helper()
	var out effects
	if r.Status != 200 {
		d.t.Fatalf("%d %s", r.Status, r.Body)
	}
	if err := json.Unmarshal(r.Body, &out); err != nil || out.Dispatches == nil || out.Routes == nil {
		d.t.Fatalf("response without dispatches and routes: %s", r.Body)
	}
	return out
}

func (d *day) tick(now int64, decide model.Decision) effects {
	d.t.Helper()
	d.script.decide = decide
	return d.decode(d.e.Tick(d.call("ops", "/ticks"), engine.TickBody{At: now}, nil))
}

func (d *day) report(courier int, event, order string, now int64) engine.Response {
	id := fmt.Sprintf("c%d", courier)
	return d.e.Report(d.call(fmt.Sprintf("t%d", courier), "/couriers/"+id+"/reports"), id,
		engine.ReportBody{Event: event, OrderID: order, At: now}, nil)
}

func (d *day) courier(i int) engine.CourierView {
	d.t.Helper()
	r := d.e.GetCourier("ops", fmt.Sprintf("c%d", i))
	var v engine.CourierView
	if r.Status != 200 || json.Unmarshal(r.Body, &v) != nil {
		d.t.Fatalf("courier: %s", r.Body)
	}
	return v
}

func give(courier int, orders ...int) model.Decision {
	var d model.Decision
	for _, o := range orders {
		d.Dispatches = append(d.Dispatches, model.Assignment{Courier: courier, Order: o})
	}
	return d
}

// pick and drop name the stops of the order with the given index.
func pick(i int) model.Stop { return model.Stop{Order: i, Pickup: true} }
func drop(i int) model.Stop { return model.Stop{Order: i} }

func reroute(courier int, stops ...model.Stop) model.Decision {
	return model.Decision{Routes: []model.Route{{Courier: courier, Stops: stops}}}
}

// route writes a route as "pickup 1 > dropoff 1", numbering orders from one.
func route(stops []engine.StopView) string {
	var parts []string
	for _, s := range stops {
		parts = append(parts, s.Action+" "+strings.TrimLeft(s.OrderID, "o0"))
	}
	return strings.Join(parts, " > ")
}

func errorCode(r engine.Response) string {
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &body)
	return body.Error.Code
}

func TestRoutesCapacityAndCourierRecord(t *testing.T) {
	d := newDay(t, 3, 1)
	var ids []string
	for range 4 {
		ids = append(ids, d.order(0, at(5, 0), 8000))
	}
	// A fourth order does not fit a capacity of three, and none is dispatched twice.
	fx := d.tick(0, give(0, 2, 0, 1, 3, 0))
	if len(fx.Dispatches) != 3 || fx.Dispatches[0].OrderID != ids[2] || len(fx.Routes) != 1 {
		t.Fatalf("%+v", fx)
	}
	c := d.courier(0)
	if c.Capacity != 3 || !reflect.DeepEqual(c.OrderIDs, []string{ids[2], ids[0], ids[1]}) ||
		c.Status != model.ToPickup || *c.OrderID != ids[2] ||
		route(c.Route) != "pickup 3 > dropoff 3 > pickup 1 > dropoff 1 > pickup 2 > dropoff 2" {
		t.Fatalf("%+v %s", c, route(c.Route))
	}
	// A courier on its way keeps its next stop; routes breaking that, or losing a
	// stop, or putting a drop-off first, change nothing.
	for _, bad := range []model.Decision{
		reroute(0, pick(0), pick(2), drop(2), drop(0), pick(1), drop(1)),
		reroute(0, pick(2), drop(2), pick(0), drop(0), pick(1)),
		reroute(0, pick(2), drop(2), drop(0), pick(0), pick(1), drop(1)),
		reroute(0, pick(2), drop(2), pick(0), drop(0), pick(1), drop(1), drop(1)),
		reroute(1, pick(0), drop(0)),
	} {
		if fx := d.tick(0, bad); len(fx.Routes) != 0 {
			t.Fatalf("accepted %+v", bad)
		}
	}
	both := reroute(0, pick(2), pick(0), pick(1), drop(1), drop(0), drop(2))
	both.Routes = append(both.Routes, reroute(0, pick(2), drop(2), pick(0), drop(0), pick(1), drop(1)).Routes...)
	fx = d.tick(0, both)
	if len(fx.Routes) != 1 || route(fx.Routes[0].Stops) != "pickup 3 > pickup 1 > pickup 2 > dropoff 2 > dropoff 1 > dropoff 3" {
		t.Fatalf("a courier must be named once: %+v", fx.Routes)
	}

	// Refusals, in order: not held, not the next stop, not ready.
	for _, tc := range []struct {
		event, order, code string
		at                 int64
	}{
		{"picked_up", "nope", "wrong_order", 0},
		{"delivered", ids[3], "wrong_order", 0},
		{"picked_up", ids[0], "wrong_state", 0},
		{"delivered", ids[2], "wrong_state", 0},
		{"picked_up", ids[2], "not_ready", 99},
	} {
		if r := d.report(0, tc.event, tc.order, tc.at); r.Status != 409 || errorCode(r) != tc.code {
			t.Fatalf("%+v: %d %s", tc, r.Status, r.Body)
		}
	}
	if r := d.report(1, "picked_up", ids[2], 0); errorCode(r) != "wrong_order" {
		t.Fatalf("another courier's order: %s", r.Body)
	}

	// The answer to a courier's own report may reorder everything that remains.
	d.script.decide = reroute(0, pick(1), pick(0), drop(2), drop(0), drop(1))
	fx = d.decode(d.report(0, "picked_up", ids[2], 100))
	if route(fx.Courier.Route) != "pickup 2 > pickup 1 > dropoff 3 > dropoff 1 > dropoff 2" ||
		fx.Courier.Status != model.ToPickup || *fx.Courier.OrderID != ids[1] || len(fx.Routes) != 1 {
		t.Fatalf("%+v", fx.Courier)
	}
	// The new next stop is now fixed.
	if fx := d.tick(100, reroute(0, pick(0), pick(1), drop(2), drop(0), drop(1))); len(fx.Routes) != 0 {
		t.Fatal("next stop replaced")
	}
	for _, step := range []struct{ event, order string }{
		{"picked_up", ids[1]}, {"picked_up", ids[0]}, {"delivered", ids[2]},
	} {
		fx = d.decode(d.report(0, step.event, step.order, 200))
		if len(fx.Routes) != 0 {
			t.Fatalf("an unchanged route was replaced: %+v", fx.Routes)
		}
	}
	c = d.courier(0)
	if c.Status != model.ToDropoff || *c.OrderID != ids[0] || c.DeliveredCount != 1 || c.Location != at(5, 0) ||
		!reflect.DeepEqual(c.OrderIDs, []string{ids[0], ids[1]}) {
		t.Fatalf("%+v", c)
	}
	// The freed place can be filled by the same response that frees it.
	d.script.decide = give(0, 3)
	fx = d.decode(d.report(0, "delivered", ids[0], 200))
	if len(fx.Dispatches) != 1 || route(fx.Courier.Route) != "dropoff 2 > pickup 4 > dropoff 4" {
		t.Fatalf("%+v", fx)
	}
}

func TestSharedTravelPay(t *testing.T) {
	d := newDay(t, 4)
	// Three orders; the last is cheap enough for its fee to hit the cap.
	a, b, c := d.order(0, at(11, 0), 8400), d.order(0, at(4, 0), 5000), d.order(0, at(399, 399), 2001)
	d.tick(0, give(0, 0, 1, 2))
	d.script.decide = model.Decision{}
	step := func(event, order string, now int64, decide model.Decision) {
		t.Helper()
		d.script.decide = decide
		d.decode(d.report(0, event, order, now))
	}
	step("picked_up", a, 100, reroute(0, pick(1), pick(2), drop(1), drop(0), drop(2)))
	step("picked_up", b, 100, model.Decision{})
	step("picked_up", c, 100, model.Decision{})
	step("delivered", b, 200, model.Decision{})   // 4 blocks, three on board: 13 each
	step("delivered", a, 400, model.Decision{})   // 7 blocks, two on board: 35 each
	step("delivered", c, 20000, model.Decision{}) // 787 blocks, alone: 7870
	r := d.e.Ledger("ops", nil, nil)
	var ledger struct{ Entries []model.LedgerEntry }
	if err := json.Unmarshal(r.Body, &ledger); err != nil {
		t.Fatal(err)
	}
	want := []model.LedgerEntry{
		{OrderID: b, CourierID: "c0", RestaurantID: "r", Price: 5000, Restaurant: 3500, Courier: 613, Platform: 887},
		{OrderID: a, CourierID: "c0", RestaurantID: "r", Price: 8400, Restaurant: 5880, Courier: 648, Platform: 1872},
		{OrderID: c, CourierID: "c0", RestaurantID: "r", Price: 2001, Restaurant: 1400, Courier: 601, Platform: 0},
	}
	if !reflect.DeepEqual(ledger.Entries, want) {
		t.Fatalf("%+v\nwant %+v", ledger.Entries, want)
	}
}

// An order past promised_by goes to a courier that holds nothing, whatever the
// policy does, and only to such a courier.
func TestOverdueNeedsAnEmptyCourier(t *testing.T) {
	d := newDay(t, 4, 1)
	first, second := d.order(0, at(1, 0), 5000), d.order(0, at(1, 0), 5000)
	d.tick(0, give(0, 0))
	fx := d.tick(100+20+900, model.Decision{})
	if len(fx.Dispatches) != 0 {
		t.Fatalf("not yet past promised_by: %+v", fx)
	}
	fx = d.tick(100+20+901, model.Decision{})
	if len(fx.Dispatches) != 1 || fx.Dispatches[0] != (engine.DispatchView{CourierID: "c1", OrderID: second}) ||
		len(fx.Routes) != 1 {
		t.Fatalf("%+v (first %s)", fx, first)
	}
}
