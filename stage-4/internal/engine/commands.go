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
	// ScheduledFor is nil when the body names none. It comes last and is left
	// out then, so that a request reads as it did before there was such a field
	// and a repeat of an earlier stage's request is recognised.
	ScheduledFor *int64 `json:"scheduled_for,omitempty"`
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
	Order OrderView `json:"order"`
	dispatchResult
}

type reportResult struct {
	Courier CourierView `json:"courier"`
	dispatchResult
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
	// stale decides the stale_time check where the rule differs from the usual
	// one, an at lower than the highest accepted.
	stale func(caller) bool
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
	stale := cmd.at < st.at
	if cmd.stale != nil {
		stale = cmd.stale(who)
	}
	if stale {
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
			i, ok := e.st.restaurants[body.RestaurantID]
			if !ok {
				return Invalid("unknown restaurant_id")
			}
			if s := body.ScheduledFor; s != nil && *s < body.At+e.st.world.Restaurants[i].PrepSeconds {
				return Invalid("scheduled_for is before the restaurant can have the food ready")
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
	if body.ScheduledFor != nil {
		ready = *body.ScheduledFor
	}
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
		Scheduled:    body.ScheduledFor != nil,
		PromisedBy:   ready + w.Traffic.Travel(rest.Location, body.Dropoff, ready) + model.PromiseSlack,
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
	done := e.dispatch(model.OnPlace, model.NoIndex, ch)
	return jsonResponse(http.StatusCreated, placeResult{st.liveOrderView(idx), done}), nil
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
		stale: func(who caller) bool {
			return e.st.staleReport(who.courier, body)
		},
		apply: func(who caller, ch *changes) (Response, *Error) {
			return e.report(who.courier, body, ch)
		},
	})
}

// staleReport reports whether a courier's report is too old. A report may be
// late, that is, carry an at below the highest accepted: the app had no signal
// when the courier made the stop. It may still not go back behind the courier's
// previous accepted report, nor claim a pickup before the order was dispatched.
func (st *state) staleReport(ci int, body ReportBody) bool {
	if body.At < st.world.Couriers[ci].ReportedAt {
		return true
	}
	if body.Event != EventPickedUp {
		return false
	}
	i, known := st.orders[body.OrderID]
	// An order not dispatched has no dispatch time, which is below every at.
	return known && body.At < st.world.Orders[i].DispatchedAt
}

func (e *Engine) report(ci int, body ReportBody, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	c := &w.Couriers[ci]
	oi := model.NoIndex
	for _, i := range c.Held {
		if w.Orders[i].ID == body.OrderID {
			oi = i
		}
	}
	if oi == model.NoIndex {
		return Response{}, errWrongOrder
	}
	stop := model.Stop{Order: oi, Pickup: body.Event == EventPickedUp}
	if len(c.Route) == 0 || c.Route[0] != stop {
		return Response{}, errWrongState
	}
	o := &w.Orders[oi]
	if stop.Pickup && body.At < o.ReadyAt {
		return Response{}, errNotReady
	}

	here := o.Location(stop.Pickup)
	st.shareLeg(c, here, ch)
	c.Location = here
	// A late report does not lower the highest accepted at, and the courier
	// leaves for its next stop when the response reaches it: at that time.
	st.at = max(st.at, body.At)
	c.LeftAt = st.at
	c.ReportedAt = body.At
	c.Route = slices.Delete(c.Route, 0, 1)
	if plan := w.Plan.Queues[ci]; slices.Contains(plan, stop) {
		w.Plan.Queues[ci] = slices.DeleteFunc(plan, func(s model.Stop) bool { return s == stop })
	}
	if stop.Pickup {
		o.Status = model.PickedUp
		o.PickedUpAt = body.At
	} else {
		o.Status = model.Delivered
		o.DeliveredAt = body.At
		c.Held = slices.DeleteFunc(c.Held, func(i int) bool { return i == oi })
		c.DeliveredCount++
		st.settle(oi, c.ID)
	}
	ch.order(oi)
	ch.courier(ci)
	done := e.dispatch(model.OnReport, ci, ch)
	return jsonResponse(http.StatusOK, reportResult{st.courierView(ci), done}), nil
}

// shareLeg pays the leg that ends at the stop being reported to the orders that
// were on board when the courier left for it.
func (st *state) shareLeg(c *model.Courier, to model.Location, ch *changes) {
	var onBoard []int
	for _, i := range c.Held {
		if st.world.Orders[i].Status == model.PickedUp {
			onBoard = append(onBoard, i)
		}
	}
	if len(onBoard) == 0 {
		return
	}
	share := model.LegShare(c.Location, to, len(onBoard))
	for _, i := range onBoard {
		st.world.Orders[i].Pay += share
		ch.order(i)
	}
}

// settle splits the price of a delivered order and enters it in the ledger.
func (st *state) settle(oi int, courierID string) {
	o := &st.world.Orders[oi]
	rest, fee, platform := model.Split(o.Price, o.Pay)
	st.ledgerPos[o.ID] = len(st.ledger)
	st.ledgerOrder = append(st.ledgerOrder, oi)
	st.ledger = append(st.ledger, model.LedgerEntry{
		OrderID:      o.ID,
		CourierID:    courierID,
		RestaurantID: o.RestaurantID,
		Price:        o.Price,
		Restaurant:   rest,
		Courier:      fee,
		Platform:     platform,
	})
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
			return jsonResponse(http.StatusOK, e.dispatch(model.OnTick, model.NoIndex, ch)), nil
		},
	})
}
