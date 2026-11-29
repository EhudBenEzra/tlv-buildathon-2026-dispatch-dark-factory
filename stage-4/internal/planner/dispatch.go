package planner

import (
	"cmp"
	"slices"

	"dispatch/internal/model"
)

const (
	epsilon = 1.0 // improvement, in agorot, worth changing a plan for
	// reach bounds how far along a long plan stops of a held order are tried, and
	// from what length a courier's re-sequencing heeds the work limit.
	reach = 24
	// maxAdopted bounds the orders without a plan that one call tries to place.
	maxAdopted = 256
)

// Dispatch implements model.Policy.
func (p *Planner) Dispatch(w *model.World, now int64, trigger model.Trigger, reporter int) model.Decision {
	w.Plan.Stats.Pressure = int64(p.marketPrice(w, now) / millionth)
	if trigger == model.OnReport && reporter != model.NoIndex && w.Couriers[reporter].Last != nil {
		// A report accepted after the day has moved on waited that long.
		lag := min(max(now-w.Couriers[reporter].ReportedAt, 0), maxLag)
		w.Plan.Stats.Lag = (w.Plan.Stats.Lag*63 + lag*lagUnit) / 64
	}
	p.load(w, now, reporter)
	p.work = p.p.EventWork
	if trigger == model.OnTick {
		p.work = p.p.TickWork
	}
	if reporter != model.NoIndex {
		// This courier has not left yet: its whole plan is open.
		p.resequence(reporter)
	}
	p.adoptOrphans()
	p.relocate()
	if trigger == model.OnTick {
		start := p.rotation(len(p.couriers))
		for k := range p.couriers {
			if p.work <= 0 {
				break
			}
			p.resequence((start + k) % len(p.couriers))
		}
	}
	out := p.depart(reporter)
	p.commit()
	return out
}

// rotation picks where a work-limited sweep over n items starts, so that
// successive calls reach different items.
func (p *Planner) rotation(n int) int {
	if n == 0 {
		return 0
	}
	// A stride coprime to most sizes spreads the starting points.
	return int((uint64(p.now)*7919 + uint64(p.w.Plan.Stats.Total)) % uint64(n))
}

// adoptOrphans plans pending orders that are in no plan, best paying first.
func (p *Planner) adoptOrphans() {
	planned := 0
	for i := range p.couriers {
		planned += p.couriers[i].planned
	}
	if planned == len(p.w.Pending) {
		return
	}
	in := make(map[int]bool, planned)
	for i := range p.couriers {
		for _, s := range p.couriers[i].seq {
			in[s.Order] = true
		}
	}
	var orphans []int
	for _, oi := range p.w.Pending {
		// Past promised_by an order can only be dispatched at once.
		if !in[oi] && p.w.Orders[oi].PromisedBy >= p.now {
			orphans = append(orphans, oi)
		}
	}
	slices.SortStableFunc(orphans, func(a, b int) int {
		return cmp.Compare(p.w.Orders[b].Price, p.w.Orders[a].Price)
	})
	for _, oi := range orphans[:min(len(orphans), maxAdopted)] {
		if p.work <= 0 {
			break
		}
		// The order is already accepted: any placement that earns something
		// beats leaving it to be lost.
		if best, ok := p.bestPlacement(oi, -float64(p.w.Orders[oi].Price)/2); ok && best.gained > 0 {
			p.insert(oi, best)
		}
	}
}

// relocate moves undispatched orders to better places, in this plan or another.
func (p *Planner) relocate() {
	n := len(p.couriers)
	start := p.rotation(n)
	for k := range n {
		ci := (start + k) % n
		c := &p.couriers[ci]
		if c.planned == 0 {
			continue
		}
		var orders []int
		for _, s := range c.seq {
			if s.Pickup && p.w.Orders[s.Order].Status == model.Placed && !slices.Contains(orders, s.Order) {
				orders = append(orders, s.Order)
			}
		}
		for _, oi := range orders {
			if p.work <= 0 {
				return
			}
			before := *c
			before.seq = slices.Clone(c.seq)
			c.seq = without(c.seq, oi)
			score, value, cost, ok := p.evaluate(c, c.seq)
			if ok {
				p.count(c, oi, -1)
				c.score, c.value, c.cost = score, value, cost
				if best, found := p.bestPlacement(oi, before.score-score+epsilon); found {
					p.insert(oi, best)
					continue
				}
			}
			*c = before
		}
	}
}

// resequence moves the stops of one courier, order by order, to where its plan
// scores most.
func (p *Planner) resequence(ci int) {
	c := &p.couriers[ci]
	if len(c.seq) < 2 {
		return
	}
	var orders []int
	for _, s := range c.seq {
		if !slices.Contains(orders, s.Order) {
			orders = append(orders, s.Order)
		}
	}
	long := len(c.seq) > reach
	for _, oi := range orders {
		if long && p.work <= 0 {
			return
		}
		if c.lock > 0 && c.seq[0].Order == oi {
			continue // the courier is on its way to one of its stops
		}
		if p.w.Orders[oi].Status == model.Placed {
			before := *c
			before.seq = slices.Clone(c.seq)
			c.seq = without(c.seq, oi)
			if score, value, cost, ok := p.evaluate(c, c.seq); ok {
				p.count(c, oi, -1)
				c.score, c.value, c.cost = score, value, cost
				best := placement{courier: model.NoIndex, delta: before.score - score + epsilon}
				p.placeIn(ci, oi, &best)
				if best.courier == ci {
					p.insert(oi, best)
					continue
				}
			}
			*c = before
		} else {
			p.moveHeld(c, oi)
		}
	}
}

// moveHeld re-places the remaining stops of an order the courier holds.
func (p *Planner) moveHeld(c *courierPlan, oi int) {
	var left [3]model.Stop
	stops := left[:0]
	for _, s := range c.seq {
		if s.Order == oi {
			stops = append(stops, s)
		}
	}
	others := without(slices.Clone(c.seq), oi)
	var best []model.Stop
	bestScore, bestValue, bestCost := c.score+epsilon, 0.0, 0.0
	try := func() {
		if score, value, cost, ok := p.evaluate(c, p.trial); ok && score > bestScore {
			best = append(best[:0], p.trial...)
			bestScore, bestValue, bestCost = score, value, cost
		}
	}
	// with puts the stops in front of the given positions of the other stops.
	with := func(stops []model.Stop, at ...int) {
		p.trial = p.trial[:0]
		from := 0
		for k, s := range stops {
			p.trial = append(append(p.trial, others[from:at[k]]...), s)
			from = at[k]
		}
		p.trial = append(p.trial, others[from:]...)
		try()
	}
	n := len(others)
	for i := c.lock; i <= min(n, reach); i++ {
		switch len(stops) {
		case 1:
			with(stops, i)
		case 2:
			for j := i; j <= min(n, i+reach); j++ {
				with(stops, i, j)
			}
		case 3:
			// Both pickups are still to be made, in either sequence.
			a, b := stops[0], stops[1]
			for _, pair := range [2][3]model.Stop{{a, b, stops[2]}, {b, a, stops[2]}} {
				for k := i; k <= min(n, i+p.p.Apart); k++ {
					for j := k; j <= min(n, k+reach); j++ {
						with(pair[:], i, k, j)
					}
				}
			}
		}
	}
	if best != nil {
		c.seq = append(c.seq[:0], best...)
		c.score, c.value, c.cost = bestScore, bestValue, bestCost
	}
}

// departures collects the dispatches of one call.
type departures struct {
	p    *Planner
	sent map[int]int // dispatched order to courier
	got  map[int]int // courier to the number of orders dispatched to it
	out  model.Decision
}

func (d *departures) send(ci, oi int) {
	p := d.p
	courier := &p.w.Couriers[ci]
	if len(courier.Held)+d.got[ci] == 0 {
		o := &p.w.Orders[oi]
		first := model.PickupStop(oi)
		if k := slices.IndexFunc(p.couriers[ci].seq, func(s model.Stop) bool { return s.Order == oi }); k >= 0 {
			first = p.couriers[ci].seq[k]
		}
		drive := p.travel(courier.Location, o.Place(first), p.now)
		empty := drive + max(0, o.Ready(first)-p.now-drive)
		if o.Scheduled {
			// Waiting for the chosen time is idle time that other work can use.
			empty = drive + min(max(0, o.Ready(first)-p.now-drive), p.p.Early)
		}
		stats := &p.w.Plan.Stats
		stats.Deadhead = (stats.Deadhead*31 + empty) / 32
	}
	d.sent[oi] = ci
	d.got[ci]++
	d.out.Dispatches = append(d.out.Dispatches, model.Assignment{Courier: ci, Order: oi})
}

// handOver gives a courier whose shift is about to end the orders of its plan,
// as far as it has room: this is the last chance, and it finishes its route.
func (d *departures) handOver(ci int) {
	c := &d.p.couriers[ci]
	for _, s := range c.seq {
		if c.held+d.got[ci] >= c.capacity {
			break
		}
		if _, sent := d.sent[s.Order]; !sent && s.Pickup && d.p.w.Orders[s.Order].Status == model.Placed {
			d.send(ci, s.Order)
		}
	}
}

// depart dispatches the orders couriers are about to leave for, sends any order
// past its promised_by to a courier that holds nothing, and returns the routes
// that follow from the plans.
func (p *Planner) depart(reporter int) model.Decision {
	d := &departures{p: p, sent: map[int]int{}, got: map[int]int{}}
	for ci := range p.couriers {
		c := &p.couriers[ci]
		if !c.onShift || len(c.seq) == 0 {
			continue // can be given nothing, or nothing to give
		}
		if c.end-p.now <= p.p.Handover {
			d.handOver(ci)
			continue
		}
		if c.lock > 0 {
			continue // on its way
		}
		next := c.seq[0]
		o := &p.w.Orders[next.Order]
		if o.Status != model.Placed || c.held >= c.capacity {
			continue
		}
		leave := o.Ready(next) - p.travel(c.from, o.Place(next), p.now) // to arrive as it is ready
		if o.Scheduled && p.now+p.p.Early < leave {
			continue // nothing is gained by setting out yet
		}
		// A courier holding nothing can wait where it is. While courier time is
		// scarce it does so until it must leave, keeping the choice open.
		if c.held == 0 && p.pressure > 0 && p.now+p.p.Lead < leave && p.now+p.p.Lead < c.end {
			continue
		}
		d.send(ci, next.Order)
	}
	if p.fickle() {
		p.secure(d)
	}
	p.rushOverdue(d)

	for ci := range p.couriers {
		courier := &p.w.Couriers[ci]
		if len(courier.Route) == 0 && d.got[ci] == 0 {
			continue
		}
		// The route is the plan's stops for the orders the courier then holds.
		var route []model.Stop
		for _, s := range p.couriers[ci].seq {
			to, sent := d.sent[s.Order]
			if sent && to == ci || p.w.Orders[s.Order].Status != model.Placed {
				route = append(route, s)
			}
		}
		appended := slices.Clone(courier.Route)
		for _, a := range d.out.Dispatches {
			if a.Courier == ci {
				appended = append(appended, model.PickupStop(a.Order))
				if p.w.Orders[a.Order].HasSecond() {
					appended = append(appended, model.SecondPickupStop(a.Order))
				}
				appended = append(appended, model.DropoffStop(a.Order))
			}
		}
		if !slices.Equal(route, appended) || ci == reporter && d.got[ci] > 0 {
			d.out.Routes = append(d.out.Routes, model.Route{Courier: ci, Stops: route})
		}
	}
	return d.out
}

// fickle reports whether enough customers have cancelled for it to matter.
func (p *Planner) fickle() bool {
	stats := &p.w.Plan.Stats
	return stats.Cancels > 0 && float64(stats.Cancels) >= p.p.Fickle*float64(stats.Total)
}

// secure dispatches, to the couriers that are carrying or about to, the orders of
// their plans that they have room for and will need soon, so that those can no
// longer be cancelled.
func (p *Planner) secure(d *departures) {
	for ci := range p.couriers {
		c := &p.couriers[ci]
		if !c.onShift || c.held+d.got[ci] == 0 {
			continue
		}
		for _, s := range c.seq {
			if c.held+d.got[ci] >= c.capacity {
				break
			}
			o := &p.w.Orders[s.Order]
			if _, sent := d.sent[s.Order]; !sent && s.Pickup && o.Status == model.Placed &&
				o.Ready(s)-p.now <= p.p.Secure {
				d.send(ci, s.Order)
			}
		}
	}
}

// rushOverdue gives orders past their promised_by to the couriers on shift that
// hold nothing: first those that can still earn something, the best paying per
// second of carrying first, then the hopeless ones, the shortest first.
func (p *Planner) rushOverdue(d *departures) {
	free := func(ci int) bool {
		return p.couriers[ci].onShift && p.couriers[ci].held == 0 && d.got[ci] == 0
	}
	idle := 0
	for ci := range p.couriers {
		if free(ci) {
			idle++
		}
	}
	if idle == 0 {
		return
	}
	type late struct {
		order int
		worth float64
	}
	var overdue []late
	for _, oi := range p.w.Pending {
		o := &p.w.Orders[oi]
		if _, sent := d.sent[oi]; sent || o.PromisedBy >= p.now {
			continue
		}
		carry := carrying(p.w, o, p.now)
		worth := -float64(carry)
		if v := model.DeliveredValue(o.Price, o.PromisedBy, p.now+carry); v > 0 {
			worth = float64(v) / float64(carry+1)
		}
		overdue = append(overdue, late{oi, worth})
	}
	slices.SortStableFunc(overdue, func(a, b late) int { return cmp.Compare(b.worth, a.worth) })
	for _, l := range overdue[:min(idle, len(overdue))] {
		best := model.NoIndex
		var bestScore float64
		for ci := range p.couriers {
			if !free(ci) {
				continue
			}
			if s := p.urgentScore(ci, l.order); best == model.NoIndex || s > bestScore {
				best, bestScore = ci, s
			}
		}
		for i := range p.couriers {
			p.couriers[i].seq = without(p.couriers[i].seq, l.order)
		}
		d.send(best, l.order)
		// The courier takes this order first; what it still can do follows.
		c := &p.couriers[best]
		stops, _ := p.direct(c.from, l.order)
		c.seq = slices.Insert(c.seq, 0, stops...)
	}
}

// urgentScore rates giving an overdue order to an idle courier now: what the order
// still earns, less the courier time it takes and what the courier's own plan
// loses by waiting for it.
func (p *Planner) urgentScore(ci, oi int) float64 {
	c := &p.couriers[ci]
	o := &p.w.Orders[oi]
	_, end := p.direct(c.from, oi)
	score := float64(model.DeliveredValue(o.Price, o.PromisedBy, end)) - p.rate*float64(end-p.now)
	w := walk{t: end, pos: o.Dropoff, load: c.held}
	var skipped []int
	for _, s := range c.seq {
		if slices.Contains(skipped, s.Order) {
			continue
		}
		try := w
		if p.step(c, &try, s) {
			w = try
		} else {
			skipped = append(skipped, s.Order)
		}
	}
	return score + w.value - c.value
}

// direct is how a courier setting out now from a place carries an order straight
// to its customer: the stops, with the pickups in the sequence that gets there
// soonest, and when it arrives.
func (p *Planner) direct(from model.Location, oi int) ([]model.Stop, int64) {
	o := &p.w.Orders[oi]
	var best []model.Stop
	var soonest int64
	for _, swapped := range [2]bool{false, true} {
		stops := []model.Stop{model.PickupStop(oi)}
		if o.HasSecond() {
			a, b := pickups(oi, swapped)
			stops = []model.Stop{a, b}
		} else if swapped {
			break
		}
		t, at := p.now, from
		for _, s := range stops {
			t, at = max(t+p.travel(at, o.Place(s), t), o.Ready(s)), o.Place(s)
		}
		t += p.travel(at, o.Dropoff, t)
		if best == nil || t < soonest {
			best, soonest = append(stops, model.DropoffStop(oi)), t
		}
	}
	return best, soonest
}
