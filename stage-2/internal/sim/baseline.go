package sim

import (
	"slices"

	"dispatch/internal/model"
)

// Baseline is the starting policy of section 12 of the specification, written
// independently of the production planner as the yardstick for it:
//
//   - a queue of orders per courier, valued by carrying them in turn from when and
//     where the courier is next free; impossible if an order would be dispatched
//     after its promised_by or arrive more than 1,800 seconds late;
//   - a new order goes where a queue's value rises most (ties: lowest courier_id,
//     then earliest position) and is refused unless that rise is at least three
//     quarters of its price;
//   - at every request each idle courier is dispatched the head of its queue.
type Baseline struct{}

func baselineFree(w *model.World, i int, now int64) (int64, model.Location) {
	c := &w.Couriers[i]
	if c.Status == model.Idle {
		return now, c.Location
	}
	o := &w.Orders[c.Order]
	if c.Status == model.ToPickup {
		arrive := o.DispatchedAt + model.Travel(c.Location, o.Pickup)
		return max(now, max(arrive, o.ReadyAt)+model.Travel(o.Pickup, o.Dropoff)), o.Dropoff
	}
	return max(now, o.PickedUpAt+model.Travel(o.Pickup, o.Dropoff)), o.Dropoff
}

func queueValue(w *model.World, free int64, from model.Location, queue []int) (int64, bool) {
	var total int64
	for _, i := range queue {
		o := &w.Orders[i]
		if free > o.PromisedBy {
			return 0, false
		}
		end := max(free+model.Travel(from, o.Pickup), o.ReadyAt) + model.Travel(o.Pickup, o.Dropoff)
		if end-o.PromisedBy > model.LateWindow {
			return 0, false
		}
		total += model.DeliveredValue(o.Price, o.PromisedBy, end)
		free, from = end, o.Dropoff
	}
	return total, true
}

// Admit implements model.Policy.
func (Baseline) Admit(w *model.World, now int64, idx int) bool {
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	bestCourier, bestPos := -1, 0
	var bestRise int64
	for c := range w.Couriers {
		free, from := baselineFree(w, c, now)
		queue := w.Plan.Queues[c]
		before, ok := queueValue(w, free, from, queue)
		if !ok {
			continue
		}
		for pos := 0; pos <= len(queue); pos++ {
			after, ok := queueValue(w, free, from, slices.Insert(slices.Clone(queue), pos, idx))
			if ok && (bestCourier < 0 || after-before > bestRise) {
				bestCourier, bestPos, bestRise = c, pos, after-before
			}
		}
	}
	if bestCourier < 0 || 4*bestRise < 3*w.Orders[idx].Price {
		return false
	}
	w.Plan.Queues[bestCourier] = slices.Insert(w.Plan.Queues[bestCourier], bestPos, idx)
	return true
}

// Dispatch implements model.Policy.
func (Baseline) Dispatch(w *model.World, _ int64, _ model.Trigger) []model.Assignment {
	var out []model.Assignment
	for c := range w.Plan.Queues {
		if w.Couriers[c].Status == model.Idle && len(w.Plan.Queues[c]) > 0 {
			out = append(out, model.Assignment{Courier: c, Order: w.Plan.Queues[c][0]})
			w.Plan.Queues[c] = w.Plan.Queues[c][1:]
		}
	}
	return out
}
