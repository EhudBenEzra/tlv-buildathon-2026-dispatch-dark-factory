package planner

import (
	"cmp"
	"slices"

	"dispatch/internal/model"
)

const epsilon = 1.0 // improvement, in agorot, worth changing a plan for

// Dispatch implements model.Policy.
func (p *Planner) Dispatch(w *model.World, now int64, trigger model.Trigger, reporter int) model.Decision {
	w.Plan.Stats.Pressure = int64(p.marketPrice(w, now) / millionth)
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
	for _, oi := range orphans {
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
			if s.Pickup && p.w.Orders[s.Order].Status == model.Placed {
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
				c.planned--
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
	for _, oi := range orders {
		if c.lock > 0 && c.seq[0].Order == oi {
			continue // the courier is on its way to one of its stops
		}
		if p.w.Orders[oi].Status == model.Placed {
			before := *c
			before.seq = slices.Clone(c.seq)
			c.seq = without(c.seq, oi)
			if score, value, cost, ok := p.evaluate(c, c.seq); ok {
				c.planned--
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
	others := without(slices.Clone(c.seq), oi)
	pickedUp := p.w.Orders[oi].Status == model.PickedUp
	var best []model.Stop
	bestScore, bestValue, bestCost := c.score+epsilon, 0.0, 0.0
	try := func() {
		if score, value, cost, ok := p.evaluate(c, p.trial); ok && score > bestScore {
			best = append(best[:0], p.trial...)
			bestScore, bestValue, bestCost = score, value, cost
		}
	}
	n := len(others)
	for i := c.lock; i <= n; i++ {
		if pickedUp {
			p.trial = append(append(append(p.trial[:0], others[:i]...), model.Stop{Order: oi}), others[i:]...)
			try()
			continue
		}
		for j := i; j <= n; j++ {
			p.trial = append(append(p.trial[:0], others[:i]...), model.Stop{Order: oi, Pickup: true})
			p.trial = append(append(append(p.trial, others[i:j]...), model.Stop{Order: oi}), others[j:]...)
			try()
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
		drive := model.Travel(courier.Location, o.Pickup)
		empty := drive + max(0, o.ReadyAt-p.now-drive)
		stats := &p.w.Plan.Stats
		stats.Deadhead = (stats.Deadhead*31 + empty) / 32
	}
	d.sent[oi] = ci
	d.got[ci]++
	d.out.Dispatches = append(d.out.Dispatches, model.Assignment{Courier: ci, Order: oi})
}

// depart dispatches the orders couriers are about to leave for, sends any order
// past its promised_by to a courier that holds nothing, and returns the routes
// that follow from the plans.
func (p *Planner) depart(reporter int) model.Decision {
	d := &departures{p: p, sent: map[int]int{}, got: map[int]int{}}
	for ci := range p.couriers {
		c := &p.couriers[ci]
		if c.lock > 0 || len(c.seq) == 0 {
			continue // on its way, or nothing to do
		}
		next := c.seq[0]
		o := &p.w.Orders[next.Order]
		if o.Status != model.Placed || c.held >= c.capacity {
			continue
		}
		// A courier holding nothing can wait where it is. While courier time is
		// scarce it does so until it must leave, keeping the choice open.
		if c.held == 0 && (p.rate > 0 || p.p.LazyAlways) &&
			p.now+p.p.Lead < o.ReadyAt-model.Travel(c.from, o.Pickup) {
			continue
		}
		d.send(ci, next.Order)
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
				appended = append(appended, model.Stop{Order: a.Order, Pickup: true}, model.Stop{Order: a.Order})
			}
		}
		if !slices.Equal(route, appended) || ci == reporter && d.got[ci] > 0 {
			d.out.Routes = append(d.out.Routes, model.Route{Courier: ci, Stops: route})
		}
	}
	return d.out
}

// rushOverdue gives orders past their promised_by to the couriers that hold
// nothing: first those that can still earn something, the best paying per second
// of carrying first, then the hopeless ones, the shortest first.
func (p *Planner) rushOverdue(d *departures) {
	free := func(ci int) bool { return p.couriers[ci].held == 0 && d.got[ci] == 0 }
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
		carry := model.Travel(o.Pickup, o.Dropoff)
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
		c.seq = slices.Insert(c.seq, 0, model.Stop{Order: l.order, Pickup: true}, model.Stop{Order: l.order})
	}
}

// urgentScore rates giving an overdue order to an idle courier now: what the order
// still earns, less the courier time it takes and what the courier's own plan
// loses by waiting for it.
func (p *Planner) urgentScore(ci, oi int) float64 {
	c := &p.couriers[ci]
	o := &p.w.Orders[oi]
	toRest := model.Travel(c.from, o.Pickup)
	end := max(p.now+toRest, o.ReadyAt) + model.Travel(o.Pickup, o.Dropoff)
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
