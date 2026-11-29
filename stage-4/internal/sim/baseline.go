package sim

import (
	"cmp"
	"slices"

	"dispatch/internal/model"
)

// Baseline is the starting policy of the stage 4 specification, written
// independently of the production planner as the yardstick for it:
//
//   - a plan of stops per courier: the stops of its route, with the pickups and a
//     drop-off for every order planned for it and not yet dispatched. Its value is
//     what the orders earn when the courier makes the stops in turn; it is
//     impossible if the courier would have more orders on board than its capacity,
//     would leave for a pickup after the order's promised_by, or would deliver more
//     than 1,800 seconds late;
//   - a new order's pickup and drop-off are tried at every pair of positions in
//     every plan, leaving the next stop of a courier on its way where it is; the
//     two pickups of an order from two restaurants are tried next to each other,
//     in either order. It goes where a plan's value rises most (ties: lowest
//     courier_id, earliest pickup, earliest drop-off) and is refused unless the
//     rise is at least three quarters of its price;
//   - travel in a plan takes the rate in force when the courier would leave, and a
//     courier whose report was late leaves its stop at the highest accepted at;
//   - a plan starts no earlier than the courier's shift, and is impossible if the
//     courier would leave for a pickup at or after the end of it;
//   - no order is dispatched more than 1,800 seconds before its ready_at: a
//     courier with room is dispatched the planned orders that are within that time,
//     in plan order, passing over those that are not. Only a courier on shift and
//     not offline is dispatched anything;
//   - a cancelled order leaves the plan it was in;
//   - when a courier goes offline its plan keeps only the orders it still holds,
//     and each order that left it is tried in the other plans as a new one is,
//     earliest promised_by first, staying unplanned where a new one would be
//     refused. An offline courier's plan takes no new order;
//   - after an undo the courier's plan starts with the stop taken back and loses
//     the orders that went back to placed; each of those is tried in every plan in
//     the same way;
//   - an order undispatched past its promised_by is dispatched to an idle courier
//     who is on shift and not offline, if there is one: the lowest courier_id.
//
// A plan always begins with the next stop of a courier on its way, which is the
// one stop that is already decided.
type Baseline struct{}

// dispatchAhead is how long before an order is ready it may be dispatched.
const dispatchAhead = 1800

// planValue walks a courier through a plan.
func planValue(w *model.World, ci int, now int64, plan []model.Stop) (int64, bool) {
	c := &w.Couriers[ci]
	t, at := now, c.Location
	if len(c.Route) > 0 {
		t = c.LeftAt // the highest accepted at, after a late report
	}
	if c.Shift != nil {
		t = max(t, c.Shift.Start)
	}
	onBoard := map[int]bool{}
	for _, i := range c.Held {
		if w.Orders[i].OnBoard() {
			onBoard[i] = true
		}
	}
	var total int64
	for _, s := range plan {
		o := &w.Orders[s.Order]
		place := o.Place(s)
		if s.Pickup && (t > o.PromisedBy || c.Shift != nil && t >= c.Shift.End) {
			return 0, false
		}
		arrive := max(t+w.Traffic.Travel(at, place, t), now)
		if s.Pickup {
			if onBoard[s.Order] = true; len(onBoard) > c.Capacity {
				return 0, false
			}
			t = max(arrive, o.Ready(s))
		} else {
			if arrive-o.PromisedBy > model.LateWindow {
				return 0, false
			}
			total += model.DeliveredValue(o.Price, o.PromisedBy, arrive)
			delete(onBoard, s.Order)
			t = arrive
		}
		at = place
	}
	return total, true
}

// complete is a courier's stored plan with any stops of its route that it lacks,
// which are those of dispatches the engine made on its own to keep a rule.
func complete(w *model.World, ci int) []model.Stop {
	plan := slices.Clone(w.Plan.Queues[ci])
	for _, s := range w.Couriers[ci].Route {
		if !slices.Contains(plan, s) {
			plan = append(plan, s)
		}
	}
	return plan
}

// onWay is the plan of a courier when no request of its own is being answered: it
// begins with the next stop of its route.
func onWay(w *model.World, ci int) []model.Stop {
	plan := complete(w, ci)
	if route := w.Couriers[ci].Route; len(route) > 0 {
		k := slices.Index(plan, route[0])
		plan = slices.Insert(slices.Delete(plan, k, k+1), 0, route[0])
	}
	return plan
}

func grow(w *model.World) {
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
}

// insert places an order that is not dispatched as a newly placed one: where a
// plan's value rises most, unless nowhere raises it enough. It reports whether
// the order is now planned.
func insert(w *model.World, now int64, idx int) bool {
	grow(w)
	o := &w.Orders[idx]
	blocks := [][]model.Stop{{model.PickupStop(idx)}}
	if o.HasSecond() {
		blocks = [][]model.Stop{
			{model.PickupStop(idx), model.SecondPickupStop(idx)},
			{model.SecondPickupStop(idx), model.PickupStop(idx)},
		}
	}
	best := -1
	var bestRise int64
	var bestPlan []model.Stop
	var trial []model.Stop
	for ci := range w.Couriers {
		if w.Couriers[ci].Offline {
			continue
		}
		plan := onWay(w, ci)
		before, ok := planValue(w, ci, now, plan)
		if !ok {
			continue
		}
		first := 0
		if len(w.Couriers[ci].Route) > 0 {
			first = 1
		}
		for i := first; i <= len(plan); i++ {
			for j := i; j <= len(plan); j++ {
				for _, pickups := range blocks {
					trial = append(append(trial[:0], plan[:i]...), pickups...)
					trial = append(append(append(trial, plan[i:j]...), model.DropoffStop(idx)), plan[j:]...)
					after, ok := planValue(w, ci, now, trial)
					if ok && (best < 0 || after-before > bestRise) {
						best, bestRise = ci, after-before
						bestPlan = append(bestPlan[:0], trial...)
					}
				}
			}
		}
	}
	if best < 0 || 4*bestRise < 3*o.Price {
		return false
	}
	w.Plan.Queues[best] = slices.Clone(bestPlan)
	return true
}

// Admit implements model.Policy.
func (Baseline) Admit(w *model.World, now int64, idx int) bool { return insert(w, now, idx) }

// Revise implements model.Policy.
func (Baseline) Revise(w *model.World, now int64, change model.Change) {
	grow(w)
	drop := func(ci int, orders func(int) bool) {
		w.Plan.Queues[ci] = slices.DeleteFunc(w.Plan.Queues[ci], func(s model.Stop) bool { return orders(s.Order) })
	}
	if change.Cancelled != model.NoIndex {
		for ci := range w.Plan.Queues {
			drop(ci, func(i int) bool { return i == change.Cancelled })
		}
	}
	ci := change.Courier
	if ci == model.NoIndex {
		return
	}
	left := slices.Clone(change.Returned)
	if change.TakenBack == nil {
		// Offline: the plan keeps only the orders still held.
		held := w.Couriers[ci].Held
		for _, s := range w.Plan.Queues[ci] {
			if !slices.Contains(held, s.Order) && !slices.Contains(left, s.Order) {
				left = append(left, s.Order)
			}
		}
		drop(ci, func(i int) bool { return !slices.Contains(held, i) })
	} else {
		drop(ci, func(i int) bool { return slices.Contains(change.Returned, i) })
		rest := slices.DeleteFunc(w.Plan.Queues[ci], func(s model.Stop) bool { return s == *change.TakenBack })
		w.Plan.Queues[ci] = slices.Insert(rest, 0, *change.TakenBack)
	}
	left = slices.DeleteFunc(left, func(i int) bool { return w.Orders[i].Status != model.Placed })
	slices.SortFunc(left, func(a, b int) int {
		return cmp.Or(cmp.Compare(w.Orders[a].PromisedBy, w.Orders[b].PromisedBy), cmp.Compare(a, b))
	})
	for _, oi := range left {
		insert(w, now, oi)
	}
}

// Dispatch implements model.Policy.
func (Baseline) Dispatch(w *model.World, now int64, _ model.Trigger, reporter int) model.Decision {
	grow(w)
	var out model.Decision
	sent := map[int]int{} // order to courier
	loaded := make([]int, len(w.Couriers))
	for ci := range w.Couriers {
		// A courier on its way keeps its next stop, so its plan begins with it.
		var plan []model.Stop
		if ci == reporter {
			plan = complete(w, ci)
		} else {
			plan = onWay(w, ci)
		}
		w.Plan.Queues[ci] = plan
		c := &w.Couriers[ci]
		loaded[ci] = len(c.Held)
		for _, s := range plan {
			o := &w.Orders[s.Order]
			if _, done := sent[s.Order]; done || !s.Pickup || o.Status != model.Placed {
				continue
			}
			if c.Dispatchable(now) && loaded[ci] < c.Capacity && o.ReadyAt-dispatchAhead <= now {
				out.Dispatches = append(out.Dispatches, model.Assignment{Courier: ci, Order: s.Order})
				sent[s.Order] = ci
				loaded[ci]++
			}
		}
	}
	// Orders past their promise go to the idle couriers in order of courier_id.
	next := 0
	for _, oi := range w.Pending {
		o := &w.Orders[oi]
		if _, done := sent[oi]; done || o.PromisedBy >= now {
			continue
		}
		for next < len(w.Couriers) && (loaded[next] > 0 || !w.Couriers[next].Dispatchable(now)) {
			next++
		}
		if next == len(w.Couriers) {
			break
		}
		out.Dispatches = append(out.Dispatches, model.Assignment{Courier: next, Order: oi})
		sent[oi] = next
		loaded[next]++
		for ci := range w.Plan.Queues {
			w.Plan.Queues[ci] = slices.DeleteFunc(w.Plan.Queues[ci], func(s model.Stop) bool { return s.Order == oi })
		}
		stops := []model.Stop{model.PickupStop(oi)}
		if o.HasSecond() {
			stops = append(stops, model.SecondPickupStop(oi))
		}
		w.Plan.Queues[next] = append(append(stops, model.DropoffStop(oi)), w.Plan.Queues[next]...)
	}
	for ci := range w.Couriers {
		var route []model.Stop
		for _, s := range w.Plan.Queues[ci] {
			to, dispatched := sent[s.Order]
			if dispatched && to == ci || w.Orders[s.Order].Status != model.Placed && w.Orders[s.Order].Courier == ci {
				route = append(route, s)
			}
		}
		if len(route) > 0 {
			out.Routes = append(out.Routes, model.Route{Courier: ci, Stops: route})
		}
	}
	return out
}
