package sim

import (
	"slices"

	"dispatch/internal/model"
)

// Baseline is the starting policy of the stage 3 specification, written
// independently of the production planner as the yardstick for it:
//
//   - a plan of stops per courier: the stops of its route, with a pickup and a
//     drop-off for every order planned for it and not yet dispatched. Its value is
//     what the orders earn when the courier makes the stops in turn; it is
//     impossible if the courier would have more orders on board than its capacity,
//     would leave for a pickup after the order's promised_by, or would deliver more
//     than 1,800 seconds late;
//   - a new order's pickup and drop-off are tried at every pair of positions in
//     every plan, leaving the next stop of a courier on its way where it is. It goes
//     where a plan's value rises most (ties: lowest courier_id, earliest pickup,
//     earliest drop-off) and is refused unless the rise is at least three quarters
//     of its price;
//   - at every request each courier with room is dispatched the planned orders
//     whose pickups come first in its plan, and its route becomes the plan's stops
//     for the orders it holds;
//   - travel in a plan takes the rate in force when the courier would leave, and a
//     courier whose report was late leaves its stop at the highest accepted at;
//   - a plan starts no earlier than the courier's shift, and is impossible if the
//     courier would leave for a pickup at or after the end of it;
//   - no order is dispatched more than 1,800 seconds before its ready_at: a
//     courier with room is dispatched the planned orders that are within that time,
//     in plan order, passing over those that are not. Only a courier on shift is
//     dispatched anything.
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
	onBoard := 0
	for _, i := range c.Held {
		if w.Orders[i].Status == model.PickedUp {
			onBoard++
		}
	}
	var total int64
	for _, s := range plan {
		o := &w.Orders[s.Order]
		place := o.Location(s.Pickup)
		if s.Pickup && (t > o.PromisedBy || c.Shift != nil && t >= c.Shift.End) {
			return 0, false
		}
		arrive := max(t+w.Traffic.Travel(at, place, t), now)
		if s.Pickup {
			if onBoard++; onBoard > c.Capacity {
				return 0, false
			}
			t = max(arrive, o.ReadyAt)
		} else {
			if arrive-o.PromisedBy > model.LateWindow {
				return 0, false
			}
			total += model.DeliveredValue(o.Price, o.PromisedBy, arrive)
			onBoard--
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

// Admit implements model.Policy.
func (Baseline) Admit(w *model.World, now int64, idx int) bool {
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	best := -1
	var bestRise int64
	var bestPlan []model.Stop
	var trial []model.Stop
	price := w.Orders[idx].Price
	for ci := range w.Couriers {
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
				trial = append(append(trial[:0], plan[:i]...), model.Stop{Order: idx, Pickup: true})
				trial = append(append(append(trial, plan[i:j]...), model.Stop{Order: idx}), plan[j:]...)
				after, ok := planValue(w, ci, now, trial)
				if ok && (best < 0 || after-before > bestRise) {
					best, bestRise = ci, after-before
					bestPlan = append(bestPlan[:0], trial...)
				}
			}
		}
	}
	if best < 0 || 4*bestRise < 3*price {
		return false
	}
	w.Plan.Queues[best] = slices.Clone(bestPlan)
	return true
}

// Dispatch implements model.Policy.
func (Baseline) Dispatch(w *model.World, now int64, _ model.Trigger, reporter int) model.Decision {
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	var out model.Decision
	for ci := range w.Couriers {
		// A courier on its way keeps its next stop, so its plan begins with it.
		var plan []model.Stop
		if ci == reporter {
			plan = complete(w, ci)
		} else {
			plan = onWay(w, ci)
		}
		if len(plan) == 0 {
			continue
		}
		w.Plan.Queues[ci] = plan
		c := &w.Couriers[ci]
		room := c.Capacity - len(c.Held)
		if !c.OnShift(now) {
			room = 0
		}
		sent := map[int]bool{}
		for _, s := range plan {
			if o := &w.Orders[s.Order]; room > 0 && s.Pickup && o.Status == model.Placed &&
				o.ReadyAt-dispatchAhead <= now {
				out.Dispatches = append(out.Dispatches, model.Assignment{Courier: ci, Order: s.Order})
				sent[s.Order] = true
				room--
			}
		}
		var route []model.Stop
		for _, s := range plan {
			if sent[s.Order] || w.Orders[s.Order].Status != model.Placed && w.Orders[s.Order].Courier == ci {
				route = append(route, s)
			}
		}
		if len(route) > 0 {
			out.Routes = append(out.Routes, model.Route{Courier: ci, Stops: route})
		}
	}
	return out
}
