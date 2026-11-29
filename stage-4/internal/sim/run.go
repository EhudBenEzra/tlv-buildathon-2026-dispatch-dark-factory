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
	Cancelled int
	Offline   int // couriers that went offline
	Returned  int // orders that went back to placed
	Undone    int // reports taken back
	// UndoneAcross counts the reports taken back that an earlier service had
	// accepted.
	UndoneAcross int
	Requests     int
	MaxCall      time.Duration // slowest engine call
	TotalCall    time.Duration
}

// The kinds of event, in the order of processing within a second.
const (
	evReport = iota
	evMistake
	evUndo
	evOffline
	evOrder
	evCancel
	evTick
)

type event struct {
	at      int64
	kind    int
	seq     int
	courier int
	leg     int // the courier's leg a report belongs to, or the mistake an undo corrects
	stop    engine.StopView
	made    int64 // when the stop of a report was made, which may be before at
	request int   // index into Day.Orders
	order   string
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

// The things that happen to an order, as the apps see them.
const (
	markDispatched = iota
	markReturned
	markPickedUp
	markSecondPickedUp
	markDelivered
	markCancelled
)

type mark struct {
	kind    int
	at      int64
	courier string
}

type simOrder struct {
	id                           string
	request                      int // index into Day.Orders
	pickup, second, dropoff      model.Location
	two                          bool
	price                        int64
	placed, ready, secondReady   int64
	promisedBy                   int64
	pay                          int64
	first, other                 bool // the pickups made
	delivered, cancelled, shared bool
	deliveredAt                  int64
	history                      []mark
}

func (o *simOrder) onBoard() bool { return !o.delivered && (o.first || o.other) }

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
	leg      int // counts departures, so that reports of abandoned legs are ignored
	arrives  int64
	offline  bool
	leaving  bool  // it means to go offline after its next report
	taking   *undo // what it needs to take back a report sent by mistake
	mistakes int   // counts the reports it sent by mistake
	mistaken map[engine.StopView]bool
	last     *undo // what taking back its last report would restore, nil if it was no stop
	reports  int   // reports of stops it has made
	reported int64 // the at of its last report
}

// undo is what a courier app remembers of a report it may take back.
type undo struct {
	stop     engine.StopView
	location model.Location
	held     []string // before the report
	kept     int      // orders held after it, before the dispatches of its response
	pay      map[string]int64
}

func (c *simCourier) onShift(at int64) bool {
	return c.shift == nil || c.shift.Start <= at && at < c.shift.End
}

// Service is what a day is played against.
type Service interface {
	Reset(engine.ResetBody) engine.Response
	PlaceOrder(engine.Call, engine.PlaceOrderBody, *engine.Error) engine.Response
	Cancel(engine.Call, string, engine.CancelBody, *engine.Error) engine.Response
	Report(engine.Call, string, engine.ReportBody, *engine.Error) engine.Response
	Tick(engine.Call, engine.TickBody, *engine.Error) engine.Response
	Summary(token string, q url.Values, badQuery *engine.Error) engine.Response
	GetOrder(token, id string, q url.Values, badQuery *engine.Error) engine.Response
	ListOrders(token string, q url.Values, badQuery *engine.Error) engine.Response
	Ledger(token string, q url.Values, badQuery *engine.Error) engine.Response
}

type world struct {
	day      Day
	engine   Service
	queue    events
	seq      int
	keys     int
	couriers []*simCourier
	index    map[string]int // courier id to index
	orders   map[string]*simOrder
	ids      []string             // accepted orders, oldest first
	waiting  map[string]*simOrder // accepted and undispatched
	fees     map[string]int64     // courier's part of each delivered order
	result   Result
	now      int64 // the time of the event being played
	highest  int64 // the highest accepted at
	// verify, when not 0, has the estimates of all orders under way compared with
	// the apps' own at every verify-th tick, and the past with their record at the
	// end of the day.
	verify int
	ticks  int
	stage  int // of the service the apps are talking to
	moves  []Move
	ticked func(stage int, at int64) error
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

func stopPlace(o *simOrder, s engine.StopView) model.Location {
	switch s.Action {
	case engine.ActionPickup:
		return o.pickup
	case engine.ActionSecondPickup:
		return o.second
	default:
		return o.dropoff
	}
}

// stopReady is when the food of a stop is ready, 0 at a drop-off.
func stopReady(o *simOrder, s engine.StopView) int64 {
	switch s.Action {
	case engine.ActionPickup:
		return o.ready
	case engine.ActionSecondPickup:
		return o.secondReady
	default:
		return 0
	}
}

func eventName(s engine.StopView) string {
	switch s.Action {
	case engine.ActionPickup:
		return engine.EventPickedUp
	case engine.ActionSecondPickup:
		return engine.EventSecondPickedUp
	default:
		return engine.EventDelivered
	}
}

// estimate works out, as the specification describes it, when each order under
// way with a courier will be delivered.
func (w *world) estimate(c *simCourier) map[string]int64 {
	out := map[string]int64{}
	t, from := c.leftAt, c.location
	for _, s := range c.route {
		o := w.orders[s.OrderID]
		to := stopPlace(o, s)
		made := max(t+w.travel(from, to, t), stopReady(o, s), w.highest)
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

func (w *world) key() []string {
	w.keys++
	return []string{"k" + strconv.Itoa(w.keys)}
}

func (w *world) send(ci int, body engine.ReportBody) engine.Response {
	c := w.couriers[ci]
	return w.call(func() engine.Response {
		return w.engine.Report(engine.Call{Token: c.token, Path: "/couriers/" + c.id + "/reports", Keys: w.key()},
			c.id, body, nil)
	})
}

type effects struct {
	Dispatches []engine.DispatchView `json:"dispatches"`
	Routes     []engine.RouteView    `json:"routes"`
	Courier    *engine.CourierView   `json:"courier"`
}

// leave schedules the report of the stop a courier now sets off for. Now and
// then the app has no signal when the courier gets there: the courier waits, and
// the report is sent later, with the time the stop was made. And now and then
// the app reports the stop on the way, by mistake.
func (w *world) leave(ci int, at int64) {
	c := w.couriers[ci]
	c.leftAt = at
	c.leg++
	next := c.route[0]
	o := w.orders[next.OrderID]
	arrive := max(at+w.travel(c.location, stopPlace(o, next), at), stopReady(o, next))
	send := max(arrive, w.now)
	if w.stage >= 3 {
		send = max(arrive+w.day.delay(o.request, next.Action), w.now)
	}
	c.arrives = send
	w.push(event{at: send, kind: evReport, courier: ci, leg: c.leg, stop: next, made: arrive})
	if wrong, into, _ := w.day.mistake(o.request, next.Action); wrong && !c.mistaken[next] && !c.leaving &&
		c.taking == nil && w.stage >= 4 {
		earliest := max(w.now+1, stopReady(o, next))
		if earliest < arrive {
			when := earliest + int64(into*float64(arrive-earliest))
			w.push(event{at: when, kind: evMistake, courier: ci, leg: c.leg, stop: next})
		}
	}
}

func validRoute(c *simCourier, orders map[string]*simOrder, route []engine.StopView) bool {
	need := map[engine.StopView]bool{}
	for _, id := range c.held {
		o := orders[id]
		if !o.first {
			need[engine.StopView{OrderID: id, Action: engine.ActionPickup}] = true
		}
		if o.two && !o.other {
			need[engine.StopView{OrderID: id, Action: engine.ActionSecondPickup}] = true
		}
		need[engine.StopView{OrderID: id, Action: engine.ActionDropoff}] = true
	}
	if len(route) != len(need) {
		return false
	}
	seen := map[engine.StopView]bool{}
	for _, s := range route {
		if !need[s] || seen[s] {
			return false
		}
		if s.Action == engine.ActionDropoff {
			for _, action := range []string{engine.ActionPickup, engine.ActionSecondPickup} {
				pickup := engine.StopView{OrderID: s.OrderID, Action: action}
				if need[pickup] && !seen[pickup] {
					return false
				}
			}
		}
		seen[s] = true
	}
	return true
}

// apply checks the dispatches and routes of a successful response and does what
// the courier apps do with them. reporter is the courier whose report this
// answers and that has not left yet, or -1. The reporter leaves only if go is set.
func (w *world) apply(at int64, body []byte, reporter int, leaves bool) error {
	var fx effects
	if err := json.Unmarshal(body, &fx); err != nil {
		return err
	}
	if fx.Dispatches == nil || fx.Routes == nil && w.stage >= 2 {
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
		case c.offline:
			return fmt.Errorf("at %d: courier %s is dispatched to although offline", at, d.CourierID)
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
		o.history = append(o.history, mark{markDispatched, at, c.id})
		delete(w.waiting, d.OrderID)
		c.held = append(c.held, d.OrderID)
		c.route = append(c.route, engine.StopView{OrderID: d.OrderID, Action: engine.ActionPickup})
		if o.two {
			c.route = append(c.route, engine.StopView{OrderID: d.OrderID, Action: engine.ActionSecondPickup})
		}
		c.route = append(c.route, engine.StopView{OrderID: d.OrderID, Action: engine.ActionDropoff})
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
	if reporter >= 0 && leaves && len(w.couriers[reporter].route) > 0 {
		w.leave(reporter, at)
	}
	if fx.Courier != nil && w.stage >= 2 {
		ci := w.index[fx.Courier.CourierID]
		c := w.couriers[ci]
		if !slices.Equal(fx.Courier.Route, c.route) || !slices.Equal(fx.Courier.OrderIDs, c.held) ||
			fx.Courier.Capacity != c.capacity || fx.Courier.Offline != c.offline ||
			fx.Courier.Location != c.location || (fx.Courier.Shift == nil) != (c.shift == nil) ||
			c.shift != nil && *fx.Courier.Shift != *c.shift {
			return fmt.Errorf("at %d: courier record %s disagrees with the app: %v %v", at, body, c.route, c.held)
		}
	}
	for _, c := range w.couriers {
		if len(c.held) > 0 || c.offline || !c.onShift(at) {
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
	if w.stage < 3 {
		return nil
	}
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

// arrive applies the report of a stop to the courier app's own account: the leg
// is shared by the orders on board, then the stop leaves the route. It returns
// what an undo would need.
func (w *world) arrive(ci int, stop engine.StopView, made int64) (*undo, error) {
	c := w.couriers[ci]
	if len(c.route) == 0 || c.route[0] != stop {
		return nil, fmt.Errorf("courier %s reached %v but its route is %v", c.id, stop, c.route)
	}
	o := w.orders[stop.OrderID]
	here := stopPlace(o, stop)
	back := &undo{stop: stop, location: c.location, held: slices.Clone(c.held), pay: map[string]int64{}}
	var onBoard []*simOrder
	for _, id := range c.held {
		if w.orders[id].onBoard() {
			onBoard = append(onBoard, w.orders[id])
		}
	}
	for _, x := range onBoard {
		share := 10 * model.Blocks(c.location, here) / int64(len(onBoard))
		x.pay += share
		back.pay[x.id] = share
		x.shared = x.shared || len(onBoard) > 1
	}
	c.location = here
	c.route = c.route[1:]
	switch stop.Action {
	case engine.ActionPickup:
		o.first = true
		o.history = append(o.history, mark{markPickedUp, made, c.id})
	case engine.ActionSecondPickup:
		o.other = true
		o.history = append(o.history, mark{markSecondPickedUp, made, c.id})
	default:
		o.delivered, o.deliveredAt = true, made
		o.history = append(o.history, mark{markDelivered, made, c.id})
		c.held = slices.DeleteFunc(c.held, func(id string) bool { return id == stop.OrderID })
		w.fees[stop.OrderID] = min(600+o.pay, o.price-o.price*70/100)
	}
	back.kept = len(c.held)
	c.last, c.reported = back, made
	c.reports++
	return back, nil
}

// giveBack is the app's account of orders going back to placed.
func (w *world) giveBack(ci int, ids []string) {
	c := w.couriers[ci]
	gone := func(id string) bool { return slices.Contains(ids, id) }
	for _, id := range ids {
		o := w.orders[id]
		o.history = append(o.history, mark{markReturned, w.highest, c.id})
		w.waiting[id] = o
		w.result.Returned++
	}
	c.held = slices.DeleteFunc(c.held, gone)
	c.route = slices.DeleteFunc(c.route, func(s engine.StopView) bool { return gone(s.OrderID) })
}

// report sends the report of a stop the courier has made.
func (w *world) report(ev event) error {
	c := w.couriers[ev.courier]
	// An app does not report another stop before it has corrected a mistake.
	if c.taking != nil {
		return w.takeBack(ev.courier, max(ev.at, w.highest))
	}
	if _, err := w.arrive(ev.courier, ev.stop, ev.made); err != nil {
		return fmt.Errorf("at %d: %w", ev.at, err)
	}
	resp := w.send(ev.courier, engine.ReportBody{Event: eventName(ev.stop), OrderID: ev.stop.OrderID, At: ev.made})
	if resp.Status != 200 {
		return fmt.Errorf("at %d: report %v made at %d: %d %s", ev.at, ev.stop, ev.made, resp.Status, resp.Body)
	}
	if ev.made < w.highest {
		w.result.Late++
	}
	w.highest = max(w.highest, ev.made)
	stops := c.leaving
	if err := w.apply(w.highest, resp.Body, ev.courier, !stops); err != nil {
		return err
	}
	if stops {
		return w.goOffline(ev.courier, max(w.highest, w.now))
	}
	return nil
}

// goOffline sends the courier's offline report: it keeps the orders it has
// picked something up for and gives back the others.
func (w *world) goOffline(ci int, at int64) error {
	c := w.couriers[ci]
	c.leaving, c.offline = false, true
	c.last, c.reported = nil, at
	w.highest = at
	var back []string
	for _, id := range c.held {
		if !w.orders[id].onBoard() {
			back = append(back, id)
		}
	}
	w.giveBack(ci, back)
	w.result.Offline++
	resp := w.send(ci, engine.ReportBody{Event: engine.EventOffline, At: at})
	if resp.Status != 200 {
		return fmt.Errorf("at %d: offline %s: %d %s", at, c.id, resp.Status, resp.Body)
	}
	c.leg++ // whatever it was heading to, it sets out again
	return w.apply(at, resp.Body, ci, true)
}

// mistake sends the report of a stop the courier is still on its way to.
func (w *world) mistake(ev event) error {
	c := w.couriers[ev.courier]
	if ev.leg != c.leg || c.offline && len(c.route) == 0 || c.leaving || ev.at < w.highest {
		return nil
	}
	resp := w.send(ev.courier, engine.ReportBody{Event: eventName(ev.stop), OrderID: ev.stop.OrderID, At: ev.at})
	if resp.Status != 200 {
		return fmt.Errorf("at %d: early report %v: %d %s", ev.at, ev.stop, resp.Status, resp.Body)
	}
	back, err := w.arrive(ev.courier, ev.stop, ev.at)
	if err != nil {
		return err
	}
	c.mistaken[ev.stop] = true
	c.taking = back
	w.highest = ev.at
	_, _, until := w.day.mistake(w.orders[ev.stop.OrderID].request, ev.stop.Action)
	c.leg++ // the courier did not in fact arrive
	if err := w.apply(ev.at, resp.Body, ev.courier, true); err != nil {
		return err
	}
	// The report is taken back soon after, at the latest when the courier would
	// report another stop.
	c.mistakes++
	w.push(event{at: ev.at + until, kind: evUndo, courier: ev.courier, leg: c.mistakes})
	return nil
}

// takeBack sends the undo of the courier's last report and puts the app's account
// back as it was.
func (w *world) takeBack(ci int, at int64) error {
	c := w.couriers[ci]
	back := c.taking
	c.taking, c.last, c.reported = nil, nil, at
	w.highest = at
	since := slices.Clone(c.held[min(back.kept, len(c.held)):])
	w.giveBack(ci, since)
	o := w.orders[back.stop.OrderID]
	undone := -1
	switch back.stop.Action {
	case engine.ActionPickup:
		o.first, undone = false, markPickedUp
	case engine.ActionSecondPickup:
		o.other, undone = false, markSecondPickedUp
	default:
		o.delivered, o.deliveredAt, undone = false, 0, markDelivered
		delete(w.fees, o.id)
		c.held = slices.Insert(c.held, slices.Index(back.held, o.id), o.id)
	}
	// The stop was never made.
	for i := len(o.history) - 1; i >= 0; i-- {
		if o.history[i].kind == undone {
			o.history = slices.Delete(o.history, i, i+1)
			break
		}
	}
	for id, share := range back.pay {
		w.orders[id].pay -= share
	}
	c.location = back.location
	c.route = append([]engine.StopView{back.stop}, c.route...)
	w.result.Undone++
	resp := w.send(ci, engine.ReportBody{Event: engine.EventUndo, OrderID: back.stop.OrderID, At: at})
	if resp.Status != 200 {
		return fmt.Errorf("at %d: undo %v by %s: %d %s", at, back.stop, c.id, resp.Status, resp.Body)
	}
	c.leg++
	// The courier is on its way to the stop again, so the response must keep it
	// first; it sets out at once.
	var fx effects
	if err := json.Unmarshal(resp.Body, &fx); err != nil {
		return err
	}
	if err := w.apply(at, resp.Body, -1, false); err != nil {
		return err
	}
	if len(c.route) == 0 || c.route[0] != back.stop {
		return fmt.Errorf("at %d: after the undo %s heads for %v, not %v", at, c.id, c.route, back.stop)
	}
	w.leave(ci, at)
	return nil
}

// place offers an order to the service and checks the order it accepts.
func (w *world) place(ev event) error {
	req := w.day.Orders[ev.request]
	req.Scheduled = req.Scheduled && w.stage >= 3
	req.Two = req.Two && w.stage >= 4
	restaurant := w.day.Reset.Restaurants[req.Restaurant]
	body := engine.PlaceOrderBody{RestaurantID: restaurant.ID, Dropoff: req.Dropoff, Price: req.Price, At: ev.at}
	ready := ev.at + restaurant.PrepSeconds
	var second model.Restaurant
	var secondReady int64
	if req.Two {
		second = w.day.Reset.Restaurants[req.Second]
		body.SecondRestaurantID = &second.ID
		secondReady = ev.at + second.PrepSeconds
	}
	if req.Scheduled {
		ready += req.Ahead
		wanted := ready
		body.ScheduledFor = &wanted
		if req.Two {
			secondReady = ready
		}
	}
	resp := w.call(func() engine.Response {
		return w.engine.PlaceOrder(engine.Call{Token: "tu1", Path: "/orders", Keys: w.key()}, body, nil)
	})
	switch resp.Status {
	case 409:
		return nil
	case 201:
	default:
		return fmt.Errorf("at %d: place: %d %s", ev.at, resp.Status, resp.Body)
	}
	var placed struct {
		Order engine.OrderView `json:"order"`
	}
	if err := json.Unmarshal(resp.Body, &placed); err != nil {
		return err
	}
	promised := ready + w.travel(restaurant.Location, req.Dropoff, ready) + model.PromiseSlack
	if req.Two {
		both := max(ready, secondReady)
		promised = both + w.travel(restaurant.Location, second.Location, both) +
			w.travel(second.Location, req.Dropoff, both) + model.PromiseSlack
	}
	v := placed.Order
	if v.ReadyAt != ready || v.PromisedBy != promised || (v.ScheduledFor != nil) != req.Scheduled ||
		(v.SecondReadyAt != nil) != req.Two || req.Two && *v.SecondReadyAt != secondReady {
		return fmt.Errorf("at %d: order times %s, want ready %d, second %d, promised %d",
			ev.at, resp.Body, ready, secondReady, promised)
	}
	o := &simOrder{
		id: v.OrderID, request: ev.request, pickup: restaurant.Location, dropoff: req.Dropoff, price: req.Price,
		two: req.Two, second: second.Location, secondReady: secondReady,
		placed: ev.at, ready: ready, promisedBy: promised,
	}
	w.orders[o.id] = o
	w.waiting[o.id] = o
	w.ids = append(w.ids, o.id)
	w.result.Accepted++
	w.highest = ev.at
	if req.CancelIn > 0 {
		w.push(event{at: ev.at + req.CancelIn, kind: evCancel, order: o.id})
	}
	if err := w.apply(ev.at, resp.Body, -1, false); err != nil {
		return err
	}
	return w.checkEstimate(&placed.Order)
}

// cancel has the customer of an order try to cancel it.
func (w *world) cancel(ev event) error {
	o := w.orders[ev.order]
	_, waiting := w.waiting[o.id]
	resp := w.call(func() engine.Response {
		return w.engine.Cancel(engine.Call{Token: "tu1", Path: "/orders/" + o.id + "/cancel", Keys: w.key()},
			o.id, engine.CancelBody{At: ev.at}, nil)
	})
	want := 409
	if waiting {
		want = 200
	}
	if resp.Status != want {
		return fmt.Errorf("at %d: cancel %s: %d %s, want %d", ev.at, o.id, resp.Status, resp.Body, want)
	}
	if !waiting {
		return nil
	}
	o.cancelled = true
	o.history = append(o.history, mark{markCancelled, ev.at, ""})
	delete(w.waiting, o.id)
	w.result.Cancelled++
	w.highest = ev.at
	return w.apply(ev.at, resp.Body, -1, false)
}

// Run plays a day under a policy.
func Run(day Day, policy model.Policy) (Result, error) {
	return RunOn(day, engine.NewVolatile(policy))
}

// RunOn plays a day against a service.
func RunOn(day Day, service Service) (Result, error) { return play(day, service, Course{Stage: 4}) }

// RunChecked plays a day like RunOn, also compares the estimates of all orders
// under way with the courier apps' own at every verify-th tick, and at the end of
// the day reads the past and compares it with their record.
func RunChecked(day Day, service Service, verify int) (Result, error) {
	return play(day, service, Course{Stage: 4, Verify: verify})
}

func play(day Day, service Service, course Course) (Result, error) {
	w := &world{
		verify:  course.Verify,
		stage:   course.Stage,
		moves:   slices.Clone(course.Moves),
		ticked:  course.Ticked,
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
			mistaken: map[engine.StopView]bool{},
		})
	}
	var last int64
	for i, o := range day.Orders {
		w.push(event{at: o.At, kind: evOrder, request: i})
		w.result.Offered += o.Price
		last = max(last, o.At)
	}
	for i, at := range day.Offline {
		if at > 0 {
			w.push(event{at: at, kind: evOffline, courier: i})
		}
	}
	w.result.Orders = len(day.Orders)
	w.push(event{at: 0, kind: evTick})

	var now int64
	for w.queue.Len() > 0 {
		ev := heap.Pop(&w.queue).(event)
		now, w.now = ev.at, ev.at
		var err error
		switch ev.kind {
		case evReport:
			if ev.leg == w.couriers[ev.courier].leg {
				err = w.report(ev)
			}
		case evMistake:
			err = w.mistake(ev)
		case evUndo:
			if c := w.couriers[ev.courier]; c.taking != nil && ev.leg == c.mistakes {
				err = w.takeBack(ev.courier, max(ev.at, w.highest))
			}
		case evOffline:
			switch c := w.couriers[ev.courier]; {
			case c.taking != nil || w.stage < 4:
				w.push(event{at: ev.at + 60, kind: evOffline, courier: ev.courier})
			case len(c.route) == 0:
				err = w.goOffline(ev.courier, max(ev.at, w.highest))
			default:
				c.leaving = true // after the next report, before leaving again
			}
		case evOrder:
			err = w.place(ev)
		case evCancel:
			if w.stage >= 4 {
				err = w.cancel(ev)
			}
		case evTick:
			if err = w.move(ev.at); err == nil {
				err = w.tick(ev.at, last)
			}
		}
		if err != nil {
			return w.result, err
		}
	}
	return w.finish(now)
}

func (w *world) tick(at, last int64) error {
	resp := w.call(func() engine.Response {
		return w.engine.Tick(engine.Call{Token: "ops", Path: "/ticks", Keys: w.key()}, engine.TickBody{At: at}, nil)
	})
	if resp.Status != 200 {
		return fmt.Errorf("at %d: tick: %d %s", at, resp.Status, resp.Body)
	}
	w.highest = at
	if err := w.apply(at, resp.Body, -1, false); err != nil {
		return err
	}
	if w.ticked != nil {
		if err := w.ticked(w.stage, at); err != nil {
			return err
		}
	}
	if w.ticks++; w.verify > 0 && w.ticks%w.verify == 0 && w.stage >= 3 {
		for _, status := range []model.OrderStatus{model.Dispatched, model.PickedUp} {
			if err := w.checkOrders(status); err != nil {
				return err
			}
		}
	}
	// Ticks go on until nothing is left to happen.
	if at <= last || w.queue.Len() > 0 || len(w.waiting) > 0 && at < last+200000 {
		w.push(event{at: at + 60, kind: evTick})
	}
	return nil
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
		if o.delivered && o.shared {
			r.Shared++
		}
		switch {
		case o.cancelled:
		case o.delivered:
			value += model.DeliveredValue(o.price, o.promisedBy, o.deliveredAt)
		case summary.At > o.promisedBy+model.LateWindow:
			value -= o.price / 2
		}
	}
	if value != summary.Value || summary.Cancelled != r.Cancelled {
		return *r, fmt.Errorf("the summary is %s, the apps value the day at %d with %d cancelled", resp.Body, value, r.Cancelled)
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
			case o.Status == model.Cancelled:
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
	if w.verify > 0 {
		if err := w.checkPast(summary.At); err != nil {
			return *r, err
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
			if !delivered {
				return fmt.Errorf("ledger entry %+v of an order the apps did not deliver", e)
			}
			o := w.orders[e.OrderID]
			restaurants := e.Price * 70 / 100
			second := int64(0)
			if o.two {
				second = restaurants / 2
			}
			if e.Courier != want || e.SecondRestaurant != second || e.Restaurant != restaurants-second ||
				(e.SecondRestaurantID != nil) != o.two || restaurants+e.Courier+e.Platform != e.Price {
				return fmt.Errorf("ledger entry %+v: the courier should get %d, the second restaurant %d", e, want, second)
			}
			restaurant, courier, platform = restaurant+restaurants, courier+e.Courier, platform+e.Platform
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
