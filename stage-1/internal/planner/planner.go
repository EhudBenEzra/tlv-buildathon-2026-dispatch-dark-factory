// Package planner is the dispatch policy of the service.
//
// Every accepted, undispatched order sits in the tentative queue of one courier.
// The planner scores a queue as the value its orders will earn minus the price of
// the courier time it consumes, and uses that one score for everything:
//
//   - admission: a new order goes where it raises the score most, and is refused
//     if even there it does not pay for the time it takes;
//   - re-planning: queued orders move or swap whenever that raises the total;
//   - dispatch: while couriers are scarce one is committed only when it has to
//     leave, so the plan stays open to better orders until then.
//
// The price of courier time follows demand. While the couriers can serve what is
// being asked of them it is zero and every deliverable order is taken.
// When demand exceeds capacity it rises to the earnings per second of the
// least valuable work that still fits, so that scarce courier time goes to the
// orders that are worth most per second.
//
// All decisions are deterministic functions of the world, so a restarted or
// imported service behaves like the original.
package planner

import (
	"cmp"
	"slices"

	"dispatch/internal/model"
)

// Params tunes the policy.
type Params struct {
	MaxQueue int // orders a single courier may have queued

	Window     int64   // seconds of demand history that price courier time
	Recent     int     // offers always considered, however old, up to MaxWindow
	MaxWindow  int64   // age beyond which an offer is forgotten
	MinWindow  int64   // shortest span the demand rate is computed over
	MinSamples int     // offers needed before demand is trusted
	Capacity   float64 // share of courier time assumed available to new work
	BusyFloor  float64 // share of committed couriers below which time is free
	BusyFull   float64 // share of committed couriers from which the full price applies
	Alpha      float64 // multiple of the marginal earnings rate charged for time

	MinGain    float64 // share of its price a new order must add to the plan
	WaitWeight float64 // cost of waiting at a restaurant, relative to driving
	EndWeight  float64 // cost of ending far from restaurants, relative to driving
	EndNearest int     // restaurants considered "near" a place

	Lead int64 // under pressure, seconds a courier leaves ahead of the last on-time moment

	// Work limits of one call, in orders evaluated while re-planning. They bound
	// the response time whatever the size of the day, and counting work rather
	// than time keeps every decision reproducible.
	TickWork     int
	EventWork    int
	InitDeadhead int64 // assumed unproductive seconds per job before any is seen
}

// Default is the tuned configuration.
func Default() Params {
	return Params{
		MaxQueue:     6,
		Window:       900,
		Recent:       60,
		MaxWindow:    3600,
		MinWindow:    600,
		MinSamples:   4,
		Capacity:     1.0,
		BusyFloor:    0.5,
		BusyFull:     0.9,
		Alpha:        0.85,
		MinGain:      0.5,
		WaitWeight:   0.5,
		EndWeight:    0.8,
		EndNearest:   8,
		Lead:         120,
		TickWork:     300_000,
		EventWork:    10_000,
		InitDeadhead: 1200,
	}
}

// Planner implements model.Policy. It keeps no state between calls other than
// reusable buffers; the engine serialises the calls.
type Planner struct {
	p Params

	// Buffers of the current call.
	w        *model.World
	now      int64
	rate     float64 // price of a courier second
	couriers []courierPlan
	reach    map[model.Location]float64
	work     int // re-planning work left in this call
	samples  []rated
}

// New builds a planner.
func New(p Params) *Planner { return &Planner{p: p, reach: map[model.Location]float64{}} }

// courierPlan is one courier during a call: where and when it is next free, its
// working queue and that queue's score.
type courierPlan struct {
	free  int64
	from  model.Location
	queue []int
	score float64
	value float64
}

type rated struct {
	density float64
	work    int64
}

// load prepares the buffers. Queued orders that can no longer be delivered in
// time are left out of the working queues; the plan itself is not touched.
func (p *Planner) load(w *model.World, now int64) {
	p.w, p.now = w, now
	clear(p.reach)
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	if cap(p.couriers) < len(w.Couriers) {
		p.couriers = make([]courierPlan, len(w.Couriers))
	}
	p.couriers = p.couriers[:len(w.Couriers)]
	committed := 0
	for i := range p.couriers {
		c := &p.couriers[i]
		c.free, c.from = freeAt(w, i, now)
		c.queue = c.queue[:0]
		t, at := c.free, c.from
		for _, oi := range w.Plan.Queues[i] {
			end, ok := arrival(&w.Orders[oi], t, at)
			if !ok {
				continue
			}
			c.queue = append(c.queue, oi)
			t, at = end, w.Orders[oi].Dropoff
		}
		if len(c.queue) > 0 || w.Couriers[i].Order != model.NoIndex {
			committed++
		}
	}
	p.rate = float64(w.Plan.Stats.Pressure) / 1e6 * p.scarcity(committed, len(w.Couriers))
	for i := range p.couriers {
		c := &p.couriers[i]
		c.score, c.value, _ = p.evaluate(c, c.queue, model.NoIndex, 0, model.NoIndex)
	}
}

// scarcity is the share of the demand price that applies, given how many couriers
// are committed right now: demand statistics lag, and while couriers stand free
// their time has little other use.
func (p *Planner) scarcity(committed, couriers int) float64 {
	if couriers == 0 {
		return 1
	}
	share := float64(committed) / float64(couriers)
	return min(max((share-p.p.BusyFloor)/(p.p.BusyFull-p.p.BusyFloor), 0), 1)
}

// freeAt predicts when and where a courier can start its next order.
func freeAt(w *model.World, i int, now int64) (int64, model.Location) {
	c := &w.Couriers[i]
	if c.Order == model.NoIndex {
		return now, c.Location
	}
	o := &w.Orders[c.Order]
	var end int64
	if c.Status == model.ToPickup {
		pickup := max(o.DispatchedAt+model.Travel(c.Location, o.Pickup), o.ReadyAt, now)
		end = pickup + model.Travel(o.Pickup, o.Dropoff)
	} else {
		end = o.PickedUpAt + model.Travel(o.Pickup, o.Dropoff)
	}
	return max(end, now), o.Dropoff
}

// arrival is when a courier free at time t at a place would deliver the order, and
// whether that plan is allowed: dispatched no later than promised_by and
// delivered while the order still has a value that is not negative.
func arrival(o *model.Order, t int64, from model.Location) (int64, bool) {
	if t > o.PromisedBy {
		return 0, false
	}
	pickup := max(t+model.Travel(from, o.Pickup), o.ReadyAt)
	end := pickup + model.Travel(o.Pickup, o.Dropoff)
	return end, end <= o.PromisedBy+model.LateWindow
}

// evaluate scores a courier carrying the queue in turn, with order ins placed
// before position pos (if ins is set) and order skip left out (if skip is set).
// It reports false if some order could not be delivered in time.
func (p *Planner) evaluate(c *courierPlan, queue []int, ins, pos, skip int) (score, value float64, ok bool) {
	t, at := c.free, c.from
	var cost float64
	n := len(queue)
	p.work -= n + 1
	for k := 0; k <= n; k++ {
		oi := model.NoIndex
		if k == pos && ins != model.NoIndex {
			oi = ins
		}
		for {
			if oi != model.NoIndex {
				o := &p.w.Orders[oi]
				if t > o.PromisedBy {
					return 0, 0, false
				}
				toRest := model.Travel(at, o.Pickup)
				reached := t + toRest
				pickup := max(reached, o.ReadyAt)
				carry := model.Travel(o.Pickup, o.Dropoff)
				end := pickup + carry
				if end > o.PromisedBy+model.LateWindow {
					return 0, 0, false
				}
				value += float64(model.DeliveredValue(o.Price, o.PromisedBy, end))
				cost += float64(toRest+carry) + p.p.WaitWeight*float64(pickup-reached)
				t, at = end, o.Dropoff
			}
			if k == n || oi == queue[k] || queue[k] == skip {
				break
			}
			oi = queue[k]
		}
	}
	if p.rate == 0 {
		return value, value, true
	}
	cost += p.p.EndWeight * p.remoteness(at)
	return value - p.rate*cost, value, true
}

// remoteness is the mean travel time from a place to the restaurants nearest it,
// an estimate of the empty drive to the next order.
func (p *Planner) remoteness(l model.Location) float64 {
	if p.p.EndWeight == 0 {
		return 0
	}
	if v, ok := p.reach[l]; ok {
		return v
	}
	var nearest [16]int64
	k := min(p.p.EndNearest, len(nearest), len(p.w.Restaurants))
	n := 0
	for i := range p.w.Restaurants {
		d := model.Travel(l, p.w.Restaurants[i].Location)
		if n == k && d >= nearest[n-1] {
			continue
		}
		if n < k {
			n++
		}
		j := n - 1
		for j > 0 && nearest[j-1] > d {
			nearest[j] = nearest[j-1]
			j--
		}
		nearest[j] = d
	}
	var sum int64
	for _, d := range nearest[:n] {
		sum += d
	}
	v := 0.0
	if n > 0 {
		v = float64(sum) / float64(n)
	}
	p.reach[l] = v
	return v
}

// placement is a position in a courier's queue and what putting an order there
// adds to the plan.
type placement struct {
	courier, pos  int
	delta, gained float64
	score, value  float64
}

// bestPlacement finds where order oi raises the total score most, looking only for
// placements that add more than floor. Ties go to the lowest courier and the
// earliest position.
func (p *Planner) bestPlacement(oi int, floor float64) (placement, bool) {
	o := &p.w.Orders[oi]
	best := placement{courier: model.NoIndex, delta: floor}
	latestPickup := o.PromisedBy - model.Travel(o.Pickup, o.Dropoff) + model.LateWindow
	for ci := range p.couriers {
		c := &p.couriers[ci]
		if len(c.queue) >= p.p.MaxQueue || c.free > o.PromisedBy ||
			c.free+model.Travel(c.from, o.Pickup) > latestPickup {
			continue
		}
		for pos := 0; pos <= len(c.queue); pos++ {
			score, value, ok := p.evaluate(c, c.queue, oi, pos, model.NoIndex)
			if ok && score-c.score > best.delta {
				best = placement{ci, pos, score - c.score, value - c.value, score, value}
			}
		}
	}
	return best, best.courier != model.NoIndex
}

func (p *Planner) insert(oi int, at placement) {
	c := &p.couriers[at.courier]
	c.queue = slices.Insert(c.queue, at.pos, oi)
	c.score, c.value = at.score, at.value
}

// commit writes the working queues back to the plan.
func (p *Planner) commit() {
	for i := range p.couriers {
		p.w.Plan.Queues[i] = append(p.w.Plan.Queues[i][:0], p.couriers[i].queue...)
	}
}

// Admit implements model.Policy.
func (p *Planner) Admit(w *model.World, now int64, idx int) bool {
	o := &w.Orders[idx]
	stats := &w.Plan.Stats
	if stats.Total == 0 {
		stats.Deadhead = p.p.InitDeadhead
	}
	stats.Add(model.Sample{At: now, Price: o.Price, Work: model.Travel(o.Pickup, o.Dropoff) + stats.Deadhead})
	stats.Pressure = int64(p.marketPrice(w, now) * 1e6)

	p.load(w, now)
	best, ok := p.bestPlacement(idx, 0)
	if !ok || best.gained < p.p.MinGain*float64(o.Price) {
		return false
	}
	p.insert(idx, best)
	p.commit()
	return true
}

// marketPrice is what a courier second is worth given recent demand: zero while
// the offered work fits the couriers, otherwise the earnings per second of the
// last order that still fits when the best paying work is taken first.
func (p *Planner) marketPrice(w *model.World, now int64) float64 {
	stats := &w.Plan.Stats
	p.samples = p.samples[:0]
	oldest := now
	for back := 0; back < len(stats.Samples); back++ {
		s := stats.Samples[(stats.Total-1-int64(back))%model.SampleCap]
		age := now - s.At
		if age > p.p.MaxWindow || age > p.p.Window && back >= p.p.Recent {
			break // samples are in time order, so all older ones are out too
		}
		oldest = min(oldest, s.At)
		p.samples = append(p.samples, rated{float64(s.Price) / float64(max(s.Work, 1)), s.Work})
	}
	if len(p.samples) < p.p.MinSamples {
		return 0
	}
	span := max(now-oldest, p.p.MinWindow)
	room := p.p.Capacity * float64(len(w.Couriers)) * float64(span)
	slices.SortFunc(p.samples, func(a, b rated) int {
		switch {
		case a.density > b.density:
			return -1
		case a.density < b.density:
			return 1
		default:
			return int(a.work - b.work)
		}
	})
	var used float64
	for _, s := range p.samples {
		used += float64(s.work)
		if used > room {
			return p.p.Alpha * s.density
		}
	}
	return 0
}

// Dispatch implements model.Policy.
func (p *Planner) Dispatch(w *model.World, now int64, trigger model.Trigger) []model.Assignment {
	stats := &w.Plan.Stats
	stats.Pressure = int64(p.marketPrice(w, now) * 1e6)
	p.load(w, now)
	p.work = p.p.EventWork
	if trigger == model.OnTick {
		p.work = p.p.TickWork
	}
	p.adoptOrphans()
	p.relocate()
	if trigger == model.OnTick {
		p.exchange()
	}
	out := p.depart()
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

// adoptOrphans queues pending orders that are in no queue, best paying first.
func (p *Planner) adoptOrphans() {
	queued := 0
	for i := range p.couriers {
		queued += len(p.couriers[i].queue)
	}
	if queued == len(p.w.Pending) {
		return
	}
	in := make(map[int]bool, queued)
	for i := range p.couriers {
		for _, oi := range p.couriers[i].queue {
			in[oi] = true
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
		return int(p.w.Orders[b].Price - p.w.Orders[a].Price)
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

// relocate moves queued orders to better positions.
func (p *Planner) relocate() {
	const epsilon = 1.0
	n := len(p.couriers)
	start := p.rotation(n)
	for step := 0; step < n; step++ {
		c := &p.couriers[(start+step)%n]
		for pos := 0; pos < len(c.queue) && p.work > 0; pos++ {
			oi := c.queue[pos]
			score, value, ok := p.evaluate(c, c.queue, model.NoIndex, 0, oi)
			if !ok {
				continue
			}
			loss := c.score - score
			before := *c
			c.queue = slices.Delete(c.queue, pos, pos+1)
			c.score, c.value = score, value
			if best, found := p.bestPlacement(oi, loss+epsilon); found {
				p.insert(oi, best)
				continue
			}
			c.queue = slices.Insert(c.queue, pos, oi)
			c.score, c.value = before.score, before.value
		}
	}
}

// exchange swaps pairs of orders between couriers where that raises the total.
func (p *Planner) exchange() {
	const epsilon = 1.0
	n := len(p.couriers)
	start := p.rotation(n)
	for step := 0; step < n; step++ {
		a := (start + step) % n
		ca := &p.couriers[a]
		for i := 0; i < len(ca.queue); i++ {
			x := &p.w.Orders[ca.queue[i]]
			for off := 1; off < n-step; off++ {
				if p.work <= 0 {
					return
				}
				cb := &p.couriers[(a+off)%n]
				for j := 0; j < len(cb.queue); j++ {
					ox, oy := ca.queue[i], cb.queue[j]
					y := &p.w.Orders[oy]
					// Cheap reachability test before scoring both queues.
					p.work--
					if !p.reachable(cb, x) || !p.reachable(ca, y) {
						continue
					}
					ca.queue[i], cb.queue[j] = oy, ox
					sa, va, okA := p.evaluate(ca, ca.queue, model.NoIndex, 0, model.NoIndex)
					if okA {
						sb, vb, okB := p.evaluate(cb, cb.queue, model.NoIndex, 0, model.NoIndex)
						if okB && sa+sb > ca.score+cb.score+epsilon {
							ca.score, ca.value, cb.score, cb.value = sa, va, sb, vb
							x = y
							continue
						}
					}
					ca.queue[i], cb.queue[j] = ox, oy
				}
			}
		}
	}
}

func (p *Planner) reachable(c *courierPlan, o *model.Order) bool {
	return c.free <= o.PromisedBy &&
		c.free+model.Travel(c.from, o.Pickup)+model.Travel(o.Pickup, o.Dropoff) <= o.PromisedBy+model.LateWindow
}

// depart sends idle couriers on their way: to the next order of their queue (at
// once while courier time is free, otherwise only when it is time to leave, so
// that the choice stays open), and to any order that is past its promised_by.
func (p *Planner) depart() []model.Assignment {
	var out []model.Assignment
	busy := make([]bool, len(p.couriers))
	taken := map[int]bool{}
	send := func(ci, oi int) {
		o := &p.w.Orders[oi]
		toRest := model.Travel(p.w.Couriers[ci].Location, o.Pickup)
		wasted := toRest + max(0, o.ReadyAt-p.now-toRest)
		stats := &p.w.Plan.Stats
		stats.Deadhead = (stats.Deadhead*31 + wasted) / 32
		out = append(out, model.Assignment{Courier: ci, Order: oi})
		busy[ci], taken[oi] = true, true
	}
	for ci := range p.couriers {
		c := &p.couriers[ci]
		if p.w.Couriers[ci].Status != model.Idle || len(c.queue) == 0 {
			continue
		}
		oi := c.queue[0]
		o := &p.w.Orders[oi]
		leaveBy := o.ReadyAt - model.Travel(c.from, o.Pickup)
		if p.rate == 0 || p.now+p.p.Lead >= leaveBy {
			c.queue = slices.Delete(c.queue, 0, 1)
			send(ci, oi)
		}
	}
	p.rushOverdue(busy, taken, send)
	return out
}

// rushOverdue gives orders past their promised_by to the couriers that are still
// idle: first those that can still earn something, the best paying per second of
// carrying first, then the hopeless ones, the shortest first.
func (p *Planner) rushOverdue(busy []bool, taken map[int]bool, send func(courier, order int)) {
	free := 0
	for ci := range p.couriers {
		if !busy[ci] && p.w.Couriers[ci].Status == model.Idle {
			free++
		}
	}
	if free == 0 {
		return
	}
	type late struct {
		order int
		worth float64
	}
	var overdue []late
	for _, oi := range p.w.Pending {
		o := &p.w.Orders[oi]
		if taken[oi] || o.PromisedBy >= p.now {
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
	for _, l := range overdue[:min(free, len(overdue))] {
		best := model.NoIndex
		var bestScore float64
		for ci := range p.couriers {
			if busy[ci] || p.w.Couriers[ci].Status != model.Idle {
				continue
			}
			if s := p.urgentScore(ci, l.order); best == model.NoIndex || s > bestScore {
				best, bestScore = ci, s
			}
		}
		for i := range p.couriers {
			p.couriers[i].queue = slices.DeleteFunc(p.couriers[i].queue, func(x int) bool { return x == l.order })
		}
		send(best, l.order)
	}
}

// urgentScore rates giving an overdue order to an idle courier now: what the order
// still earns, less the courier time it takes and what the courier's own queue
// loses by waiting for it.
func (p *Planner) urgentScore(ci, oi int) float64 {
	c := &p.couriers[ci]
	o := &p.w.Orders[oi]
	toRest := model.Travel(c.from, o.Pickup)
	carry := model.Travel(o.Pickup, o.Dropoff)
	end := max(p.now+toRest, o.ReadyAt) + carry
	score := float64(model.DeliveredValue(o.Price, o.PromisedBy, end)) - p.rate*float64(end-p.now)
	t, at := end, o.Dropoff
	for _, next := range c.queue {
		n := &p.w.Orders[next]
		if arrive, ok := arrival(n, t, at); ok {
			score += float64(model.DeliveredValue(n.Price, n.PromisedBy, arrive))
			t, at = arrive, n.Dropoff
		}
	}
	return score - c.value
}
