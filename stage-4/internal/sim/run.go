// Package sim plays whole days against the engine the way the courier, customer
// and operations apps of the specification would, and checks from the responses
// alone that the dispatch, route and payment rules hold.
package sim

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// Result is the outcome of one day.
type Result struct {
	Value     int64
	Offered   int64 // sum of all offered prices: every order delivered on time
	Orders    int
	Accepted  int
	Delivered int
	OnTime    int
	Lost      int // accepted orders worth less than zero
	Shared    int // deliveries that shared at least part of the way with another
	Late      int // reports with an at below the highest accepted
	Requests  int
	MaxCall   time.Duration // slowest engine call
	TotalCall time.Duration
}

type event struct {
	at      int64
	kind    int // 0 report, 1 order, 2 tick: the order of processing within a second
	seq     int
	courier int
	stop    engine.StopView
	made    int64 // when the stop of a report was made, which may be before at
	request int   // index into Day.Orders
}

type events []event

func (e events) Len() int { return len(e) }
func (e events) Less(i, j int) bool {
	a, b := e[i], e[j]
	if a.at != b.at {
		return a.at < b.at
	}
	if a.kind != b.kind {
		return a.kind < b.kind
	}
	return a.seq < b.seq
}
func (e events) Swap(i, j int) { e[i], e[j] = e[j], e[i] }
func (e *events) Push(x any)   { *e = append(*e, x.(event)) }
func (e *events) Pop() any {
	old := *e
	x := old[len(old)-1]
	*e = old[:len(old)-1]
	return x
}

type simOrder struct {
	id                string
	request           int // index into Day.Orders
	pickup, dropoff   model.Location
	price             int64
	ready, promisedBy int64
	pay               int64
	onBoard, shared   bool
	dispatchedAt      int64
	deliveredAt       int64
	delivered         bool
}

// simCourier is what a courier app knows.
type simCourier struct {
	id       string
	token    string
	capacity int
	location model.Location // of its last report
	held     []string
	route    []engine.StopView // non-empty exactly while it is under way
	leftAt   int64             // when it left location for the first stop of route
	shift    *model.Shift
}

func (c *simCourier) onShift(at int64) bool {
	return c.shift == nil || c.shift.Start <= at && at < c.shift.End
}

// Service is what a day is played against.
type Service interface {
	Reset(engine.ResetBody) engine.Response
	PlaceOrder(engine.Call, engine.PlaceOrderBody, *engine.Error) engine.Response
	Report(engine.Call, string, engine.ReportBody, *engine.Error) engine.Response
	Tick(engine.Call, engine.TickBody, *engine.Error) engine.Response
	Summary(token string, q url.Values, badQuery *engine.Error) engine.Response
	ListOrders(token string, q url.Values, badQuery *engine.Error) engine.Response
	Ledger(token string, q url.Values, badQuery *engine.Error) engine.Response
}

type world struct {
	day      Day
	engine   Service
	queue    events
	seq      int
	couriers []*simCourier
	index    map[string]int // courier id to index
	orders   map[string]*simOrder
	waiting  map[string]*simOrder // accepted and undispatched
	fees     map[string]int64     // courier's part of each delivered order
	result   Result
	now      int64 // the time of the event being played
	highest  int64 // the highest accepted at
	// verify, when not 0, has the estimates of all orders under way compared with
	// the apps' own at every verify-th tick.
	verify int
	ticks  int
}

// rate is the seconds a block takes at time t, read from the day's table the long
// way, independently of the service.
func (w *world) rate(t int64) int64 {
	rate := int64(model.SecondsBlock)
	for _, r := range w.day.Reset.Traffic {
		if r.From > t {
			break
		}
		rate = r.SecondsPerBlock
	}
	return rate
}

func (w *world) travel(a, b model.Location, t int64) int64 { return w.rate(t) * model.Blocks(a, b) }

// estimate works out, as the specification describes it, when each order under
// way with a courier will be delivered.
func (w *world) estimate(c *simCourier) map[string]int64 {
	out := map[string]int64{}
	t, from := c.leftAt, c.location
	for _, s := range c.route {
		o := w.orders[s.OrderID]
		to := stopPlace(o, s)
		made := t + w.travel(from, to, t)
		if s.Action == engine.ActionPickup {
			made = max(made, o.ready)
		}
		made = max(made, w.highest)
		if s.Action == engine.ActionDropoff {
			out[s.OrderID] = made
		}
		t, from = made, to
	}
	return out
}

func (w *world) push(e event) {
	w.seq++
	e.seq = w.seq
	heap.Push(&w.queue, e)
}

func (w *world) call(f func() engine.Response) engine.Response {
	start := time.Now()
	resp := f()
	took := time.Since(start)
	w.result.Requests++
	w.result.TotalCall += took
	w.result.MaxCall = max(w.result.MaxCall, took)
	return resp
}

type effects struct {
	Dispatches []engine.DispatchView `json:"dispatches"`
	Routes     []engine.RouteView    `json:"routes"`
	Courier    *engine.CourierView   `json:"courier"`
}

func stopPlace(o *simOrder, s engine.StopView) model.Location {
	if s.Action == engine.ActionPickup {
		return o.pickup
	}
	return o.dropoff
}

// leave schedules the report of the stop a courier now sets off for. Now and
// then the app has no signal when the courier gets there: the courier waits, and
// the report is sent later, with the time the stop was made.
func (w *world) leave(ci int, at int64) {
	c := w.couriers[ci]
	c.leftAt = at
	next := c.route[0]
	o := w.orders[next.OrderID]
	arrive := at + w.travel(c.location, stopPlace(o, next), at)
	if next.Action == engine.ActionPickup {
		arrive = max(arrive, o.ready)
	}
	send := arrive + w.day.delay(o.request, next.Action == engine.ActionPickup)
	w.push(event{at: max(send, w.now), kind: 0, courier: ci, stop: next, made: arrive})
}

func validRoute(c *simCourier, orders map[string]*simOrder, route []engine.StopView) bool {
	need := map[engine.StopView]bool{}
	for _, id := range c.held {
		if !orders[id].onBoard {
			need[engine.StopView{OrderID: id, Action: engine.ActionPickup}] = true
		}
		need[engine.StopView{OrderID: id, Action: engine.ActionDropoff}] = true
	}
	if len(route) != len(need) {
		return false
	}
	seen := map[engine.StopView]bool{}
	for _, s := range route {
		pickup := engine.StopView{OrderID: s.OrderID, Action: engine.ActionPickup}
		if !need[s] || seen[s] || s.Action == engine.ActionDropoff && need[pickup] && !seen[pickup] {
			return false
		}
		seen[s] = true
	}
	return true
}

// apply checks the dispatches and routes of a successful response and does what
// the courier apps do with them. reporter is the courier whose report this
// answers, or -1.
func (w *world) apply(at int64, body []byte, reporter int) error {
	var fx effects
	if err := json.Unmarshal(body, &fx); err != nil {
		return err
	}
	if fx.Dispatches == nil || fx.Routes == nil {
		return fmt.Errorf("at %d: response lacks dispatches or routes: %s", at, body)
	}
	// Where each courier was heading before this response.
	heading := map[int]engine.StopView{}
	for ci, c := range w.couriers {
		if ci != reporter && len(c.route) > 0 {
			heading[ci] = c.route[0]
		}
	}
	touched := map[int]bool{}
	named := map[string]bool{}
	for _, d := range fx.Dispatches {
		ci, ok := w.index[d.CourierID]
		if !ok {
			return fmt.Errorf("at %d: dispatch names unknown courier %s", at, d.CourierID)
		}
		c := w.couriers[ci]
		o := w.waiting[d.OrderID]
		switch {
		case !c.onShift(at):
			return fmt.Errorf("at %d: courier %s is dispatched to outside its shift", at, d.CourierID)
		case named[d.OrderID]:
			return fmt.Errorf("at %d: response names order %s twice", at, d.OrderID)
		case len(c.held) >= c.capacity:
			return fmt.Errorf("at %d: courier %s has no room", at, d.CourierID)
		case o == nil:
			return fmt.Errorf("at %d: order %s is not waiting for dispatch", at, d.OrderID)
		}
		named[d.OrderID] = true
		o.dispatchedAt = at
		delete(w.waiting, d.OrderID)
		c.held = append(c.held, d.OrderID)
		c.route = append(c.route,
			engine.StopView{OrderID: d.OrderID, Action: engine.ActionPickup},
			engine.StopView{OrderID: d.OrderID, Action: engine.ActionDropoff})
		touched[ci] = true
	}
	routed := map[int]bool{}
	for _, r := range fx.Routes {
		ci, ok := w.index[r.CourierID]
		if !ok || routed[ci] {
			return fmt.Errorf("at %d: route for unknown or repeated courier %s", at, r.CourierID)
		}
		routed[ci] = true
		c := w.couriers[ci]
		if !validRoute(c, w.orders, r.Stops) {
			return fmt.Errorf("at %d: invalid route for %s: %v, holds %v", at, r.CourierID, r.Stops, c.held)
		}
		c.route = slices.Clone(r.Stops)
		touched[ci] = true
	}
	for ci := range touched {
		c := w.couriers[ci]
		before, wasUnderway := heading[ci]
		if wasUnderway && len(c.route) > 0 && c.route[0] != before {
			return fmt.Errorf("at %d: courier %s was on its way to %v and was sent to %v", at, c.id, before, c.route[0])
		}
	}
	// A courier that was idle leaves now; the reporter leaves for its next stop.
	ids := make([]int, 0, len(touched))
	for ci := range touched {
		if _, wasUnderway := heading[ci]; !wasUnderway && ci != reporter {
			ids = append(ids, ci)
		}
	}
	slices.Sort(ids)
	for _, ci := range ids {
		w.leave(ci, at)
	}
	if reporter >= 0 && len(w.couriers[reporter].route) > 0 {
		w.leave(reporter, at)
	}
	if fx.Courier != nil {
		c := w.couriers[reporter]
		if !slices.Equal(fx.Courier.Route, c.route) || !slices.Equal(fx.Courier.OrderIDs, c.held) ||
			fx.Courier.Capacity != c.capacity || (fx.Courier.Shift == nil) != (c.shift == nil) ||
			c.shift != nil && *fx.Courier.Shift != *c.shift {
			return fmt.Errorf("at %d: courier record %s disagrees with the app: %v %v", at, c.id, c.route, c.held)
		}
	}
	for _, c := range w.couriers {
		if len(c.held) > 0 || !c.onShift(at) {
			continue
		}
		for id, o := range w.waiting {
			if o.promisedBy < at {
				return fmt.Errorf("at %d: courier %s is idle while %s is past its promised_by", at, c.id, id)
			}
		}
		break
	}
	return nil
}

// checkEstimate compares an order view with the apps' own estimate.
func (w *world) checkEstimate(view *engine.OrderView) error {
	o := w.orders[view.OrderID]
	underway := view.Status == model.Dispatched || view.Status == model.PickedUp
	if !underway {
		if view.ETA != nil {
			return fmt.Errorf("order %s is %s and has an eta", view.OrderID, view.Status)
		}
		return nil
	}
	if view.CourierID == nil || view.ETA == nil || o == nil {
		return fmt.Errorf("order %s under way lacks a courier or an eta", view.OrderID)
	}
	want := w.estimate(w.couriers[w.index[*view.CourierID]])[view.OrderID]
	if *view.ETA != want {
		return fmt.Errorf("at %d: order %s has eta %d, the apps expect %d", w.highest, view.OrderID, *view.ETA, want)
	}
	return nil
}

// checkOrders compares the estimates of every order listed under a status.
func (w *world) checkOrders(status model.OrderStatus) error {
	q := page("")
	q.Set("status", string(status))
	for {
		resp := w.engine.ListOrders("ops", q, nil)
		var list struct {
			Orders  []engine.OrderView `json:"orders"`
			HasMore bool               `json:"has_more"`
		}
		if err := json.Unmarshal(resp.Body, &list); err != nil {
			return err
		}
		for i := range list.Orders {
			if err := w.checkEstimate(&list.Orders[i]); err != nil {
				return err
			}
			q.Set("after", list.Orders[i].OrderID)
		}
		if !list.HasMore {
			return nil
		}
	}
}

// arrive applies a report to the courier app's own account: the leg is shared by
// the orders on board, then the stop leaves the route.
func (w *world) arrive(ci int, stop engine.StopView, made int64) error {
	c := w.couriers[ci]
	if len(c.route) == 0 || c.route[0] != stop {
		return fmt.Errorf("courier %s reached %v but its route is %v", c.id, stop, c.route)
	}
	o := w.orders[stop.OrderID]
	here := stopPlace(o, stop)
	var onBoard []*simOrder
	for _, id := range c.held {
		if w.orders[id].onBoard {
			onBoard = append(onBoard, w.orders[id])
		}
	}
	for _, x := range onBoard {
		x.pay += 10 * model.Blocks(c.location, here) / int64(len(onBoard))
		x.shared = x.shared || len(onBoard) > 1
	}
	c.location = here
	c.route = c.route[1:]
	if stop.Action == engine.ActionPickup {
		o.onBoard = true
		return nil
	}
	o.deliveredAt, o.delivered = made, true
	o.onBoard = false
	c.held = slices.DeleteFunc(c.held, func(id string) bool { return id == stop.OrderID })
	w.fees[stop.OrderID] = min(600+o.pay, o.price-o.price*70/100)
	if o.shared {
		w.result.Shared++
	}
	return nil
}

// Run plays a day under a policy.
func Run(day Day, policy model.Policy) (Result, error) {
	return RunOn(day, engine.NewVolatile(policy))
}

// RunOn plays a day against a service.
func RunOn(day Day, service Service) (Result, error) { return play(day, service, 0) }

// RunChecked plays a day like RunOn and also compares the estimates of all orders
// under way with the courier apps' own at every verify-th tick.
func RunChecked(day Day, service Service, verify int) (Result, error) {
	return play(day, service, verify)
}

func play(day Day, service Service, verify int) (Result, error) {
	w := &world{
		verify:  verify,
		day:     day,
		engine:  service,
		index:   map[string]int{},
		orders:  map[string]*simOrder{},
		waiting: map[string]*simOrder{},
		fees:    map[string]int64{},
	}
	if resp := w.engine.Reset(day.Reset); resp.Status != 204 {
		return w.result, fmt.Errorf("reset: %d %s", resp.Status, resp.Body)
	}
	for i, c := range day.Reset.Couriers {
		w.index[c.ID] = i
		w.couriers = append(w.couriers, &simCourier{
			id: c.ID, token: c.Token, capacity: max(c.Capacity, 1), location: c.Location, shift: c.Shift,
		})
	}
	var last int64
	for i, o := range day.Orders {
		w.push(event{at: o.At, kind: 1, request: i})
		w.result.Offered += o.Price
		last = max(last, o.At)
	}
	w.result.Orders = len(day.Orders)
	w.push(event{at: 0, kind: 2})

	reportCount := 0
	var now int64
	for w.queue.Len() > 0 {
		ev := heap.Pop(&w.queue).(event)
		now, w.now = ev.at, ev.at
		switch ev.kind {
		case 0:
			c := w.couriers[ev.courier]
			if err := w.arrive(ev.courier, ev.stop, ev.made); err != nil {
				return w.result, fmt.Errorf("at %d: %w", ev.at, err)
			}
			reportCount++
			name := engine.EventDelivered
			if ev.stop.Action == engine.ActionPickup {
				name = engine.EventPickedUp
			}
			resp := w.call(func() engine.Response {
				return w.engine.Report(
					engine.Call{Token: c.token, Path: "/couriers/" + c.id + "/reports", Keys: []string{"r" + strconv.Itoa(reportCount)}},
					c.id, engine.ReportBody{Event: name, OrderID: ev.stop.OrderID, At: ev.made}, nil)
			})
			if resp.Status != 200 {
				return w.result, fmt.Errorf("at %d: report %s made at %d: %d %s", ev.at, name, ev.made, resp.Status, resp.Body)
			}
			if ev.made < w.highest {
				w.result.Late++
			}
			w.highest = max(w.highest, ev.made)
			if err := w.apply(w.highest, resp.Body, ev.courier); err != nil {
				return w.result, err
			}
		case 1:
			req := day.Orders[ev.request]
			restaurant := day.Reset.Restaurants[req.Restaurant]
			body := engine.PlaceOrderBody{RestaurantID: restaurant.ID, Dropoff: req.Dropoff, Price: req.Price, At: ev.at}
			ready := ev.at + restaurant.PrepSeconds
			if req.Scheduled {
				ready += req.Ahead
				body.ScheduledFor = &ready
			}
			resp := w.call(func() engine.Response {
				return w.engine.PlaceOrder(
					engine.Call{Token: "tu1", Path: "/orders", Keys: []string{"o" + strconv.Itoa(ev.request)}},
					body, nil)
			})
			switch resp.Status {
			case 409:
			case 201:
				var placed struct {
					Order engine.OrderView `json:"order"`
				}
				if err := json.Unmarshal(resp.Body, &placed); err != nil {
					return w.result, err
				}
				promised := ready + w.travel(restaurant.Location, req.Dropoff, ready) + model.PromiseSlack
				if placed.Order.ReadyAt != ready || placed.Order.PromisedBy != promised ||
					(placed.Order.ScheduledFor != nil) != req.Scheduled {
					return w.result, fmt.Errorf("at %d: order times %s, want ready %d promised %d", ev.at, resp.Body, ready, promised)
				}
				o := &simOrder{
					id: placed.Order.OrderID, request: ev.request,
					pickup: restaurant.Location, dropoff: req.Dropoff, price: req.Price,
					ready: ready, promisedBy: promised,
				}
				w.orders[placed.Order.OrderID] = o
				w.waiting[placed.Order.OrderID] = o
				w.result.Accepted++
				w.highest = ev.at
				if err := w.apply(ev.at, resp.Body, -1); err != nil {
					return w.result, err
				}
				if err := w.checkEstimate(&placed.Order); err != nil {
					return w.result, err
				}
			default:
				return w.result, fmt.Errorf("at %d: place: %d %s", ev.at, resp.Status, resp.Body)
			}
		case 2:
			resp := w.call(func() engine.Response {
				return w.engine.Tick(
					engine.Call{Token: "ops", Path: "/ticks", Keys: []string{"t" + strconv.FormatInt(ev.at, 10)}},
					engine.TickBody{At: ev.at}, nil)
			})
			if resp.Status != 200 {
				return w.result, fmt.Errorf("at %d: tick: %d %s", ev.at, resp.Status, resp.Body)
			}
			w.highest = ev.at
			if err := w.apply(ev.at, resp.Body, -1); err != nil {
				return w.result, err
			}
			if w.ticks++; w.verify > 0 && w.ticks%w.verify == 0 {
				for _, status := range []model.OrderStatus{model.Dispatched, model.PickedUp} {
					if err := w.checkOrders(status); err != nil {
						return w.result, err
					}
				}
			}
			// Ticks go on until nothing is left to happen.
			if ev.at <= last || w.queue.Len() > 0 || len(w.waiting) > 0 && ev.at < last+200000 {
				w.push(event{at: ev.at + 60, kind: 2})
			}
		}
	}
	return w.finish(now)
}

func (w *world) finish(now int64) (Result, error) {
	resp := w.engine.Summary("ops", nil, nil)
	var summary engine.SummaryView
	if err := json.Unmarshal(resp.Body, &summary); err != nil {
		return w.result, err
	}
	r := &w.result
	r.Value = summary.Value
	r.Delivered = summary.Delivered
	var value int64
	for _, o := range w.orders {
		switch {
		case o.delivered:
			value += model.DeliveredValue(o.price, o.promisedBy, o.deliveredAt)
		case summary.At > o.promisedBy+model.LateWindow:
			value -= o.price / 2
		}
	}
	if value != summary.Value {
		return *r, fmt.Errorf("the summary values the day at %d, the apps' account at %d", summary.Value, value)
	}
	after := ""
	for {
		resp := w.engine.ListOrders("ops", page(after), nil)
		var list struct {
			Orders  []engine.OrderView `json:"orders"`
			HasMore bool               `json:"has_more"`
		}
		if err := json.Unmarshal(resp.Body, &list); err != nil {
			return *r, err
		}
		for _, o := range list.Orders {
			after = o.OrderID
			switch {
			case o.DeliveredAt != nil && *o.DeliveredAt <= o.PromisedBy:
				r.OnTime++
			case o.DeliveredAt != nil && *o.DeliveredAt > o.PromisedBy+model.LateWindow,
				o.DeliveredAt == nil && now > o.PromisedBy+model.LateWindow:
				r.Lost++
			}
		}
		if !list.HasMore {
			break
		}
	}
	return *r, w.checkLedger(summary)
}

// checkLedger compares every entry with the courier apps' own account of the
// travel pay.
func (w *world) checkLedger(summary engine.SummaryView) error {
	var restaurant, courier, platform int64
	entries := 0
	after := ""
	for {
		resp := w.engine.Ledger("ops", page(after), nil)
		var list struct {
			Entries []model.LedgerEntry `json:"entries"`
			HasMore bool                `json:"has_more"`
		}
		if err := json.Unmarshal(resp.Body, &list); err != nil {
			return err
		}
		for _, e := range list.Entries {
			want, delivered := w.fees[e.OrderID]
			if !delivered || e.Courier != want || e.Restaurant != e.Price*70/100 ||
				e.Restaurant+e.Courier+e.Platform != e.Price {
				return fmt.Errorf("ledger entry %+v: the courier should get %d", e, want)
			}
			restaurant, courier, platform = restaurant+e.Restaurant, courier+e.Courier, platform+e.Platform
			entries++
			after = e.OrderID
		}
		if !list.HasMore {
			break
		}
	}
	if entries != len(w.fees) || summary.RestaurantTotal != restaurant ||
		summary.CourierTotal != courier || summary.PlatformTotal != platform {
		return fmt.Errorf("ledger (%d entries) and summary disagree with %d deliveries", entries, len(w.fees))
	}
	return nil
}
