package engine_test

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// twoPlaces is a day with a restaurant "r" at the origin that needs 100 seconds,
// a restaurant "s" ten blocks east that needs 300, and couriers at the origin.
func twoPlaces(t *testing.T, capacities ...int) *day {
	t.Helper()
	s := &scripted{}
	d := &day{t: t, e: engine.NewVolatile(s), script: s}
	body := engine.ResetBody{
		OpsToken:  "ops",
		Customers: []model.Customer{{ID: "u", Token: "tu"}, {ID: "v", Token: "tv"}},
		Restaurants: []model.Restaurant{{ID: "r", Location: at(0, 0), PrepSeconds: 100},
			{ID: "s", Location: at(10, 0), PrepSeconds: 300}},
	}
	for i, c := range capacities {
		body.Couriers = append(body.Couriers, engine.CourierSeed{
			ID: "c" + strconv.Itoa(i), Token: "t" + strconv.Itoa(i), Location: at(0, 0), Capacity: c,
		})
	}
	if r := d.e.Reset(body); r.Status != 204 {
		t.Fatalf("reset: %s", r.Body)
	}
	return d
}

func second(i int) model.Stop { return model.Stop{Order: i, Pickup: true, Second: true} }

// both places an order from the two restaurants.
func (d *day) both(now int64, drop model.Location, price int64) string {
	d.t.Helper()
	id := "s"
	r := d.e.PlaceOrder(d.call("tu", "/orders"),
		engine.PlaceOrderBody{RestaurantID: "r", SecondRestaurantID: &id, Dropoff: drop, Price: price, At: now}, nil)
	var out struct {
		Order engine.OrderView `json:"order"`
	}
	if r.Status != 201 || json.Unmarshal(r.Body, &out) != nil {
		d.t.Fatalf("order: %d %s", r.Status, r.Body)
	}
	return out.Order.OrderID
}

func (d *day) ok(r engine.Response) effects {
	d.t.Helper()
	return d.decode(r)
}

func (d *day) refused(r engine.Response, status int, code string) {
	d.t.Helper()
	if r.Status != status || errorCode(r) != code {
		d.t.Fatalf("%d %s, want %d %s", r.Status, r.Body, status, code)
	}
}

func (d *day) cancel(token, order string, now int64) engine.Response {
	return d.e.Cancel(d.call(token, "/orders/"+order+"/cancel"), order, engine.CancelBody{At: now}, nil)
}

func past(asOf int64) url.Values {
	if asOf < 0 {
		return nil
	}
	return url.Values{"as_of": {strconv.FormatInt(asOf, 10)}}
}

// view reads an order as of a time, or as it is now with -1.
func (d *day) view(order string, asOf int64) engine.OrderView {
	d.t.Helper()
	r := d.e.GetOrder("ops", order, past(asOf), nil)
	var v engine.OrderView
	if r.Status != 200 || json.Unmarshal(r.Body, &v) != nil {
		d.t.Fatalf("order %s as of %d: %d %s", order, asOf, r.Status, r.Body)
	}
	return v
}

func (d *day) summary(asOf int64) engine.SummaryView {
	d.t.Helper()
	r := d.e.Summary("ops", past(asOf), nil)
	var v engine.SummaryView
	if r.Status != 200 || json.Unmarshal(r.Body, &v) != nil {
		d.t.Fatalf("summary as of %d: %d %s", asOf, r.Status, r.Body)
	}
	return v
}

func (d *day) ledger() []model.LedgerEntry {
	d.t.Helper()
	r := d.e.Ledger("ops", nil, nil)
	var v struct {
		Entries []model.LedgerEntry `json:"entries"`
	}
	if r.Status != 200 || json.Unmarshal(r.Body, &v) != nil {
		d.t.Fatalf("ledger: %d %s", r.Status, r.Body)
	}
	return v.Entries
}

// is checks an order's status, courier and the times of what has happened to it,
// -1 standing for null.
func (d *day) is(order string, asOf int64, status model.OrderStatus, courier string, dispatched, first, other, delivered int64) {
	d.t.Helper()
	v := d.view(order, asOf)
	held := ""
	if v.CourierID != nil {
		held = *v.CourierID
	}
	num := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	got := []any{v.Status, held, num(v.DispatchedAt), num(v.PickedUpAt), num(v.SecondPickedUpAt), num(v.DeliveredAt)}
	want := []any{status, courier, dispatched, first, other, delivered}
	if !reflect.DeepEqual(got, want) {
		d.t.Fatalf("order %s as of %d: %v, want %v", order, asOf, got, want)
	}
}

func TestCancellation(t *testing.T) {
	d := twoPlaces(t)
	// Nobody can carry it, so it waits until it is counted as lost.
	id := d.order(0, at(5, 0), 8000)
	promised := d.view(id, -1).PromisedBy // 100 + 100 + 900
	if promised != 1100 {
		t.Fatalf("promised_by %d", promised)
	}
	d.tick(promised+1801, model.Decision{})
	if s := d.summary(-1); s.Value != -4000 || s.Cancelled != 0 {
		t.Fatalf("%+v", s)
	}
	now := promised + 1900
	// Only the customer who placed it, and the path is checked before the body.
	d.refused(d.cancel("", id, now), 401, "unauthenticated")
	d.refused(d.cancel("ops", id, now), 403, "forbidden")
	d.refused(d.cancel("tv", id, now), 404, "not_found")
	d.refused(d.cancel("tu", "o999999999", now), 404, "not_found")
	bad := engine.Invalid("bad body")
	d.refused(d.e.Cancel(d.call("tv", "/p"), id, engine.CancelBody{}, bad), 404, "not_found")
	d.refused(d.e.Cancel(d.call("tu", "/p"), id, engine.CancelBody{}, bad), 422, "validation_failed")
	d.refused(d.e.Cancel(engine.Call{Token: "tu", Path: "/p"}, id, engine.CancelBody{At: now}, nil), 422, "validation_failed")
	d.refused(d.cancel("tu", id, 5), 409, "stale_time")

	call := engine.Call{Token: "tu", Path: "/orders/" + id + "/cancel", Keys: []string{"once"}}
	first := d.e.Cancel(call, id, engine.CancelBody{At: now}, nil)
	fx := d.ok(first)
	var body struct {
		Order engine.OrderView `json:"order"`
	}
	if err := json.Unmarshal(first.Body, &body); err != nil || body.Order.Status != model.Cancelled ||
		body.Order.CancelledAt == nil || *body.Order.CancelledAt != now || body.Order.ETA != nil || len(fx.Dispatches) != 0 {
		t.Fatalf("%s", first.Body)
	}
	if again := d.e.Cancel(call, id, engine.CancelBody{At: now}, nil); again.Status != 200 || string(again.Body) != string(first.Body) {
		t.Fatalf("repeat: %s", again.Body)
	}
	d.refused(d.e.Cancel(call, id, engine.CancelBody{At: now + 1}, nil), 409, "idempotency_key_reuse")
	d.refused(d.cancel("tu", id, now), 409, "too_late")

	// It is worth nothing, still counts as accepted, and reads as it stood.
	if s := d.summary(-1); s != (engine.SummaryView{At: now, Accepted: 1, Cancelled: 1}) {
		t.Fatalf("%+v", s)
	}
	if s := d.summary(now - 1); s != (engine.SummaryView{At: now - 1, Accepted: 1, Value: -4000}) {
		t.Fatalf("%+v", s)
	}
	if v := d.view(id, now-1); v.Status != model.Placed || v.CancelledAt != nil {
		t.Fatalf("%+v", v)
	}
	if v := d.view(id, now); v.Status != model.Cancelled || v.CancelledAt == nil {
		t.Fatalf("%+v", v)
	}
	r := d.e.ListOrders("ops", url.Values{"status": {"cancelled"}}, nil)
	var list struct {
		Orders []engine.OrderView `json:"orders"`
	}
	if err := json.Unmarshal(r.Body, &list); err != nil || len(list.Orders) != 1 || list.Orders[0].OrderID != id {
		t.Fatalf("%s", r.Body)
	}
	// A refusal changes nothing, not even the time.
	d.refused(d.cancel("tu", id, now+500), 409, "too_late")
	if s := d.summary(-1); s.At != now {
		t.Fatalf("%+v", s)
	}
}

// The answer to a cancellation is bound by every rule: it dispatches nothing that
// is cancelled, and leaves no courier idle beside an overdue order.
func TestCancellationAnswersByTheRules(t *testing.T) {
	d := twoPlaces(t, 1)
	a := d.order(0, at(5, 0), 8000)
	b := d.order(0, at(5, 0), 8000)
	c := d.order(0, at(5, 0), 8000)
	// Before the others are overdue, a is cancelled; a policy that still names it
	// is not obeyed.
	d.script.decide = give(0, 0)
	if fx := d.ok(d.cancel("tu", a, 10)); len(fx.Dispatches) != 0 {
		t.Fatalf("%+v", fx)
	}
	fx := d.ok(d.cancel("tu", b, 2000))
	if len(fx.Dispatches) != 1 || fx.Dispatches[0].OrderID != c {
		t.Fatalf("rule 4: %+v", fx)
	}
	d.refused(d.cancel("tu", c, 2000), 409, "too_late")
	d.ok(d.report(0, "picked_up", c, 2000))
	d.refused(d.cancel("tu", c, 2001), 409, "too_late")
	d.ok(d.report(0, "delivered", c, 2100))
	d.refused(d.cancel("tu", c, 2100), 409, "too_late")
}

func TestTwoRestaurantOrder(t *testing.T) {
	d := twoPlaces(t, 2)
	id := d.both(0, at(10, 5), 10000)
	v := d.view(id, -1)
	if v.SecondRestaurantID == nil || *v.SecondRestaurantID != "s" || v.ReadyAt != 100 || v.SecondReadyAt == nil ||
		*v.SecondReadyAt != 300 || v.PromisedBy != 300+200+100+900 || v.SecondPickedUpAt != nil {
		t.Fatalf("%+v", v)
	}
	d.tick(100, give(0, 0))
	c := d.courier(0)
	if route(c.Route) != "pickup 1 > second_pickup 1 > dropoff 1" || c.Status != model.ToPickup {
		t.Fatalf("%+v", c)
	}
	// Either pickup may come first, but the drop-off follows both.
	for _, bad := range []model.Decision{reroute(0, pick(0), drop(0), second(0)), reroute(0, second(0), drop(0), pick(0))} {
		if fx := d.tick(100, bad); len(fx.Routes) != 0 {
			t.Fatalf("accepted %+v", bad)
		}
	}
	d.refused(d.report(0, "second_picked_up", id, 300), 409, "wrong_state")
	d.refused(d.report(0, "delivered", id, 300), 409, "wrong_state")
	d.refused(d.report(0, "picked_up", id, 99), 409, "stale_time")
	d.ok(d.report(0, "picked_up", id, 100))
	d.is(id, -1, model.Dispatched, "c0", 100, 100, -1, -1)
	if c := d.courier(0); c.Status != model.ToPickup || *c.OrderID != id {
		t.Fatalf("%+v", c)
	}
	// One pickup is enough to be past cancelling.
	d.refused(d.cancel("tu", id, 150), 409, "too_late")
	d.refused(d.report(0, "second_picked_up", id, 299), 409, "not_ready")
	d.refused(d.report(0, "picked_up", id, 300), 409, "wrong_state")
	fx := d.ok(d.report(0, "second_picked_up", id, 300))
	if fx.Courier.Status != model.ToDropoff || fx.Courier.Location != at(10, 0) {
		t.Fatalf("%+v", fx.Courier)
	}
	d.is(id, -1, model.PickedUp, "c0", 100, 100, 300, -1)
	d.is(id, 299, model.Dispatched, "c0", 100, 100, -1, -1)
	d.ok(d.report(0, "delivered", id, 400))
	// On board from the first pickup: 10 blocks to the second restaurant and 5 on.
	second := "s"
	want := model.LedgerEntry{OrderID: id, CourierID: "c0", RestaurantID: "r", Price: 10000,
		Restaurant: 3500, SecondRestaurantID: &second, SecondRestaurant: 3500, Courier: 750, Platform: 2250}
	if l := d.ledger(); len(l) != 1 || !reflect.DeepEqual(l[0], want) {
		t.Fatalf("%+v", l)
	}
	if s := d.summary(-1); s.RestaurantTotal != 7000 || s.CourierTotal != 750 || s.PlatformTotal != 2250 {
		t.Fatalf("%+v", s)
	}
}

// The second restaurant's stop may come first, an odd part goes to the first
// restaurant, and the courier is paid no more than the restaurants leave.
func TestSecondPickupFirstAndTheSplit(t *testing.T) {
	d := twoPlaces(t, 1)
	id := d.both(0, at(0, 399), 1001)
	d.tick(0, model.Decision{Dispatches: give(0, 0).Dispatches,
		Routes: reroute(0, second(0), pick(0), drop(0)).Routes})
	if c := d.courier(0); route(c.Route) != "second_pickup 1 > pickup 1 > dropoff 1" || c.Status != model.ToPickup {
		t.Fatalf("%+v", c)
	}
	d.refused(d.report(0, "picked_up", id, 300), 409, "wrong_state")
	d.ok(d.report(0, "second_picked_up", id, 300))
	d.is(id, -1, model.Dispatched, "c0", 0, -1, 300, -1)
	d.ok(d.report(0, "picked_up", id, 500))
	d.is(id, -1, model.PickedUp, "c0", 0, 500, 300, -1)
	d.ok(d.report(0, "delivered", id, 9000))
	// restaurants = 700, split 350 and 350; the courier's part is capped at 301.
	if l := d.ledger(); l[0].Restaurant != 350 || l[0].SecondRestaurant != 350 || l[0].Courier != 301 || l[0].Platform != 0 {
		t.Fatalf("%+v", l[0])
	}
}

func TestOffline(t *testing.T) {
	d := twoPlaces(t, 4, 1)
	a := d.order(0, at(5, 0), 8000)
	b := d.order(0, at(0, 5), 8000)
	c := d.both(0, at(10, 5), 9000)
	d.tick(300, give(0, 0, 1, 2))
	d.script.decide = reroute(0, second(2), drop(0), pick(1), drop(1), pick(2), drop(2))
	d.ok(d.report(0, "picked_up", a, 300))
	d.ok(d.report(0, "second_picked_up", c, 500))
	// Never late.
	d.refused(d.report(0, "offline", "", 499), 409, "stale_time")
	// The courier has not left yet: its stops may be reordered.
	d.script.decide = reroute(0, pick(2), drop(0), drop(2))
	fx := d.ok(d.report(0, "offline", "", 500))
	if !fx.Courier.Offline || route(fx.Courier.Route) != "pickup 3 > dropoff 1 > dropoff 3" ||
		!reflect.DeepEqual(fx.Courier.OrderIDs, []string{a, c}) || len(fx.Routes) != 1 {
		t.Fatalf("%+v %s", fx.Courier, route(fx.Courier.Route))
	}
	d.is(b, -1, model.Placed, "", -1, -1, -1, -1)
	d.is(b, 499, model.Dispatched, "c0", 300, -1, -1, -1)
	d.is(b, 500, model.Placed, "", -1, -1, -1, -1)
	d.is(b, 299, model.Placed, "", -1, -1, -1, -1)
	d.refused(d.report(0, "offline", "", 501), 409, "wrong_state")
	// No dispatch names it again; another courier may have the order.
	if fx := d.tick(600, give(0, 1)); len(fx.Dispatches) != 0 {
		t.Fatalf("%+v", fx)
	}
	fx = d.tick(700, give(1, 1))
	if len(fx.Dispatches) != 1 {
		t.Fatalf("%+v", fx)
	}
	d.is(b, -1, model.Dispatched, "c1", 700, -1, -1, -1)
	d.is(b, 450, model.Dispatched, "c0", 300, -1, -1, -1)
	d.is(b, 600, model.Placed, "", -1, -1, -1, -1)
	d.is(b, 700, model.Dispatched, "c1", 700, -1, -1, -1)
	// It finishes its route; a stop made before it reported offline is too old.
	d.refused(d.report(0, "picked_up", c, 499), 409, "stale_time")
	d.ok(d.report(0, "picked_up", c, 650))
	d.ok(d.report(0, "delivered", a, 700))
	d.ok(d.report(0, "delivered", c, 800))
	if v := d.courier(0); v.Status != model.Idle || !v.Offline || v.DeliveredCount != 2 {
		t.Fatalf("%+v", v)
	}
}

// The response to an offline report gives an overdue order it frees to an idle
// courier, and never counts the courier that left.
func TestOfflineAndRuleFour(t *testing.T) {
	d := twoPlaces(t, 1, 1)
	a := d.order(0, at(5, 0), 8000)
	d.tick(0, give(0, 0))
	fx := d.ok(d.report(0, "offline", "", 3000))
	if len(fx.Dispatches) != 1 || fx.Dispatches[0].CourierID != "c1" || fx.Dispatches[0].OrderID != a ||
		len(fx.Courier.Route) != 0 || fx.Courier.Status != model.Idle {
		t.Fatalf("%+v", fx)
	}
	// With everybody gone the order just waits.
	if fx := d.ok(d.report(1, "offline", "", 3001)); len(fx.Dispatches) != 0 {
		t.Fatalf("%+v", fx)
	}
	d.is(a, -1, model.Placed, "", -1, -1, -1, -1)
	d.is(a, 3000, model.Dispatched, "c1", 3000, -1, -1, -1)
}

func TestUndoOfADelivery(t *testing.T) {
	d := twoPlaces(t, 4, 4)
	a := d.order(0, at(5, 0), 8000)
	b := d.order(0, at(0, 5), 6000)
	c := d.order(0, at(5, 5), 7000)
	e := d.order(0, at(1, 1), 7000)
	d.refused(d.report(0, "undo", a, 0), 409, "wrong_state")
	d.tick(100, give(0, 0, 1))
	d.script.decide = reroute(0, pick(1), drop(0), drop(1))
	d.ok(d.report(0, "picked_up", a, 100))
	d.ok(d.report(0, "picked_up", b, 100))
	// c is dispatched in the response to the delivery, e after it.
	d.script.decide = give(0, 2)
	d.ok(d.report(0, "delivered", a, 200))
	d.tick(210, give(0, 3))
	if got := d.courier(0); !reflect.DeepEqual(got.OrderIDs, []string{b, c, e}) || got.DeliveredCount != 1 {
		t.Fatalf("%+v", got)
	}
	// Refusals in order: never late, then the last report, then its order.
	d.refused(d.report(0, "undo", b, 209), 409, "stale_time")
	d.refused(d.report(0, "undo", b, 210), 409, "wrong_order")
	d.refused(d.report(0, "undo", "nope", 210), 409, "wrong_order")
	d.refused(d.report(1, "undo", a, 210), 409, "wrong_state")

	fx := d.ok(d.report(0, "undo", a, 250))
	got := fx.Courier
	if !reflect.DeepEqual(got.OrderIDs, []string{a, b}) || got.DeliveredCount != 0 || got.Location != at(0, 0) ||
		route(got.Route) != "dropoff 1 > dropoff 2" || got.Status != model.ToDropoff || *got.OrderID != a {
		t.Fatalf("%+v %s", got, route(got.Route))
	}
	if len(d.ledger()) != 0 {
		t.Fatalf("%+v", d.ledger())
	}
	if s := d.summary(-1); s != (engine.SummaryView{At: 250, Accepted: 4}) {
		t.Fatalf("%+v", s)
	}
	d.is(a, -1, model.PickedUp, "c0", 100, 100, -1, -1)
	d.is(c, -1, model.Placed, "", -1, -1, -1, -1)
	d.is(e, -1, model.Placed, "", -1, -1, -1, -1)
	// It sets out again at the undo, from where it was.
	if v := d.view(a, -1); v.ETA == nil || *v.ETA != 350 {
		t.Fatalf("eta %+v", v)
	}
	// In the past the delivery was never made; the rest changed at the undo.
	d.is(a, 220, model.PickedUp, "c0", 100, 100, -1, -1)
	d.is(c, 220, model.Dispatched, "c0", 200, -1, -1, -1)
	d.is(e, 220, model.Dispatched, "c0", 210, -1, -1, -1)
	d.is(c, 250, model.Placed, "", -1, -1, -1, -1)
	if s := d.summary(220); s != (engine.SummaryView{At: 220, Accepted: 4}) {
		t.Fatalf("%+v", s)
	}
	d.refused(d.report(0, "undo", a, 260), 409, "wrong_state")
	// A stop made before the undo can no longer be reported late.
	d.refused(d.report(0, "delivered", a, 249), 409, "stale_time")
	// The same leg earns the same pay: 10 x 5 blocks shared between two.
	d.ok(d.report(0, "delivered", a, 350))
	d.ok(d.report(0, "delivered", b, 600))
	if l := d.ledger(); len(l) != 2 || l[0].OrderID != a || l[0].Courier != 625 || l[1].Courier != 600+25+100 {
		t.Fatalf("%+v", l)
	}
}

// A delivered order returns to its place among the orders held, and its entry
// leaves the ledger from wherever it is, the others keeping their order.
func TestUndoRestoresPlaceAndLedgerOrder(t *testing.T) {
	d := twoPlaces(t, 4, 4)
	a := d.order(0, at(1, 0), 8000)
	b := d.order(0, at(2, 0), 8000)
	c := d.order(0, at(3, 0), 8000)
	x := d.order(0, at(1, 0), 8000)
	d.tick(100, model.Decision{Dispatches: append(give(0, 0, 1, 2).Dispatches, give(1, 3).Dispatches...)})
	d.script.decide = reroute(0, pick(1), pick(2), drop(1), drop(0), drop(2))
	d.ok(d.report(0, "picked_up", a, 100))
	d.ok(d.report(0, "picked_up", b, 100))
	d.ok(d.report(0, "picked_up", c, 100))
	d.ok(d.report(0, "delivered", b, 140))
	d.ok(d.report(1, "picked_up", x, 140))
	d.ok(d.report(1, "delivered", x, 160))
	d.ok(d.report(0, "undo", b, 170))
	if got := d.courier(0); !reflect.DeepEqual(got.OrderIDs, []string{a, b, c}) || got.Location != at(0, 0) {
		t.Fatalf("%+v", got)
	}
	if l := d.ledger(); len(l) != 1 || l[0].OrderID != x {
		t.Fatalf("%+v", l)
	}
	d.ok(d.report(0, "delivered", b, 220))
	if l := d.ledger(); len(l) != 2 || l[0].OrderID != x || l[1].OrderID != b || l[1].Courier != 600+6 {
		t.Fatalf("%+v", l)
	}
}

func TestUndoOfPickups(t *testing.T) {
	d := twoPlaces(t, 1)
	id := d.both(0, at(10, 5), 10000)
	d.tick(100, give(0, 0))
	d.ok(d.report(0, "picked_up", id, 100))
	d.ok(d.report(0, "second_picked_up", id, 300))
	d.refused(d.report(0, "undo", id, 299), 409, "stale_time")
	fx := d.ok(d.report(0, "undo", id, 320))
	if route(fx.Courier.Route) != "second_pickup 1 > dropoff 1" || fx.Courier.Location != at(0, 0) {
		t.Fatalf("%+v", fx.Courier)
	}
	d.is(id, -1, model.Dispatched, "c0", 100, 100, -1, -1)
	d.is(id, 310, model.Dispatched, "c0", 100, 100, -1, -1)
	// Sets out at 320 for ten blocks, then five more.
	if v := d.view(id, -1); v.ETA == nil || *v.ETA != 320+200+100 {
		t.Fatalf("%+v", v.ETA)
	}
	d.refused(d.report(0, "undo", id, 330), 409, "wrong_state")
	d.ok(d.report(0, "second_picked_up", id, 520))
	d.ok(d.report(0, "delivered", id, 620))
	if l := d.ledger(); l[0].Courier != 750 {
		t.Fatalf("%+v", l)
	}
	// A first pickup taken back leaves nothing on board, so the order may then go
	// back with a courier that stops.
	d = twoPlaces(t, 1)
	a := d.order(0, at(5, 0), 8000)
	d.tick(100, give(0, 0))
	d.ok(d.report(0, "picked_up", a, 100))
	d.ok(d.report(0, "undo", a, 110))
	d.is(a, -1, model.Dispatched, "c0", 100, -1, -1, -1)
	d.refused(d.cancel("tu", a, 110), 409, "too_late")
	d.ok(d.report(0, "offline", "", 120))
	d.is(a, -1, model.Placed, "", -1, -1, -1, -1)
	d.refused(d.report(0, "undo", a, 130), 409, "wrong_state")
	d.ok(d.cancel("tu", a, 140))
	d.is(a, 115, model.Dispatched, "c0", 100, -1, -1, -1)
}

// A late report can be taken back too; the undo is at or after the highest at.
func TestUndoAfterALateReport(t *testing.T) {
	d := twoPlaces(t, 2, 1)
	a := d.order(0, at(5, 0), 8000)
	d.tick(100, give(0, 0))
	d.tick(1000, model.Decision{})
	d.ok(d.report(0, "picked_up", a, 150))
	d.refused(d.report(0, "undo", a, 999), 409, "stale_time")
	fx := d.ok(d.report(0, "undo", a, 1000))
	if fx.Courier.Location != at(0, 0) || route(fx.Courier.Route) != "pickup 1 > dropoff 1" {
		t.Fatalf("%+v", fx.Courier)
	}
	d.is(a, 200, model.Dispatched, "c0", 100, -1, -1, -1)
	// The courier's last report is now the undo.
	d.refused(d.report(0, "picked_up", a, 999), 409, "stale_time")
	d.ok(d.report(0, "picked_up", a, 1000))
}
