package engine

import (
	"net/http"
	"slices"

	"dispatch/internal/model"
)

// Report events: the three stops of an order, a courier's end of work, and the
// taking back of the report of a stop.
const (
	EventPickedUp       = "picked_up"
	EventSecondPickedUp = "second_picked_up"
	EventDelivered      = "delivered"
	EventOffline        = "offline"
	EventUndo           = "undo"
)

// ReportBody is the body of a courier report. An offline report names no order.
type ReportBody struct {
	Event   string `json:"event"`
	OrderID string `json:"order_id"`
	At      int64  `json:"at"`
}

// offlineRequest identifies a repeat of an offline report.
type offlineRequest struct {
	Event string `json:"event"`
	At    int64  `json:"at"`
}

type reportResult struct {
	Courier CourierView `json:"courier"`
	dispatchResult
}

// Report handles POST /couriers/{courier_id}/reports.
func (e *Engine) Report(call Call, courierID string, body ReportBody, invalid *Error) Response {
	cmd := command{
		call: call,
		// A courier may only report for itself, so for any caller that passes
		// this check the courier in the path exists.
		allowed: func(c caller) bool { return c.role == roleCourier && c.id == courierID },
		invalid: invalid,
		body:    body,
		at:      body.At,
	}
	switch body.Event {
	case EventOffline:
		cmd.body = offlineRequest{body.Event, body.At}
		cmd.apply = func(who caller, ch *changes) (Response, *Error) {
			return e.offline(who.courier, body.At, ch)
		}
	case EventUndo:
		cmd.apply = func(who caller, ch *changes) (Response, *Error) {
			return e.undo(who.courier, body, ch)
		}
	default:
		// Only the report of a stop may be late.
		cmd.stale = func(who caller) bool { return e.st.staleReport(who.courier, body) }
		cmd.apply = func(who caller, ch *changes) (Response, *Error) {
			return e.stop(who.courier, body, ch)
		}
	}
	return e.run(cmd)
}

// staleReport reports whether the report of a stop is too old. It may be late,
// that is, carry an at below the highest accepted: the app had no signal when the
// courier made the stop. It may still not go back behind the courier's previous
// accepted report, of any kind, nor claim a pickup before the order was
// dispatched.
func (st *state) staleReport(ci int, body ReportBody) bool {
	if body.At < st.world.Couriers[ci].ReportedAt {
		return true
	}
	if body.Event == EventDelivered {
		return false
	}
	i, known := st.orders[body.OrderID]
	// An order not dispatched has no dispatch time, which is below every at.
	return known && body.At < st.world.Orders[i].DispatchedAt
}

// held is the index of the order with the given id among those the courier holds.
func (st *state) held(c *model.Courier, id string) (int, bool) {
	if i, ok := st.orders[id]; ok && slices.Contains(c.Held, i) {
		return i, true
	}
	return model.NoIndex, false
}

// stop applies the report of a stop made.
func (e *Engine) stop(ci int, body ReportBody, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	c := &w.Couriers[ci]
	oi, ok := st.held(c, body.OrderID)
	if !ok {
		return Response{}, errWrongOrder
	}
	stop := model.DropoffStop(oi)
	switch body.Event {
	case EventPickedUp:
		stop = model.PickupStop(oi)
	case EventSecondPickedUp:
		stop = model.SecondPickupStop(oi)
	}
	if len(c.Route) == 0 || c.Route[0] != stop {
		return Response{}, errWrongState
	}
	o := &w.Orders[oi]
	if stop.Pickup && body.At < o.Ready(stop) {
		return Response{}, errNotReady
	}

	taken := &model.Report{Stop: stop, From: c.Location}
	here := o.Place(stop)
	taken.Pay = st.shareLeg(c, here, ch)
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
	switch {
	case !stop.Pickup:
		o.Status, o.DeliveredAt = model.Delivered, body.At
		taken.Place = slices.Index(c.Held, oi)
		c.Held = slices.Delete(c.Held, taken.Place, taken.Place+1)
		c.DeliveredCount++
		st.settle(oi, c.ID)
	case stop.Second:
		o.SecondPickedUpAt = body.At
	default:
		o.PickedUpAt = body.At
	}
	if stop.Pickup && o.Collected() {
		o.Status = model.PickedUp
	}
	taken.Held = len(c.Held)
	c.Last = taken
	ch.order(oi)
	ch.courier(ci)
	done := e.dispatch(model.OnReport, ci, ch)
	return jsonResponse(http.StatusOK, reportResult{st.courierView(ci), done}), nil
}

// shareLeg pays the leg that ends at the stop being reported to the orders that
// were on board when the courier left for it, and says what each received.
func (st *state) shareLeg(c *model.Courier, to model.Location, ch *changes) []model.Share {
	var onBoard []int
	for _, i := range c.Held {
		if st.world.Orders[i].OnBoard() {
			onBoard = append(onBoard, i)
		}
	}
	if len(onBoard) == 0 {
		return nil
	}
	amount := model.LegShare(c.Location, to, len(onBoard))
	shares := make([]model.Share, 0, len(onBoard))
	for _, i := range onBoard {
		st.world.Orders[i].Pay += amount
		shares = append(shares, model.Share{Order: i, Amount: amount})
		ch.order(i)
	}
	return shares
}

// settle splits the price of a delivered order and enters it in the ledger.
func (st *state) settle(oi int, courierID string) {
	o := &st.world.Orders[oi]
	restaurants, fee, platform := model.Split(o.Price, o.Pay)
	entry := model.LedgerEntry{
		OrderID:      o.ID,
		CourierID:    courierID,
		RestaurantID: o.RestaurantID,
		Price:        o.Price,
		Restaurant:   restaurants,
		Courier:      fee,
		Platform:     platform,
	}
	if o.HasSecond() {
		id := o.SecondRestaurantID
		entry.SecondRestaurantID = &id
		entry.SecondRestaurant = model.SecondPart(restaurants)
		entry.Restaurant -= entry.SecondRestaurant
	}
	st.ledgerPos[o.ID] = len(st.ledger)
	st.ledgerOrder = append(st.ledgerOrder, oi)
	st.ledger = append(st.ledger, entry)
}

// unsettle takes the entry of an order whose delivery is taken back out of the
// ledger. The entries that remain keep their order. Earlier copies of the ledger
// may still be read without the lock, so it is rebuilt rather than changed.
func (st *state) unsettle(oi int, ch *changes) {
	id := st.world.Orders[oi].ID
	at, ok := st.ledgerPos[id]
	if !ok {
		return
	}
	rest := make([]model.LedgerEntry, 0, len(st.ledger)-1)
	st.ledger = append(append(rest, st.ledger[:at]...), st.ledger[at+1:]...)
	st.ledgerOrder = slices.Delete(st.ledgerOrder, at, at+1)
	delete(st.ledgerPos, id)
	for i := at; i < len(st.ledger); i++ {
		st.ledgerPos[st.ledger[i].OrderID] = i
	}
	ch.struck = append(ch.struck, id)
	// What this request appends is what lies beyond the entries it found.
	ch.ledger = min(ch.ledger, len(st.ledger))
}

// offline ends a courier's work: it is given nothing more, and every order it
// holds with nothing picked up goes back to placed. It keeps the rest.
func (e *Engine) offline(ci int, at int64, ch *changes) (Response, *Error) {
	st := e.st
	c := &st.world.Couriers[ci]
	if c.Offline {
		return Response{}, errWrongState
	}
	st.at = at
	c.Offline = true
	c.Last = nil
	c.ReportedAt = at
	// The courier has not left yet; it does when this response reaches it.
	c.LeftAt = at
	var returned []int
	for _, oi := range c.Held {
		if !st.world.Orders[oi].OnBoard() {
			returned = append(returned, oi)
		}
	}
	st.giveBack(ci, returned, ch)
	ch.courier(ci)
	e.policy.Revise(&st.world, st.at, model.Change{Cancelled: model.NoIndex, Courier: ci, Returned: returned})
	done := e.dispatch(model.OnReport, ci, ch, rerouted(ci, returned)...)
	return jsonResponse(http.StatusOK, reportResult{st.courierView(ci), done}), nil
}

// rerouted names a courier whose route a response must carry because orders left
// it.
func rerouted(ci int, returned []int) []int {
	if len(returned) == 0 {
		return nil
	}
	return []int{ci}
}

// giveBack returns orders a courier holds, with nothing picked up, to placed.
// Their stops leave its route, and each remembers that the courier had it until
// now.
func (st *state) giveBack(ci int, orders []int, ch *changes) {
	if len(orders) == 0 {
		return
	}
	w := &st.world
	c := &w.Couriers[ci]
	back := func(i int) bool { return slices.Contains(orders, i) }
	c.Held = slices.DeleteFunc(c.Held, back)
	c.Route = slices.DeleteFunc(c.Route, func(s model.Stop) bool { return back(s.Order) })
	for _, oi := range orders {
		o := &w.Orders[oi]
		// A dispatch given back in the second it was made was never so at the end
		// of any second, so there is nothing of it to read.
		if o.DispatchedAt < st.at {
			o.Past = append(o.Past, model.Spell{Courier: ci, From: o.DispatchedAt, To: st.at})
		}
		o.Status, o.Courier, o.DispatchedAt = model.Placed, model.NoIndex, model.NoTime
		if pos, ok := slices.BinarySearch(w.Pending, oi); !ok {
			w.Pending = slices.Insert(w.Pending, pos, oi)
		}
		ch.order(oi)
	}
}

// undo takes back the courier's last report, which was of a stop it had not in
// fact made: everything the report changed is put back, the orders dispatched to
// the courier since go back to placed, and the courier sets out for the stop
// again from where it was.
func (e *Engine) undo(ci int, body ReportBody, ch *changes) (Response, *Error) {
	st := e.st
	w := &st.world
	c := &w.Couriers[ci]
	last := c.Last
	if last == nil {
		return Response{}, errWrongState
	}
	oi := last.Stop.Order
	o := &w.Orders[oi]
	if o.ID != body.OrderID {
		return Response{}, errWrongOrder
	}
	st.at = body.At
	// Orders are held in the order of their dispatch, so those that came with or
	// after the response to the report are the last ones.
	returned := slices.Clone(c.Held[min(last.Held, len(c.Held)):])
	st.giveBack(ci, returned, ch)

	switch {
	case !last.Stop.Pickup:
		o.Status, o.DeliveredAt = model.PickedUp, model.NoTime
		c.Held = slices.Insert(c.Held, min(last.Place, len(c.Held)), oi)
		c.DeliveredCount--
		st.unsettle(oi, ch)
	case last.Stop.Second:
		o.Status, o.SecondPickedUpAt = model.Dispatched, model.NoTime
	default:
		o.Status, o.PickedUpAt = model.Dispatched, model.NoTime
	}
	for _, share := range last.Pay {
		w.Orders[share.Order].Pay -= share.Amount
		ch.order(share.Order)
	}
	c.Route = slices.Insert(c.Route, 0, last.Stop)
	c.Location = last.From
	c.LeftAt = st.at
	c.ReportedAt = body.At
	c.Last = nil
	ch.order(oi)
	ch.courier(ci)
	stop := last.Stop
	e.policy.Revise(w, st.at, model.Change{Cancelled: model.NoIndex, Courier: ci, Returned: returned, TakenBack: &stop})
	// The courier is on its way to the stop again, so no route of this response
	// may begin elsewhere.
	done := e.dispatch(model.OnReport, model.NoIndex, ch, ci)
	return jsonResponse(http.StatusOK, reportResult{st.courierView(ci), done}), nil
}
