package engine

import (
	"encoding/json"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"unicode/utf8"

	"dispatch/internal/model"
)

const maxKeyLength = 200

// Call is what every authenticated request carries besides its body.
type Call struct {
	Token string   // bearer token, empty when absent
	Path  string   // request path
	Keys  []string // values of the Idempotency-Key header
}

// PlaceOrderBody is the body of POST /orders.
type PlaceOrderBody struct {
	RestaurantID string         `json:"restaurant_id"`
	Dropoff      model.Location `json:"dropoff"`
	Price        int64          `json:"price"`
	At           int64          `json:"at"`
}

// Report events.
const (
	EventPickedUp  = "picked_up"
	EventDelivered = "delivered"
)

// ReportBody is the body of a courier report.
type ReportBody struct {
	Event   string `json:"event"`
	OrderID string `json:"order_id"`
	At      int64  `json:"at"`
}

// TickBody is the body of POST /ticks.
type TickBody struct {
	At int64 `json:"at"`
}

type placeResult struct {
	Order      OrderView      `json:"order"`
	Dispatches []DispatchView `json:"dispatches"`
}

type reportResult struct {
	Courier    CourierView    `json:"courier"`
	Dispatches []DispatchView `json:"dispatches"`
}

type tickResult struct {
	Dispatches []DispatchView `json:"dispatches"`
}

func (e *Engine) authenticate(token string) (caller, *Error) {
	if token != "" {
		if c, ok := e.st.tokens[token]; ok {
			return c, nil
		}
	}
	return caller{}, errUnauthenticated
}

// command describes one state-changing request for run.
type command struct {
	call    Call
	allowed func(caller) bool
	invalid *Error        // the body's validation failure, if any
	check   func() *Error // validation that needs the state
	body    any           // parsed body, the identity of a repeated request
	at      int64
	// apply performs the request at time at. It either changes the state and
	// returns the success response, or changes nothing and returns a refusal.
	apply func(caller, *changes) (Response, *Error)
}

// run applies the checks in the order of the specification: token, caller, path,
// body, repeated key, stale time, state.
func (e *Engine) run(cmd command) Response {
	resp, seq := e.locked(cmd)
	e.wait(seq)
	return resp
}

func (e *Engine) locked(cmd command) (Response, uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// A panic here could leave the state half changed and unjournalled. Stopping
	// is the only safe answer: a restart recovers what is on disk.
	defer func() {
		if p := recover(); p != nil {
			log.Fatalf("engine: panic while applying a request: %v\n%s", p, debug.Stack())
		}
	}()
	st := e.st

	who, err := e.authenticate(cmd.call.Token)
	if err == nil && !cmd.allowed(who) {
		err = errForbidden
	}
	if err == nil {
		err = cmd.invalid
	}
	if err == nil && !validKey(cmd.call.Keys) {
		err = Invalid("the Idempotency-Key header must hold 1 to 200 characters")
	}
	if err == nil && cmd.check != nil {
		err = cmd.check()
	}
	if err != nil {
		return ErrorResponse(err), e.seq()
	}

	canonical, jsonErr := json.Marshal(cmd.body)
	if jsonErr != nil {
		panic("encode request: " + jsonErr.Error())
	}
	key := idemKey{who.scope(), cmd.call.Keys[0]}
	if prior, ok := st.replies[key]; ok {
		if prior.Path != cmd.call.Path || prior.Request != string(canonical) {
			return ErrorResponse(errKeyReuse), e.seq()
		}
		return Response{Status: prior.Status, Body: []byte(prior.Response)}, e.seq()
	}

	ch := &changes{ledger: len(st.ledger), samples: st.world.Plan.Stats.Total}
	var resp Response
	if cmd.at < st.at {
		resp = ErrorResponse(errStaleTime)
	} else if ok, refusal := cmd.apply(who, ch); refusal != nil {
		resp = ErrorResponse(refusal)
	} else {
		resp = ok
	}

	// Every response from here on is final: remember it under the key.
	reply := &idemRecord{
		Scope:    key.scope,
		Key:      []byte(key.key),
		Path:     cmd.call.Path,
		Request:  string(canonical),
		Status:   resp.Status,
		Response: string(resp.Body),
	}
	st.replies[key] = reply
	st.replyList = append(st.replyList, reply)
	e.persist(ch, reply)
	return resp, e.seq()
}

func validKey(keys []string) bool {
	if len(keys) != 1 {
		return false
	}
	n := utf8.RuneCountInString(keys[0])
	return n >= 1 && n <= maxKeyLength
}

// PlaceOrder handles POST /orders. invalid is the validation failure of the body,
// in which case body is ignored.
func (e *Engine) PlaceOrder(call Call, body PlaceOrderBody, invalid *Error) Response {
	return e.run(command{
		call:    call,
		allowed: func(c caller) bool { return c.role == roleCustomer },
		invalid: invalid,
		check: func() *Error {
			if _, ok := e.st.restaurants[body.RestaurantID]; !ok {
				return Invalid("unknown restaurant_id")
			}
			return nil
		},
		body: body,
		at:   body.At,
		apply: func(who caller, ch *changes) (Response, *Error) {
			return e.place(who, body, ch)
		},
	})
}

func (e *Engine) place(who caller, body PlaceOrderBody, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	rest := &w.Restaurants[st.restaurants[body.RestaurantID]]
	idx := len(w.Orders)
	ready := body.At + rest.PrepSeconds
	w.Orders = append(w.Orders, model.Order{
		ID:           orderID(idx),
		CustomerID:   who.id,
		RestaurantID: rest.ID,
		Pickup:       rest.Location,
		Dropoff:      body.Dropoff,
		Price:        body.Price,
		Status:       model.Placed,
		PlacedAt:     body.At,
		ReadyAt:      ready,
		PromisedBy:   ready + model.Travel(rest.Location, body.Dropoff) + model.PromiseSlack,
		Courier:      model.NoIndex,
		DispatchedAt: model.NoTime,
		PickedUpAt:   model.NoTime,
		DeliveredAt:  model.NoTime,
	})
	if !e.policy.Admit(w, body.At, idx) {
		w.Orders = w.Orders[:idx]
		return Response{}, errNoCapacity
	}
	w.Pending = append(w.Pending, idx)
	st.orders[w.Orders[idx].ID] = idx
	ch.order(idx)
	st.at = body.At
	dispatches := e.dispatch(model.OnPlace, ch)
	return jsonResponse(http.StatusCreated, placeResult{st.orderView(idx), dispatches}), nil
}

// Report handles POST /couriers/{courier_id}/reports.
func (e *Engine) Report(call Call, courierID string, body ReportBody, invalid *Error) Response {
	return e.run(command{
		call: call,
		// A courier may only report for itself, so for any caller that passes
		// this check the courier in the path exists.
		allowed: func(c caller) bool { return c.role == roleCourier && c.id == courierID },
		invalid: invalid,
		body:    body,
		at:      body.At,
		apply: func(who caller, ch *changes) (Response, *Error) {
			return e.report(who.courier, body, ch)
		},
	})
}

func (e *Engine) report(ci int, body ReportBody, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	c := &w.Couriers[ci]
	oi := c.Order
	if oi == model.NoIndex || w.Orders[oi].ID != body.OrderID {
		return Response{}, errWrongOrder
	}
	o := &w.Orders[oi]
	switch body.Event {
	case EventPickedUp:
		if c.Status != model.ToPickup {
			return Response{}, errWrongState
		}
		if body.At < o.ReadyAt {
			return Response{}, errNotReady
		}
		o.Status = model.PickedUp
		o.PickedUpAt = body.At
		c.Status = model.ToDropoff
		c.Location = o.Pickup
	case EventDelivered:
		if c.Status != model.ToDropoff {
			return Response{}, errWrongState
		}
		o.Status = model.Delivered
		o.DeliveredAt = body.At
		c.Status = model.Idle
		c.Order = model.NoIndex
		c.Location = o.Dropoff
		c.DeliveredCount++
		rest, fee, platform := model.Split(o.Price, o.Pickup, o.Dropoff)
		st.ledgerPos[o.ID] = len(st.ledger)
		st.ledger = append(st.ledger, model.LedgerEntry{
			OrderID:      o.ID,
			CourierID:    c.ID,
			RestaurantID: o.RestaurantID,
			Price:        o.Price,
			Restaurant:   rest,
			Courier:      fee,
			Platform:     platform,
		})
	}
	ch.order(oi)
	ch.courier(ci)
	st.at = body.At
	dispatches := e.dispatch(model.OnReport, ch)
	return jsonResponse(http.StatusOK, reportResult{st.courierView(ci), dispatches}), nil
}

// Tick handles POST /ticks.
func (e *Engine) Tick(call Call, body TickBody, invalid *Error) Response {
	return e.run(command{
		call:    call,
		allowed: func(c caller) bool { return c.role == roleOps },
		invalid: invalid,
		body:    body,
		at:      body.At,
		apply: func(_ caller, ch *changes) (Response, *Error) {
			e.st.at = body.At
			dispatches := e.dispatch(model.OnTick, ch)
			return jsonResponse(http.StatusOK, tickResult{dispatches}), nil
		},
	})
}

// dispatch issues the dispatches of the current request: what the policy chooses,
// followed by whatever is still needed so that no courier stays idle while an
// order is undispatched past its promised_by.
func (e *Engine) dispatch(trigger model.Trigger, ch *changes) []DispatchView {
	st := e.st
	out := []DispatchView{}
	for _, a := range e.policy.Dispatch(&st.world, st.at, trigger) {
		if st.assign(a, ch) {
			out = append(out, DispatchView{st.world.Couriers[a.Courier].ID, st.world.Orders[a.Order].ID})
		}
	}
	for _, a := range st.overdueAssignments() {
		if st.assign(a, ch) {
			out = append(out, DispatchView{st.world.Couriers[a.Courier].ID, st.world.Orders[a.Order].ID})
		}
	}
	return out
}

// assign dispatches an order if the courier is idle and the order undispatched,
// and reports whether it did. This is the only place a dispatch happens.
func (st *state) assign(a model.Assignment, ch *changes) bool {
	w := &st.world
	if a.Courier < 0 || a.Courier >= len(w.Couriers) {
		return false
	}
	pos, pending := slices.BinarySearch(w.Pending, a.Order)
	c := &w.Couriers[a.Courier]
	if !pending || c.Status != model.Idle {
		return false
	}
	o := &w.Orders[a.Order]
	o.Status = model.Dispatched
	o.Courier = a.Courier
	o.DispatchedAt = st.at
	c.Status = model.ToPickup
	c.Order = a.Order
	w.Pending = slices.Delete(w.Pending, pos, pos+1)
	for i, q := range w.Plan.Queues {
		if k := slices.Index(q, a.Order); k >= 0 {
			w.Plan.Queues[i] = slices.Delete(q, k, k+1)
		}
	}
	ch.order(a.Order)
	ch.courier(a.Courier)
	return true
}

// overdueAssignments pairs every order that is past its promised_by with an idle
// courier, nearest first, for as long as idle couriers last. A policy normally
// leaves nothing to do here; this makes the rule independent of the policy.
func (st *state) overdueAssignments() []model.Assignment {
	w := &st.world
	var out []model.Assignment
	var used map[int]bool
	for _, oi := range w.Pending {
		o := &w.Orders[oi]
		if o.PromisedBy >= st.at {
			continue
		}
		best := model.NoIndex
		var bestDist int64
		for ci := range w.Couriers {
			if w.Couriers[ci].Status != model.Idle || used[ci] {
				continue
			}
			d := model.Travel(w.Couriers[ci].Location, o.Pickup)
			if best == model.NoIndex || d < bestDist {
				best, bestDist = ci, d
			}
		}
		if best == model.NoIndex {
			break
		}
		if used == nil {
			used = make(map[int]bool)
		}
		used[best] = true
		out = append(out, model.Assignment{Courier: best, Order: oi})
	}
	return out
}
