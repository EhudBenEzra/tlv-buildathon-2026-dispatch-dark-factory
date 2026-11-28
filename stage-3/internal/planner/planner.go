// Package planner is the dispatch policy of the service.
//
// Every courier has a plan: the stops of its route, interleaved with the pickups
// and drop-offs of orders the planner means to give it. The planner scores a plan
// as the value its orders will earn minus the price of the courier time it
// consumes, and uses that one score for everything:
//
//   - admission: a new order's two stops go where they raise a score most, and the
//     order is refused if even there it does not pay for the time it adds;
//   - re-planning: orders not yet dispatched move between couriers, and the stops
//     of a courier are re-sequenced, whenever that raises the total;
//   - dispatch: an order is dispatched only when its courier is about to leave for
//     it, so it can still move to a better place until then.
//
// The price of courier time follows demand. While the couriers can serve what is
// being asked of them only a token base price applies, which chooses between
// places that earn the same. When demand exceeds capacity the price rises to the
// earnings per second of the least valuable work that still fits, counting how
// much of its own time an order really adds once orders share trips; only this
// part of it can make an order not worth taking.
//
// All decisions are deterministic functions of the world, so a restarted or
// imported service behaves like the original. Work per call is limited by
// counting evaluated stops, not by a clock.
package planner

import (
	"math"
	"slices"

	"dispatch/internal/model"
)

// Params tunes the policy.
type Params struct {
	Extra int // orders a plan may hold beyond the courier's capacity

	Window      int64   // seconds of demand history that price courier time
	Recent      int     // offers always considered, however old, up to MaxWindow
	MaxWindow   int64   // age beyond which an offer is forgotten
	MinWindow   int64   // shortest span the demand rate is computed over
	MinSamples  int     // offers needed before demand is trusted
	Capacity    float64 // share of courier time assumed available to new work
	BusyFloor   float64 // share of courier load below which time is free
	BusyFull    float64 // share of courier load from which the full price applies
	LoadPerSeat float64 // load a courier bears for each seat beyond the first
	Alpha       float64 // multiple of the marginal earnings rate charged for time
	BaseRate    float64 // price of a courier second even without pressure

	MinGain    float64 // share of its price a new order must add to the plan
	WaitWeight float64 // cost of waiting at a restaurant, relative to driving
	EndWeight  float64 // cost of ending far from restaurants, relative to driving
	EndNearest int     // restaurants considered "near" a place

	Lead int64 // seconds a courier leaves ahead of the last on-time moment

	// Work limits of one call, in stops evaluated while re-planning. They are
	// what bounds the time a call holds the engine: requests queue behind one
	// another, so 50 ticks in flight against a full backlog must fit in the
	// second each has.
	TickWork  int
	EventWork int

	InitDeadhead int64   // assumed empty seconds per order before any is seen
	InitSharing  float64 // assumed share of its own time an order adds
}

// Default is the tuned configuration.
func Default() Params {
	return Params{
		Extra:        3,
		Window:       900,
		Recent:       60,
		MaxWindow:    3600,
		MinWindow:    600,
		MinSamples:   4,
		Capacity:     1.0,
		BusyFloor:    0.7,
		BusyFull:     1.0,
		LoadPerSeat:  0.5,
		Alpha:        0.8,
		BaseRate:     0.05,
		MinGain:      0.45,
		WaitWeight:   1.2,
		EndWeight:    1.0,
		EndNearest:   12,
		Lead:         400,
		TickWork:     120_000,
		EventWork:    20_000,
		InitDeadhead: 1200,
		InitSharing:  0.5,
	}
}

const millionth = 1e-6

// Planner implements model.Policy. It keeps no state between calls other than
// reusable buffers; the engine serialises the calls.
type Planner struct {
	p Params

	// Buffers of the current call.
	w        *model.World
	now      int64
	rate     float64 // price of a courier second
	pressure float64 // the part of it that demand causes
	couriers []courierPlan
	reach    []float32 // remoteness by place, -1 where not yet worked out
	surveyed uint64    // fingerprint of the restaurants reach was computed for
	work     int       // re-planning work left in this call
	prefix   []walk
	trial    []model.Stop
	samples  []rated
}

// New builds a planner.
func New(p Params) *Planner { return &Planner{p: p} }

// courierPlan is one courier during a call.
type courierPlan struct {
	at       int64 // when it leaves, or left, for its first stop
	from     model.Location
	lock     int // leading stops that may not change: 1 while on its way
	capacity int
	held     int // orders it holds
	planned  int // orders in the plan that it does not hold yet
	seq      []model.Stop
	score    float64
	value    float64
	cost     float64
}

// walk is a courier part of the way through a plan.
type walk struct {
	t     int64
	pos   model.Location
	load  int // orders held at this point of the plan
	value float64
	cost  float64
}

// step moves a courier on to the next stop. It reports false if the stop breaks a
// rule: more orders than the courier may hold, leaving for a pickup after
// promised_by, or delivering an order it need not take more than 1,800 s late.
func (p *Planner) step(c *courierPlan, w *walk, s model.Stop) bool {
	p.work--
	o := &p.w.Orders[s.Order]
	optional := o.Status == model.Placed
	place := o.Location(s.Pickup)
	if optional && s.Pickup {
		if w.t > o.PromisedBy || w.load >= c.capacity {
			return false
		}
		w.load++
	}
	drive := model.Travel(w.pos, place)
	arrive := max(w.t+drive, p.now)
	leave := arrive
	if s.Pickup {
		leave = max(arrive, o.ReadyAt)
	} else {
		if optional && arrive > o.PromisedBy+model.LateWindow {
			return false
		}
		w.value += float64(model.DeliveredValue(o.Price, o.PromisedBy, arrive))
		w.load--
	}
	w.cost += float64(drive) + p.p.WaitWeight*float64(leave-arrive)
	w.t, w.pos = leave, place
	return true
}

func (c *courierPlan) start() walk { return walk{t: c.at, pos: c.from, load: c.held} }

// finish turns the end of a walk into the score and cost of the plan walked.
func (p *Planner) finish(w *walk) (score, cost float64) {
	if p.rate == 0 {
		// Time is free, so where the courier ends up does not matter.
		return w.value, w.cost
	}
	cost = w.cost + p.p.EndWeight*p.remoteness(w.pos)
	return w.value - p.rate*cost, cost
}

// evaluate scores a courier making the stops in turn.
func (p *Planner) evaluate(c *courierPlan, seq []model.Stop) (score, value, cost float64, ok bool) {
	w := c.start()
	for _, s := range seq {
		if !p.step(c, &w, s) {
			return 0, 0, 0, false
		}
	}
	score, cost = p.finish(&w)
	return score, w.value, cost, true
}

func (p *Planner) rescore(c *courierPlan) {
	c.score, c.value, c.cost, _ = p.evaluate(c, c.seq)
}

const mapSide = model.MapMax + 1

// surveyMap forgets what is known about places if the restaurants have changed.
func (p *Planner) surveyMap() {
	// FNV-1a over the restaurant locations, which is all that remoteness reads.
	sum := uint64(14695981039346656037)
	for i := range p.w.Restaurants {
		l := p.w.Restaurants[i].Location
		sum = (sum ^ uint64(l.X*mapSide+l.Y)) * 1099511628211
	}
	if p.reach != nil && sum == p.surveyed {
		return
	}
	if p.reach == nil {
		p.reach = make([]float32, mapSide*mapSide)
	}
	for i := range p.reach {
		p.reach[i] = -1
	}
	p.surveyed = sum
}

// remoteness is the mean travel time from a place to the restaurants nearest it,
// an estimate of the empty drive to the next order.
func (p *Planner) remoteness(l model.Location) float64 {
	slot := l.X*mapSide + l.Y
	if v := p.reach[slot]; v >= 0 {
		return float64(v)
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
	var v float32
	if n > 0 {
		v = float32(sum) / float32(n)
	}
	p.reach[slot] = v
	return float64(v)
}

// placement is where an undispatched order would go in a courier's plan, and what
// that adds to it.
type placement struct {
	courier         int
	pickup, dropoff int // positions in the present plan the stops go in front of
	delta, gained   float64
	score, value    float64
	cost            float64
}

// placeIn improves best with any placement of order oi, which is not dispatched,
// in the plan of courier ci that adds more to its score.
func (p *Planner) placeIn(ci, oi int, best *placement) {
	c := &p.couriers[ci]
	o := &p.w.Orders[oi]
	// No later than this must the courier reach the restaurant.
	latest := o.PromisedBy - model.Travel(o.Pickup, o.Dropoff) + model.LateWindow
	if c.planned >= c.capacity+p.p.Extra || c.at > o.PromisedBy ||
		c.at+model.Travel(c.from, o.Pickup) > latest {
		return
	}
	n := len(c.seq)
	// prefix[k] is the courier just before stop k of its present plan.
	p.prefix = append(p.prefix[:0], c.start())
	for _, s := range c.seq {
		w := p.prefix[len(p.prefix)-1]
		if !p.step(c, &w, s) {
			return
		}
		p.prefix = append(p.prefix, w)
	}
	end := p.prefix[n]
	for i := c.lock; i <= n; i++ {
		w := p.prefix[i]
		if w.t > o.PromisedBy {
			break // later positions are left for later still
		}
		if !p.step(c, &w, model.Stop{Order: oi, Pickup: true}) {
			continue
		}
		if w.t > latest {
			continue
		}
		for j := i; ; j++ {
			d := w
			if p.step(c, &d, model.Stop{Order: oi}) && p.rest(c, &d, j, &end) {
				score, cost := p.finish(&d)
				if delta := score - c.score; delta > best.delta {
					*best = placement{ci, i, j, delta, d.value - c.value, score, d.value, cost}
				}
			}
			// Carry the order past the next stop of the plan.
			if j == n || !p.step(c, &w, c.seq[j]) {
				break
			}
		}
	}
}

// rest walks the stops of the present plan from position j on. Once the courier is
// back on the schedule of that plan, what remains is known.
func (p *Planner) rest(c *courierPlan, w *walk, j int, end *walk) bool {
	for m := j; m < len(c.seq); m++ {
		if !p.step(c, w, c.seq[m]) {
			return false
		}
		if was := &p.prefix[m+1]; w.t == was.t && w.load == was.load {
			w.value += end.value - was.value
			w.cost += end.cost - was.cost
			w.t, w.pos = end.t, end.pos
			break
		}
	}
	return true
}

// bestPlacement finds where order oi raises the total score by more than floor.
// Ties go to the lowest courier and the earliest positions.
func (p *Planner) bestPlacement(oi int, floor float64) (placement, bool) {
	best := placement{courier: model.NoIndex, delta: floor}
	for ci := range p.couriers {
		p.placeIn(ci, oi, &best)
	}
	return best, best.courier != model.NoIndex
}

func (p *Planner) insert(oi int, at placement) {
	c := &p.couriers[at.courier]
	c.seq = slices.Insert(c.seq, at.dropoff, model.Stop{Order: oi})
	c.seq = slices.Insert(c.seq, at.pickup, model.Stop{Order: oi, Pickup: true})
	c.planned++
	c.score, c.value, c.cost = at.score, at.value, at.cost
}

func without(seq []model.Stop, oi int) []model.Stop {
	return slices.DeleteFunc(seq, func(s model.Stop) bool { return s.Order == oi })
}

// ---- reading and writing the plan ----

// load prepares the buffers from the world. Each plan is the stored one brought up
// to date: stops no longer needed are gone, the courier's route is in it in the
// route's order, and orders it could no longer deliver are left out.
func (p *Planner) load(w *model.World, now int64, reporter int) {
	p.w, p.now = w, now
	p.surveyMap()
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	if cap(p.couriers) < len(w.Couriers) {
		p.couriers = make([]courierPlan, len(w.Couriers))
	}
	p.couriers = p.couriers[:len(w.Couriers)]
	claimed := map[int]int{} // undispatched order to the first courier planning it
	var share float64
	for i := range p.couriers {
		c, courier := &p.couriers[i], &w.Couriers[i]
		*c = courierPlan{
			at: now, from: courier.Location, capacity: courier.Capacity,
			held: len(courier.Held), seq: c.seq[:0],
		}
		if len(courier.Route) > 0 && i != reporter {
			c.at, c.lock = courier.LeftAt, 1
		}
		p.merge(c, i, claimed)
		p.dropImpossible(c)
		orders := c.held + c.planned
		seats := 1 + p.p.LoadPerSeat*float64(c.capacity-1)
		share += min(float64(orders)/seats, 1)
	}
	if len(p.couriers) > 0 {
		share /= float64(len(p.couriers))
	}
	scarcity := min(max((share-p.p.BusyFloor)/(p.p.BusyFull-p.p.BusyFloor), 0), 1)
	// Demand statistics lag: while couriers stand free their time has little
	// other use.
	p.pressure = float64(w.Plan.Stats.Pressure) * millionth * scarcity
	p.rate = p.pressure + p.p.BaseRate
	for i := range p.couriers {
		p.rescore(&p.couriers[i])
	}
}

// merge builds the working plan of a courier: the stored plan, with the stops of
// the route taking the places of the held stops in the route's order.
func (p *Planner) merge(c *courierPlan, i int, claimed map[int]int) {
	courier := &p.w.Couriers[i]
	route := courier.Route
	next := 0
	for _, s := range p.w.Plan.Queues[i] {
		o := &p.w.Orders[s.Order]
		switch {
		case o.Status == model.Placed:
			if owner, taken := claimed[s.Order]; !taken || owner == i {
				claimed[s.Order] = i
				c.seq = append(c.seq, s)
			}
		case o.Courier == i && next < len(route) && slices.Contains(route, s):
			c.seq = append(c.seq, route[next])
			next++
		}
	}
	c.seq = append(c.seq, route[next:]...)
	if c.lock > 0 && c.seq[0] != route[0] {
		k := slices.Index(c.seq, route[0])
		c.seq = slices.Insert(slices.Delete(c.seq, k, k+1), 0, route[0])
	}
}

// dropImpossible removes undispatched orders that the courier could no longer take
// as planned, and plans that are not a pickup followed by a drop-off.
func (p *Planner) dropImpossible(c *courierPlan) {
	for k := 0; k < len(c.seq); k++ {
		s := c.seq[k]
		if p.w.Orders[s.Order].Status != model.Placed {
			continue
		}
		first := slices.IndexFunc(c.seq, func(x model.Stop) bool { return x.Order == s.Order })
		if first == k {
			pair := s.Pickup
			count := 0
			for _, x := range c.seq {
				if x.Order == s.Order {
					count++
				}
			}
			if !pair || count != 2 || !slices.Contains(c.seq[k+1:], model.Stop{Order: s.Order}) {
				c.seq = without(c.seq, s.Order)
				k = -1
				continue
			}
		}
	}
	for {
		w := c.start()
		bad := -1
		for _, s := range c.seq {
			if !p.step(c, &w, s) {
				bad = s.Order
				break
			}
		}
		if bad < 0 {
			break
		}
		c.seq = without(c.seq, bad)
	}
	c.planned = 0
	for _, s := range c.seq {
		if s.Pickup && p.w.Orders[s.Order].Status == model.Placed {
			c.planned++
		}
	}
}

// commit writes the working plans back.
func (p *Planner) commit() {
	for i := range p.couriers {
		p.w.Plan.Queues[i] = append(p.w.Plan.Queues[i][:0], p.couriers[i].seq...)
	}
}

// ---- admission ----

// Admit implements model.Policy.
func (p *Planner) Admit(w *model.World, now int64, idx int) bool {
	o := &w.Orders[idx]
	stats := &w.Plan.Stats
	if stats.Total == 0 {
		stats.Deadhead = p.p.InitDeadhead
	}
	if stats.Sharing == 0 {
		stats.Sharing = int64(p.p.InitSharing / millionth)
	}
	work := model.Travel(o.Pickup, o.Dropoff) + stats.Deadhead
	stats.Add(model.Sample{At: now, Price: o.Price, Work: work})
	stats.Pressure = int64(p.marketPrice(w, now) / millionth)

	p.load(w, now, model.NoIndex)
	// The order goes to the place that scores best. Whether it is worth taking
	// depends on what it earns there and, while courier time is scarce, on the
	// time it takes from other work.
	best, ok := p.bestPlacement(idx, math.Inf(-1))
	if !ok || best.gained < p.p.MinGain*float64(o.Price) {
		return false
	}
	added := best.cost - p.couriers[best.courier].cost
	if best.gained <= p.pressure*added {
		return false
	}
	sharing := min(max(added/float64(max(work, 1)), 0.05), 2)
	stats.Sharing = (stats.Sharing*31 + int64(sharing/millionth)) / 32
	p.insert(idx, best)
	p.commit()
	return true
}

type rated struct {
	density float64
	work    float64
}

// marketPrice is what a courier second is worth given recent demand: zero while
// the offered work fits the couriers, otherwise the earnings per second of the
// last order that still fits when the best paying work is taken first.
func (p *Planner) marketPrice(w *model.World, now int64) float64 {
	stats := &w.Plan.Stats
	sharing := float64(stats.Sharing) * millionth
	if sharing <= 0 {
		sharing = p.p.InitSharing
	}
	p.samples = p.samples[:0]
	oldest := now
	for back := 0; back < len(stats.Samples); back++ {
		s := stats.Samples[(stats.Total-1-int64(back))%model.SampleCap]
		age := now - s.At
		if age > p.p.MaxWindow || age > p.p.Window && back >= p.p.Recent {
			break // samples are in time order, so all older ones are out too
		}
		oldest = min(oldest, s.At)
		work := max(float64(s.Work)*sharing, 1)
		p.samples = append(p.samples, rated{float64(s.Price) / work, work})
	}
	if len(p.samples) < p.p.MinSamples {
		return 0
	}
	span := max(now-oldest, p.p.MinWindow)
	room := p.p.Capacity * float64(len(w.Couriers)) * float64(span)
	slices.SortFunc(p.samples, func(a, b rated) int {
		switch {
		case a.density > b.density || a.density == b.density && a.work < b.work:
			return -1
		case a.density < b.density || a.work > b.work:
			return 1
		default:
			return 0
		}
	})
	var used float64
	for _, s := range p.samples {
		used += s.work
		if used > room {
			return p.p.Alpha * s.density
		}
	}
	return 0
}
