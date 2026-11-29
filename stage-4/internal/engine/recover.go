package engine

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"dispatch/internal/model"
)

// The services of stages 1 to 3 did not keep what a report changed, because no
// report could be taken back. Their documents hold every response they sent, in
// the order they sent them, and from those it can be worked out.

// pastReport is an accepted report of an earlier service.
type pastReport struct {
	event string
	order int
	at    int64
}

// courierPast is what the stored responses say of one courier.
type courierPast struct {
	last, previous *pastReport
	since          []int // orders dispatched to it with the last report's response or later
}

// recoverReports gives every courier whose last report was accepted by an earlier
// service what an undo of that report would take back. A courier the responses
// say too little about keeps none, and an undo of it is then refused.
func recoverReports(snap *snapshot) {
	orders := make(map[string]int, len(snap.Orders))
	for i := range snap.Orders {
		orders[snap.Orders[i].ID] = i
	}
	couriers := make(map[string]int, len(snap.Couriers))
	for i := range snap.Couriers {
		couriers[snap.Couriers[i].ID] = i
	}
	past := make([]courierPast, len(snap.Couriers))
	dispatched := map[int]int{} // order to its place in the sequence of dispatches
	for _, r := range snap.Replies {
		if r == nil || r.Status != http.StatusOK && r.Status != http.StatusCreated {
			continue
		}
		if id, isCourier := strings.CutPrefix(r.Scope, "courier:"); isCourier {
			ci, known := couriers[id]
			var request ReportBody
			if known && json.Unmarshal([]byte(r.Request), &request) == nil {
				if oi, ok := orders[request.OrderID]; ok {
					p := &past[ci]
					p.previous, p.last = p.last, &pastReport{request.Event, oi, request.At}
					p.since = nil
				}
			}
		}
		var response struct {
			Dispatches []DispatchView `json:"dispatches"`
		}
		if json.Unmarshal([]byte(r.Response), &response) != nil {
			continue
		}
		for _, d := range response.Dispatches {
			ci, knownCourier := couriers[d.CourierID]
			oi, knownOrder := orders[d.OrderID]
			if knownCourier && knownOrder {
				dispatched[oi] = len(dispatched)
				past[ci].since = append(past[ci].since, oi)
			}
		}
	}
	traffic, err := model.NewTraffic(snap.Traffic)
	if err != nil {
		return // the state is refused as a whole
	}
	for ci := range snap.Couriers {
		if p := &past[ci]; p.last != nil {
			snap.Couriers[ci].Last = takeBack(snap, ci, p, dispatched, &traffic)
		}
	}
}

// stopOf is the stop an earlier service's report was of.
func stopOf(r *pastReport) model.Stop {
	if r.event == EventPickedUp {
		return model.PickupStop(r.order)
	}
	return model.DropoffStop(r.order)
}

// takeBack works out what the courier's last report changed, nil if the state
// does not fit it.
func takeBack(snap *snapshot, ci int, p *courierPast, dispatched map[int]int, traffic *model.Traffic) *model.Report {
	c := &snap.Couriers[ci]
	stop := stopOf(p.last)
	o := &snap.Orders[stop.Order]
	if o.Courier != ci || stop.Pickup && o.Status != model.PickedUp || !stop.Pickup && o.Status != model.Delivered {
		return nil
	}
	// Orders held that came with the report's response or later were dispatched
	// after it; they are the last the courier holds.
	var held []int
	for _, i := range c.Held {
		if i < 0 || i >= len(snap.Orders) {
			return nil
		}
		if !slices.Contains(p.since, i) {
			held = append(held, i)
		}
	}
	report := &model.Report{Stop: stop, Held: len(held)}
	to := o.Place(stop)
	if p.previous != nil {
		report.From = snap.Orders[p.previous.order].Place(stopOf(p.previous))
	} else {
		report.From = startOfFirstLeg(o.DispatchedAt, p.last.at, to, traffic)
	}
	// On board before the report: what is on board now, less what it picked up,
	// plus what it delivered.
	var onBoard []int
	for _, i := range held {
		if i != stop.Order && snap.Orders[i].Status == model.PickedUp {
			onBoard = append(onBoard, i)
		}
	}
	if !stop.Pickup {
		onBoard = append(onBoard, stop.Order)
		for _, i := range held {
			if dispatched[i] < dispatched[stop.Order] {
				report.Place++
			}
		}
	}
	for _, i := range onBoard {
		// A stage 1 delivery was never entered as travel pay, so no more can be
		// taken off than the order has.
		amount := min(model.LegShare(report.From, to, len(onBoard)), snap.Orders[i].Pay)
		report.Pay = append(report.Pay, model.Share{Order: i, Amount: amount})
	}
	return report
}

// startOfFirstLeg is where a courier set out from for the first pickup it ever
// reported. No document of an earlier service holds that place: a courier's
// location is that of its last report, which replaced the one it was seeded
// with. What the document does hold is how long the leg took, so the place chosen
// is as far from the restaurant as a courier travels in that time (or as near the
// edge of the map as that allows), which keeps the estimates after an undo
// right unless the courier had waited for the food.
func startOfFirstLeg(left, arrived int64, restaurant model.Location, traffic *model.Traffic) model.Location {
	blocks := int(min(max(arrived-left, 0)/traffic.Rate(max(left, 0)), 2*model.MapMax))
	// Along each axis towards the farther edge of the map.
	along := func(at, want int) (int, int) {
		if at <= model.MapMax/2 {
			step := min(want, model.MapMax-at)
			return at + step, want - step
		}
		step := min(want, at)
		return at - step, want - step
	}
	var from model.Location
	var rest int
	from.X, rest = along(restaurant.X, blocks)
	from.Y, _ = along(restaurant.Y, rest)
	return from
}
