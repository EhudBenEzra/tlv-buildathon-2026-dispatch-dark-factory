// Package sim plays whole days against the engine the way the courier, customer
// and operations apps of the specification would, and checks from the responses
// alone that the dispatch rules hold.
package sim

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"net/url"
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
	Requests  int
	MaxCall   time.Duration // slowest engine call
	TotalCall time.Duration
}

type event struct {
	at      int64
	kind    int // 0 report, 1 order, 2 tick: the order of processing within a second
	seq     int
	courier int
	order   string
	name    string // report event
	request int    // index into Day.Orders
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
	pickup, dropoff   model.Location
	ready, promisedBy int64
	dispatched        bool
}

// Service is what a day is played against.
type Service interface {
	Reset(engine.ResetBody) engine.Response
	PlaceOrder(engine.Call, engine.PlaceOrderBody, *engine.Error) engine.Response
	Report(engine.Call, string, engine.ReportBody, *engine.Error) engine.Response
	Tick(engine.Call, engine.TickBody, *engine.Error) engine.Response
	Summary(token string) engine.Response
	ListOrders(token string, q url.Values, badQuery *engine.Error) engine.Response
	Ledger(token string, q url.Values, badQuery *engine.Error) engine.Response
}

type world struct {
	day      Day
	engine   Service
	queue    events
	seq      int
	idle     []bool
	location []model.Location
	index    map[string]int // courier id to index
	orders   map[string]*simOrder
	waiting  map[string]*simOrder // accepted and undispatched
	result   Result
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

type dispatchList struct {
	Dispatches []engine.DispatchView `json:"dispatches"`
}

// apply checks the dispatches of a successful response and schedules what the
// courier apps do with them.
func (w *world) apply(at int64, body []byte) error {
	var list dispatchList
	if err := json.Unmarshal(body, &list); err != nil {
		return err
	}
	named := map[string]bool{}
	for _, d := range list.Dispatches {
		ci, ok := w.index[d.CourierID]
		o := w.waiting[d.OrderID]
		switch {
		case !ok:
			return fmt.Errorf("at %d: dispatch names unknown courier %s", at, d.CourierID)
		case named["c"+d.CourierID] || named["o"+d.OrderID]:
			return fmt.Errorf("at %d: response names %s or %s twice", at, d.CourierID, d.OrderID)
		case !w.idle[ci]:
			return fmt.Errorf("at %d: courier %s is not idle", at, d.CourierID)
		case o == nil:
			return fmt.Errorf("at %d: order %s is not waiting for dispatch", at, d.OrderID)
		}
		named["c"+d.CourierID], named["o"+d.OrderID] = true, true
		w.idle[ci] = false
		o.dispatched = true
		delete(w.waiting, d.OrderID)
		pickup := max(at+model.Travel(w.location[ci], o.pickup), o.ready)
		deliver := pickup + model.Travel(o.pickup, o.dropoff)
		w.push(event{at: pickup, kind: 0, courier: ci, order: d.OrderID, name: engine.EventPickedUp})
		w.push(event{at: deliver, kind: 0, courier: ci, order: d.OrderID, name: engine.EventDelivered})
	}
	anyIdle := false
	for _, idle := range w.idle {
		anyIdle = anyIdle || idle
	}
	if anyIdle {
		for id, o := range w.waiting {
			if o.promisedBy < at {
				return fmt.Errorf("at %d: a courier is idle while %s is past its promised_by", at, id)
			}
		}
	}
	return nil
}

// Run plays a day under a policy.
func Run(day Day, policy model.Policy) (Result, error) {
	return RunOn(day, engine.NewVolatile(policy))
}

// RunOn plays a day against a service.
func RunOn(day Day, service Service) (Result, error) {
	w := &world{
		day:     day,
		engine:  service,
		index:   map[string]int{},
		orders:  map[string]*simOrder{},
		waiting: map[string]*simOrder{},
	}
	if resp := w.engine.Reset(day.Reset); resp.Status != 204 {
		return w.result, fmt.Errorf("reset: %d %s", resp.Status, resp.Body)
	}
	for i, c := range day.Reset.Couriers {
		w.index[c.ID] = i
		w.idle = append(w.idle, true)
		w.location = append(w.location, c.Location)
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
		now = ev.at
		switch ev.kind {
		case 0:
			c := day.Reset.Couriers[ev.courier]
			reportCount++
			// The courier is idle from the moment it reports the delivery.
			if ev.name == engine.EventDelivered {
				w.idle[ev.courier] = true
				w.location[ev.courier] = w.orders[ev.order].dropoff
			}
			resp := w.call(func() engine.Response {
				return w.engine.Report(
					engine.Call{Token: c.Token, Path: "/couriers/" + c.ID + "/reports", Keys: []string{"r" + strconv.Itoa(reportCount)}},
					c.ID, engine.ReportBody{Event: ev.name, OrderID: ev.order, At: ev.at}, nil)
			})
			if resp.Status != 200 {
				return w.result, fmt.Errorf("at %d: report %s: %d %s", ev.at, ev.name, resp.Status, resp.Body)
			}
			if err := w.apply(ev.at, resp.Body); err != nil {
				return w.result, err
			}
		case 1:
			req := day.Orders[ev.request]
			restaurant := day.Reset.Restaurants[req.Restaurant]
			resp := w.call(func() engine.Response {
				return w.engine.PlaceOrder(
					engine.Call{Token: "tu1", Path: "/orders", Keys: []string{"o" + strconv.Itoa(ev.request)}},
					engine.PlaceOrderBody{RestaurantID: restaurant.ID, Dropoff: req.Dropoff, Price: req.Price, At: ev.at}, nil)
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
				o := &simOrder{
					pickup: restaurant.Location, dropoff: req.Dropoff,
					ready: placed.Order.ReadyAt, promisedBy: placed.Order.PromisedBy,
				}
				w.orders[placed.Order.OrderID] = o
				w.waiting[placed.Order.OrderID] = o
				w.result.Accepted++
				if err := w.apply(ev.at, resp.Body); err != nil {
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
			if err := w.apply(ev.at, resp.Body); err != nil {
				return w.result, err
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
	resp := w.engine.Summary("ops")
	var summary engine.SummaryView
	if err := json.Unmarshal(resp.Body, &summary); err != nil {
		return w.result, err
	}
	r := &w.result
	r.Value = summary.Value
	r.Delivered = summary.Delivered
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
	if summary.RestaurantTotal+summary.CourierTotal+summary.PlatformTotal != w.deliveredPrices() {
		return *r, fmt.Errorf("ledger totals do not add up to the delivered prices")
	}
	return *r, nil
}

func (w *world) deliveredPrices() int64 {
	var total int64
	after := ""
	for {
		resp := w.engine.Ledger("ops", page(after), nil)
		var list struct {
			Entries []model.LedgerEntry `json:"entries"`
			HasMore bool                `json:"has_more"`
		}
		if err := json.Unmarshal(resp.Body, &list); err != nil {
			return -1
		}
		for _, e := range list.Entries {
			total += e.Price
			after = e.OrderID
		}
		if !list.HasMore {
			return total
		}
	}
}
