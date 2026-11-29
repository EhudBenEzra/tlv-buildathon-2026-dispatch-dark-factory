package engine

import (
	"slices"

	"dispatch/internal/model"
)

type dispatchResult struct {
	Dispatches []DispatchView `json:"dispatches"`
	Routes     []RouteView    `json:"routes"`
}

// effects tracks what one response does to the couriers.
type effects struct {
	// next holds, for each courier on its way when the request arrived, the stop
	// it is travelling to, which no route of this response may replace.
	next       map[int]model.Stop
	changed    map[int]bool // couriers dispatched to or given another route
	routed     map[int]bool // couriers a route of the policy has been applied to
	dispatches []DispatchView
}

// dispatch issues the dispatches and routes of the current request: what the
// policy chooses, followed by whatever is still needed so that no courier stays
// idle while an order is undispatched past its promised_by. reporter is the
// courier whose report this answers, if it has not left yet. changed names
// couriers whose route the request itself altered, which the response carries
// whether or not anything else happens to them.
func (e *Engine) dispatch(trigger model.Trigger, reporter int, ch *changes, changed ...int) dispatchResult {
	st := e.st
	w := &st.world
	fx := &effects{
		next:       map[int]model.Stop{},
		changed:    map[int]bool{},
		routed:     map[int]bool{},
		dispatches: []DispatchView{},
	}
	for ci := range w.Couriers {
		if c := &w.Couriers[ci]; ci != reporter && len(c.Route) > 0 {
			fx.next[ci] = c.Route[0]
		}
	}
	for _, ci := range changed {
		fx.changed[ci] = true
	}
	decision := e.policy.Dispatch(w, st.at, trigger, reporter)
	for _, a := range decision.Dispatches {
		st.assign(a, fx, ch)
	}
	for _, r := range decision.Routes {
		st.reroute(r, fx, ch)
	}
	for _, a := range st.overdueAssignments() {
		st.assign(a, fx, ch)
	}

	result := dispatchResult{Dispatches: fx.dispatches, Routes: []RouteView{}}
	routed := make([]int, 0, len(fx.changed))
	for ci := range fx.changed {
		routed = append(routed, ci)
	}
	slices.Sort(routed)
	for _, ci := range routed {
		c := &w.Couriers[ci]
		result.Routes = append(result.Routes, RouteView{c.ID, st.stopViews(c.Route)})
	}
	return result
}

// assign dispatches an order if the courier is on shift, not offline, and has
// room, and the order is undispatched. This is the only place a dispatch happens, and it
// happens at the highest accepted at, which for a late report is later than the
// report's own: the shift is judged at that time.
func (st *state) assign(a model.Assignment, fx *effects, ch *changes) {
	w := &st.world
	if a.Courier < 0 || a.Courier >= len(w.Couriers) {
		return
	}
	pos, pending := slices.BinarySearch(w.Pending, a.Order)
	c := &w.Couriers[a.Courier]
	if !pending || len(c.Held) >= c.Capacity || !c.Dispatchable(st.at) {
		return
	}
	o := &w.Orders[a.Order]
	o.Status = model.Dispatched
	o.Courier = a.Courier
	o.DispatchedAt = st.at
	if len(c.Route) == 0 {
		c.LeftAt = st.at
	}
	c.Held = append(c.Held, a.Order)
	c.Route = append(c.Route, model.PickupStop(a.Order))
	if o.HasSecond() {
		c.Route = append(c.Route, model.SecondPickupStop(a.Order))
	}
	c.Route = append(c.Route, model.DropoffStop(a.Order))
	w.Pending = slices.Delete(w.Pending, pos, pos+1)
	// No other courier can still be planning to take the order.
	taken := func(s model.Stop) bool { return s.Order == a.Order }
	for i, q := range w.Plan.Queues {
		if i != a.Courier && slices.ContainsFunc(q, taken) {
			w.Plan.Queues[i] = slices.DeleteFunc(q, taken)
		}
	}
	fx.changed[a.Courier] = true
	fx.dispatches = append(fx.dispatches, DispatchView{c.ID, o.ID})
	ch.order(a.Order)
	ch.courier(a.Courier)
}

// reroute replaces a courier's route if the new one is allowed: at most one for a
// courier in a response, exactly the stops its orders need, and the same next
// stop while it is on its way.
func (st *state) reroute(r model.Route, fx *effects, ch *changes) {
	w := &st.world
	if r.Courier < 0 || r.Courier >= len(w.Couriers) || fx.routed[r.Courier] {
		return
	}
	c := &w.Couriers[r.Courier]
	if !model.ValidRoute(w.Orders, c.Held, r.Stops) {
		return
	}
	if next, onWay := fx.next[r.Courier]; onWay && r.Stops[0] != next {
		return
	}
	fx.routed[r.Courier] = true
	if slices.Equal(c.Route, r.Stops) {
		return
	}
	c.Route = slices.Clone(r.Stops)
	fx.changed[r.Courier] = true
	ch.courier(r.Courier)
}

// overdueAssignments pairs every order that is past its promised_by with a
// courier on shift, not offline, that holds nothing, nearest first, for as long
// as such couriers last. A policy normally leaves nothing to do here; this makes the rule
// independent of the policy.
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
			if c := &w.Couriers[ci]; !c.Idle() || !c.Dispatchable(st.at) || used[ci] {
				continue
			}
			d := model.Blocks(w.Couriers[ci].Location, o.Pickup)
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
