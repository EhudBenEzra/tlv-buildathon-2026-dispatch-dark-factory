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
	// The optional fields are nil when the body names none. They come last and
	// are left out then, so that a request reads as it did before there were
	// such fields and a repeat of an earlier stage's request is recognised.
	ScheduledFor       *int64  `json:"scheduled_for,omitempty"`
	SecondRestaurantID *string `json:"second_restaurant_id,omitempty"`
}

// command describes one state-changing request for run.
type command struct {
	call    Call
	allowed func(caller) bool
	found   func(caller) *Error // the ids in the path, where the caller check does not settle them
	invalid *Error              // the body's validation failure, if any
	check   func() *Error       // validation that needs the state
	body    any                 // parsed body, the identity of a repeated request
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

func (e *Engine) authenticate(token string) (caller, *Error) {
	if token != "" {
		if c, ok := e.st.tokens[token]; ok {
			return c, nil
		}
	}
	return caller{}, errUnauthenticated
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
	if err == nil && cmd.found != nil {
		err = cmd.found(who)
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

type placeResult struct {
	Order OrderView `json:"order"`
	dispatchResult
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
			if id := body.SecondRestaurantID; id != nil {
				if _, ok := e.st.restaurants[*id]; !ok || *id == body.RestaurantID {
					return Invalid("second_restaurant_id must name another known restaurant")
				}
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
	idx := len(w.Orders)
	w.Orders = append(w.Orders, st.newOrder(idx, who.id, body))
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

// newOrder builds the order a customer asks for. The food is ready after the
// restaurant's preparation time, or when the customer wants it; the promise
// allows for the trips from the first restaurant, past the second if there is
// one, to the customer, at the rate in force once all of it is ready.
func (st *state) newOrder(idx int, customer string, body PlaceOrderBody) model.Order {
	w := &st.world
	rest := &w.Restaurants[st.restaurants[body.RestaurantID]]
	o := model.Order{
		ID:               orderID(idx),
		CustomerID:       customer,
		RestaurantID:     rest.ID,
		Pickup:           rest.Location,
		Dropoff:          body.Dropoff,
		Price:            body.Price,
		Status:           model.Placed,
		PlacedAt:         body.At,
		ReadyAt:          body.At + rest.PrepSeconds,
		Courier:          model.NoIndex,
		DispatchedAt:     model.NoTime,
		PickedUpAt:       model.NoTime,
		SecondPickedUpAt: model.NoTime,
		DeliveredAt:      model.NoTime,
	}
	if body.ScheduledFor != nil {
		o.Scheduled, o.ReadyAt = true, *body.ScheduledFor
	}
	if body.SecondRestaurantID == nil {
		o.PromisedBy = o.ReadyAt + w.Traffic.Travel(o.Pickup, o.Dropoff, o.ReadyAt) + model.PromiseSlack
		return o
	}
	second := &w.Restaurants[st.restaurants[*body.SecondRestaurantID]]
	o.SecondRestaurantID, o.Second = second.ID, second.Location
	o.SecondReadyAt = body.At + second.PrepSeconds
	if o.Scheduled {
		o.SecondReadyAt = o.ReadyAt
	}
	ready := max(o.ReadyAt, o.SecondReadyAt)
	o.PromisedBy = ready + w.Traffic.Travel(o.Pickup, o.Second, ready) +
		w.Traffic.Travel(o.Second, o.Dropoff, ready) + model.PromiseSlack
	return o
}

// TickBody is the body of POST /ticks.
type TickBody struct {
	At int64 `json:"at"`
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

// CancelBody is the body of POST /orders/{order_id}/cancel.
type CancelBody struct {
	At int64 `json:"at"`
}

// Cancel handles POST /orders/{order_id}/cancel.
func (e *Engine) Cancel(call Call, orderID string, body CancelBody, invalid *Error) Response {
	return e.run(command{
		call:    call,
		allowed: func(c caller) bool { return c.role == roleCustomer },
		// Another customer's order is no order to this one.
		found: func(c caller) *Error {
			if i, ok := e.st.orders[orderID]; !ok || e.st.world.Orders[i].CustomerID != c.id {
				return NotFound("no such order")
			}
			return nil
		},
		invalid: invalid,
		body:    body,
		at:      body.At,
		apply: func(_ caller, ch *changes) (Response, *Error) {
			return e.cancel(e.st.orders[orderID], body.At, ch)
		},
	})
}

func (e *Engine) cancel(oi int, at int64, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	o := &w.Orders[oi]
	if o.Status != model.Placed {
		return Response{}, errTooLate
	}
	st.at = at
	o.Status, o.CancelledAt = model.Cancelled, at
	if pos, ok := slices.BinarySearch(w.Pending, oi); ok {
		w.Pending = slices.Delete(w.Pending, pos, pos+1)
	}
	ch.order(oi)
	e.policy.Revise(w, st.at, model.Change{Cancelled: oi, Courier: model.NoIndex})
	done := e.dispatch(model.OnCancel, model.NoIndex, ch)
	return jsonResponse(http.StatusOK, placeResult{st.liveOrderView(oi), done}), nil
}
