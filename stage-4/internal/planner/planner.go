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
// Travel takes the rate in force when a courier would leave. A scheduled order is
// not set out for before its food is nearly ready, and the wait until then costs
// nothing, so other work fills it. A courier is given orders only while on shift:
// shortly before the end it is handed what its plan holds, including pickups it
// will only set out for a little after the end, since a courier finishes its
// route.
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

	Early   int64   // seconds a courier sets out for a scheduled order before it must
	Horizon int64   // how far apart in ready time two orders still compete for a plan
	MaxPlan int     // orders a plan may hold in all, however far apart
	Future  float64 // share of the price of time charged to orders scheduled beyond the horizon

	LagWeight float64 // share of the usual report delay assumed after every stop

	Overrun  int64 // how long after its shift a courier may set out for a pickup
	Handover int64 // how long before its end a courier is given what its plan holds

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
		Early:        420,
		Horizon:      1800,
		MaxPlan:      40,
		Future:       0.5,
		LagWeight:    1.2,
		Overrun:      1800,
		Handover:     90,
		TickWork:     120_000,
		EventWork:    20_000,
		InitDeadhead: 1200,
		InitSharing:  0.5,
	}
}

const (
	millionth = 1e-6
	lagUnit   = 1024 // parts of a second in which the report delay is averaged
	maxLag    = 1800 // longest delay counted in the average
)

// noEnd stands for the end of the shift of a courier that has none: later than
// any time, with room to add to it.
const noEnd = int64(1) << 62

// Planner implements model.Policy. It keeps no state between calls other than
// reusable buffers; the engine serialises the calls.
type Planner struct {
	p Params

	// Buffers of the current call.
	w        *model.World
	now      int64
	lag      int64   // seconds a courier is assumed to wait at a stop it has made
	rate     float64 // price of a courier second
	pressure float64 // the part of it that demand causes
	couriers []courierPlan
	reach    []float32 // remoteness by place, -1 where not yet worked out
	surveyed uint64    // fingerprint of the restaurants reach was computed for
	work     int       // re-planning work left in this call
	prefix   []walk
	trial    []model.Stop
	samples  []rated
	marks    []uint8 // scratch value per order, all zero between uses
	owner    []int32 // while loading, one more than the courier whose plan has the order
	claimed  []int   // the orders that have an owner
	steps    int64   // stops evaluated since the planner was built
}

// Steps is the number of stops the planner has evaluated since it was built: a
// measure of its work that does not depend on the machine.
func (p *Planner) Steps() int64 { return p.steps }

// New builds a planner.
func New(p Params) *Planner { return &Planner{p: p} }

// courierPlan is one courier during a call.
type courierPlan struct {
	at       int64 // when it leaves, or left, for its first stop
	from     model.Location
	lock     int // leading stops that may not change: 1 while on its way
	capacity int
	held     int   // orders it holds
	planned  int   // orders in the plan that it does not hold yet
	timed    int   // how many of those are scheduled
	end      int64 // when its shift ends, noEnd without one
	onShift  bool  // it may be given orders now
	over     bool  // its shift has ended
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
	// atEnd is one more than the orders held when the walk passes the end of the
	// shift, 0 before it does. late counts the orders it then sets out for, which
	// must be handed over before the shift ends.
	atEnd, late int
}

// travel is the time of a trip started at time at.
func (p *Planner) travel(a, b model.Location, at int64) int64 { return p.w.Traffic.Travel(a, b, at) }

// setOut is when a courier free at time t at a place leaves for the pickup of a
// scheduled order: no earlier than needed to be there as the food is ready.
func (p *Planner) setOut(t int64, from model.Location, o *model.Order) int64 {
	leave := o.ReadyAt - p.travel(from, o.Pickup, t) - p.p.Early
	if leave <= t {
		return t
	}
	// The traffic may differ by then.
	return max(t, o.ReadyAt-p.travel(from, o.Pickup, leave)-p.p.Early)
}

// step moves a courier on to the next stop. It reports false if the stop breaks a
// rule: more orders than the courier may hold, leaving for a pickup after
// promised_by or too long after the shift, or delivering an order it need not
// take more than 1,800 s late.
func (p *Planner) step(c *courierPlan, w *walk, s model.Stop) bool {
	p.work--
	p.steps++
	o := &p.w.Orders[s.Order]
	optional := o.Status == model.Placed
	place := o.Location(s.Pickup)
	depart := w.t
	if optional && s.Pickup && o.Scheduled {
		depart = p.setOut(w.t, w.pos, o)
	}
	if depart >= c.end && w.atEnd == 0 {
		w.atEnd = w.load + 1
	}
	if optional && s.Pickup {
		if depart > o.PromisedBy || w.load >= c.capacity {
			return false
		}
		if depart >= c.end {
			// Only an order handed over before the end can still be set out for.
			if c.over || depart >= c.end+p.p.Overrun || w.atEnd+w.late > c.capacity {
				return false
			}
			w.late++
		}
		w.load++
	}
	drive := p.travel(w.pos, place, depart)
	arrive := max(depart+drive, p.now)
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
	// Where reports are often late, so is the courier's departure.
	w.cost += float64(drive+p.lag) + p.p.WaitWeight*float64(leave-arrive)
	w.t, w.pos = leave+p.lag, place
	return true
}

func (c *courierPlan) start() walk { return walk{t: c.at, pos: c.from, load: c.held} }

// finish turns the end of a walk into the score and cost of the plan walked.
func (p *Planner) finish(c *courierPlan, w *walk) (score, cost float64) {
	if p.rate == 0 {
		// Time is free, so where the courier ends up does not matter.
		return w.value, w.cost
	}
	cost = w.cost
	// Where a courier ends its shift does not matter either.
	if w.t < c.end-p.p.Horizon/3 {
		cost += p.p.EndWeight * p.remoteness(w.pos) * float64(p.w.Traffic.Rate(w.t)) / model.SecondsBlock
	}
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
	score, cost = p.finish(c, &w)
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
// at the rate of a day without traffic: an estimate of the empty drive to the
// next order.
func (p *Planner) remoteness(l model.Location) float64 {
	slot := l.X*mapSide + l.Y
	if v := p.reach[slot]; v >= 0 {
		return float64(v)
	}
	var nearest [16]int64
	k := min(p.p.EndNearest, len(nearest), len(p.w.Restaurants))
	n := 0
	for i := range p.w.Restaurants {
		d := model.SecondsBlock * model.Blocks(l, p.w.Restaurants[i].Location)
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
	if c.over || c.at > o.PromisedBy || c.at >= c.end+p.p.Overrun || p.crowded(c, o) {
		return
	}
	// No later than this must the courier leave the restaurant, however light
	// the traffic.
	fastest := p.w.Traffic.Fastest()
	latest := o.PromisedBy - fastest*model.Blocks(o.Pickup, o.Dropoff) + model.LateWindow
	if c.at+fastest*model.Blocks(c.from, o.Pickup) > latest {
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
		if w.t > o.PromisedBy || w.t >= c.end+p.p.Overrun {
			break // later positions are left for later still
		}
		if o.Scheduled && i < n && p.prefix[i+1].t < o.ReadyAt-p.p.Horizon {
			continue // the courier is done with the next stop long before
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
				score, cost := p.finish(c, &d)
				if delta := score - c.score; delta > best.delta {
					*best = placement{ci, i, j, delta, d.value - c.value, score, d.value, cost}
				}
			}
			// Carry the order past the next stop of the plan.
			if j == n || !p.step(c, &w, c.seq[j]) {
				break
			}
			// Not even straight from here would the order arrive in time.
			if w.t+fastest*model.Blocks(w.pos, o.Dropoff) > o.PromisedBy+model.LateWindow {
				break
			}
		}
	}
}

// crowded reports whether a plan already holds as many orders competing with this
// one as it should. Orders wanted far apart in time do not compete.
func (p *Planner) crowded(c *courierPlan, o *model.Order) bool {
	limit := c.capacity + p.p.Extra
	if c.planned < limit {
		return false
	}
	if c.planned >= p.p.MaxPlan || !o.Scheduled && c.timed == 0 {
		return true
	}
	near := 0
	for _, s := range c.seq {
		x := &p.w.Orders[s.Order]
		if !s.Pickup || x.Status != model.Placed {
			continue
		}
		if gap := x.ReadyAt - o.ReadyAt; gap <= p.p.Horizon && gap >= -p.p.Horizon {
			near++
		}
	}
	return near >= limit
}

// rest walks the stops of the present plan from position j on. Once the courier is
// back on the schedule of that plan, what remains is known.
func (p *Planner) rest(c *courierPlan, w *walk, j int, end *walk) bool {
	for m := j; m < len(c.seq); m++ {
		if !p.step(c, w, c.seq[m]) {
			return false
		}
		if was := &p.prefix[m+1]; w.t == was.t && w.load == was.load && w.atEnd == was.atEnd && w.late == was.late {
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
	p.count(c, oi, 1)
	c.score, c.value, c.cost = at.score, at.value, at.cost
}

// count records that an order not yet dispatched joins a plan, or with -1 leaves
// it.
func (p *Planner) count(c *courierPlan, oi, by int) {
	c.planned += by
	if p.w.Orders[oi].Scheduled {
		c.timed += by
	}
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
	p.lag = int64(p.p.LagWeight * float64(w.Plan.Stats.Lag) / lagUnit)
	p.surveyMap()
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	if cap(p.couriers) < len(w.Couriers) {
		p.couriers = make([]courierPlan, len(w.Couriers))
	}
	p.couriers = p.couriers[:len(w.Couriers)]
	if missing := len(w.Orders) - len(p.marks); missing > 0 {
		p.marks = append(p.marks, make([]uint8, missing)...)
		p.owner = append(p.owner, make([]int32, len(p.marks)-len(p.owner))...)
	}
	var share float64
	working := 0
	for i := range p.couriers {
		c, courier := &p.couriers[i], &w.Couriers[i]
		*c = courierPlan{
			at: now, from: courier.Location, capacity: courier.Capacity,
			held: len(courier.Held), seq: c.seq[:0],
			end: noEnd, onShift: courier.OnShift(now),
		}
		if s := courier.Shift; s != nil {
			c.at, c.end, c.over = max(now, s.Start), s.End, now >= s.End
		}
		if len(courier.Route) > 0 && i != reporter {
			c.at, c.lock = courier.LeftAt, 1
		}
		p.merge(c, i)
		p.dropImpossible(c)
		if p.working(courier, now) {
			orders := c.held + c.planned
			seats := 1 + p.p.LoadPerSeat*float64(c.capacity-1)
			share += min(float64(orders)/seats, 1)
			working++
		}
	}
	if working > 0 {
		share /= float64(working)
	}
	// The claims of the plans on undispatched orders are done with.
	for _, oi := range p.claimed {
		p.owner[oi] = 0
	}
	p.claimed = p.claimed[:0]
	scarcity := min(max((share-p.p.BusyFloor)/(p.p.BusyFull-p.p.BusyFloor), 0), 1)
	// Demand statistics lag: while couriers stand free their time has little
	// other use.
	p.pressure = float64(w.Plan.Stats.Pressure) * millionth * scarcity
	p.rate = p.pressure + p.p.BaseRate
	for i := range p.couriers {
		p.rescore(&p.couriers[i])
	}
}

// working reports whether a courier is on shift now or will be soon, and so
// takes part in meeting the present demand.
func (p *Planner) working(c *model.Courier, now int64) bool {
	return c.Shift == nil || c.Shift.End > now && c.Shift.Start <= now+p.p.Window
}

// merge builds the working plan of a courier: the stored plan, with the stops of
// the route taking the places of the held stops in the route's order. An order
// not dispatched stays with the first courier that plans it.
func (p *Planner) merge(c *courierPlan, i int) {
	courier := &p.w.Couriers[i]
	route := courier.Route
	next := 0
	for _, s := range p.w.Plan.Queues[i] {
		o := &p.w.Orders[s.Order]
		switch {
		case o.Status == model.Placed:
			if p.owner[s.Order] == 0 {
				p.owner[s.Order] = int32(i + 1)
				p.claimed = append(p.claimed, s.Order)
			}
			if p.owner[s.Order] == int32(i+1) {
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
	// How far each undispatched order is through "a pickup, then a drop-off".
	const picked, whole, broken = 1, 2, 3
	for _, s := range c.seq {
		if p.w.Orders[s.Order].Status != model.Placed {
			continue
		}
		switch seen := p.marks[s.Order]; {
		case s.Pickup && seen == 0:
			p.marks[s.Order] = picked
		case !s.Pickup && seen == picked:
			p.marks[s.Order] = whole
		default:
			p.marks[s.Order] = broken
		}
	}
	// A courier whose shift has ended can be given nothing more.
	p.trial = p.trial[:0]
	for _, s := range c.seq {
		if p.w.Orders[s.Order].Status != model.Placed || !c.over && p.marks[s.Order] == whole {
			p.trial = append(p.trial, s)
		}
	}
	for _, s := range c.seq {
		p.marks[s.Order] = 0
	}
	c.seq = append(c.seq[:0], p.trial...)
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
	c.planned, c.timed = 0, 0
	for _, s := range c.seq {
		if s.Pickup && p.w.Orders[s.Order].Status == model.Placed {
			p.count(c, s.Order, 1)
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
	work := w.Traffic.Travel(o.Pickup, o.Dropoff, o.ReadyAt) + stats.Deadhead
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
	charge := p.pressure
	if o.Scheduled && o.ReadyAt > now+p.p.Horizon {
		charge *= p.p.Future // it is for a time whose demand is not known yet
	}
	if best.gained <= charge*added {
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
	couriers := 0
	for i := range w.Couriers {
		if p.working(&w.Couriers[i], now) {
			couriers++
		}
	}
	room := p.p.Capacity * float64(couriers) * float64(span)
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
