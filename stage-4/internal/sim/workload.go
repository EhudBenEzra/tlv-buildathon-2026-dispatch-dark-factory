package sim

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// Scenario describes a family of days.
type Scenario struct {
	Name        string
	Restaurants int
	Couriers    int
	Orders      int
	Day         int64 // seconds over which orders arrive
	Area        int   // side of the square that restaurants and couriers occupy
	Radius      int   // largest drop-off offset from the restaurant, 0 = anywhere in the area
	Clusters    int   // restaurants gather around this many centres, 0 = uniform
	Peaks       bool  // lunch and dinner rushes instead of a steady flow
	SkewPrices  bool  // many cheap and a few expensive orders instead of uniform prices
	PrepMin     int   // preparation times are drawn from [PrepMin, PrepMax);
	PrepMax     int   // both zero means 300 to 1500 seconds
	Seats       []int // courier capacities, drawn at random; empty means all 1

	Traffic   string  // name of a traffic profile, empty for none
	Shifts    string  // name of a shift pattern, empty for no shifts
	Scheduled float64 // share of orders placed for a later time
	Ahead     int64   // how far past the earliest possible time they may be wanted
	Late      float64 // share of reports that reach the service late
	LateMax   int64   // longest such delay, 600 seconds if 0

	Two     float64 // share of orders from two restaurants
	Cancels float64 // share of orders whose customer tries to cancel them
	Patient int64   // longest a customer waits before cancelling, 900 seconds if 0
	Offline float64 // share of couriers that go offline during the day
	Undo    float64 // share of stops first reported by mistake and then taken back
}

// Day is one generated day.
type Day struct {
	Reset  engine.ResetBody
	Orders []OrderRequest // ascending by At

	// Offline holds, per courier, when it stops taking work, 0 for never.
	Offline []int64

	seed    uint64
	late    float64
	lateMax int64
	undo    float64
}

// stream is the random numbers that belong to one stop of an order: they depend
// only on the day, the order and the stop, so that every policy meets the same
// luck.
func (d *Day) stream(salt uint64, request int, s string) *rand.Rand {
	n := uint64(request) * 4
	switch s {
	case engine.ActionPickup:
		n++
	case engine.ActionSecondPickup:
		n += 2
	}
	return rand.New(rand.NewPCG(d.seed^salt, n))
}

// mistake reports whether the courier app reports this stop by mistake before
// making it, how far into the leg and how long until it takes the report back.
func (d *Day) mistake(request int, action string) (ok bool, into float64, until int64) {
	if d.undo == 0 {
		return false, 0, 0
	}
	r := d.stream(0x7f4a7c15, request, action)
	if r.Float64() >= d.undo {
		return false, 0, 0
	}
	return true, r.Float64(), 1 + r.Int64N(180)
}

// delay is how long the report of one stop of an order is held up, 0 mostly. It
// depends only on the day, the order and the stop, so that every policy meets the
// same gaps in signal.
func (d *Day) delay(request int, action string) int64 {
	if d.late == 0 {
		return 0
	}
	// The two kinds of stop of a one-restaurant order draw as they did before
	// there was a third.
	stream := uint64(request) * 2
	switch action {
	case engine.ActionPickup:
		stream++
	case engine.ActionSecondPickup:
		stream += 1 << 40
	}
	r := rand.New(rand.NewPCG(d.seed^0x5bd1e995, stream))
	if r.Float64() >= d.late {
		return 0
	}
	return 1 + r.Int64N(d.lateMax)
}

// OrderRequest is an order a customer will place.
type OrderRequest struct {
	At         int64
	Restaurant int
	Dropoff    model.Location
	Price      int64
	Scheduled  bool
	Ahead      int64 // a scheduled order's time past the earliest possible one
	Two        bool  // part of it comes from Second
	Second     int
	CancelIn   int64 // how long after placing it the customer cancels, 0 for never
}

// Generate builds the day a scenario and seed describe.
func (s Scenario) Generate(seed uint64) Day {
	r := rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
	origin := (model.MapMax + 1 - s.Area) / 2
	clamp := func(v int) int { return min(max(v, 0), model.MapMax) }
	anywhere := func() model.Location {
		return model.Location{X: origin + r.IntN(s.Area), Y: origin + r.IntN(s.Area)}
	}
	var centres []model.Location
	for range s.Clusters {
		centres = append(centres, anywhere())
	}
	clustered := func() model.Location {
		if len(centres) == 0 {
			return anywhere()
		}
		c := centres[r.IntN(len(centres))]
		spread := float64(s.Area) / 14
		return model.Location{
			X: clamp(c.X + int(r.NormFloat64()*spread)),
			Y: clamp(c.Y + int(r.NormFloat64()*spread)),
		}
	}

	prepMin, prepMax := s.PrepMin, s.PrepMax
	if prepMax == 0 {
		prepMin, prepMax = 300, 1500
	}

	d := Day{seed: seed, late: s.Late, lateMax: s.LateMax, undo: s.Undo}
	if d.lateMax == 0 {
		d.lateMax = 600
	}
	d.Reset.OpsToken = "ops"
	d.Reset.Traffic = trafficProfile(s.Traffic, s.Day, seed)
	for i := range s.Restaurants {
		d.Reset.Restaurants = append(d.Reset.Restaurants, model.Restaurant{
			ID: fmt.Sprintf("r%03d", i), Location: clustered(), PrepSeconds: int64(prepMin + r.IntN(prepMax-prepMin)),
		})
	}
	for i := range s.Couriers {
		courier := engine.CourierSeed{ID: fmt.Sprintf("c%03d", i), Location: clustered(), Token: fmt.Sprintf("tc%03d", i)}
		if len(s.Seats) > 0 {
			courier.Capacity = s.Seats[r.IntN(len(s.Seats))]
		}
		d.Reset.Couriers = append(d.Reset.Couriers, courier)
	}
	d.Reset.Customers = []model.Customer{{ID: "u1", Token: "tu1"}}

	at := func() int64 {
		if !s.Peaks || r.Float64() < 0.4 {
			return int64(r.Float64() * float64(s.Day))
		}
		centre := 0.3
		if r.Float64() < 0.5 {
			centre = 0.75
		}
		t := (centre + r.NormFloat64()*0.06) * float64(s.Day)
		return int64(min(max(t, 0), float64(s.Day-1)))
	}
	for range s.Orders {
		ri := r.IntN(s.Restaurants)
		rl := d.Reset.Restaurants[ri].Location
		drop := anywhere()
		if s.Radius > 0 {
			dx := r.IntN(2*s.Radius+1) - s.Radius
			dy := r.IntN(2*s.Radius+1) - s.Radius
			drop = model.Location{X: clamp(rl.X + dx), Y: clamp(rl.Y + dy)}
		}
		price := int64(model.MinPrice + r.IntN(14000))
		if s.SkewPrices {
			price = int64(math.Exp(8.4 + r.NormFloat64()*0.8))
			price = min(max(price, model.MinPrice), model.MaxPrice)
		}
		d.Orders = append(d.Orders, OrderRequest{At: at(), Restaurant: ri, Dropoff: drop, Price: price})
	}
	// Drawn apart, so that a day differs from the same day without these
	// features in nothing else.
	extra := rand.New(rand.NewPCG(seed, 0x2545f4914f6cdd1d))
	ahead := s.Ahead
	if ahead == 0 {
		ahead = 3 * 3600
	}
	for i := range d.Orders {
		if extra.Float64() < s.Scheduled {
			d.Orders[i].Scheduled = true
			d.Orders[i].Ahead = extra.Int64N(ahead + 1)
		}
	}
	for i := range d.Reset.Couriers {
		d.Reset.Couriers[i].Shift = shiftOf(s.Shifts, i, len(d.Reset.Couriers), s.Day, extra)
	}
	s.disrupt(&d)
	slices.SortStableFunc(d.Orders, func(a, b OrderRequest) int { return int(a.At - b.At) })
	return d
}

// disrupt adds what goes wrong on a day, and the second restaurants, drawn apart
// from everything else for the same reason as above.
func (s Scenario) disrupt(d *Day) {
	r := rand.New(rand.NewPCG(d.seed, 0x94d049bb133111eb))
	patient := s.Patient
	if patient == 0 {
		patient = 900
	}
	for i := range d.Orders {
		o := &d.Orders[i]
		if len(d.Reset.Restaurants) > 1 && r.Float64() < s.Two {
			// The nearest of a few, since a second restaurant is usually close.
			first := d.Reset.Restaurants[o.Restaurant].Location
			best := -1
			for range 6 {
				j := r.IntN(len(d.Reset.Restaurants) - 1)
				if j >= o.Restaurant {
					j++
				}
				if best < 0 || model.Blocks(first, d.Reset.Restaurants[j].Location) <
					model.Blocks(first, d.Reset.Restaurants[best].Location) {
					best = j
				}
			}
			o.Two, o.Second = true, best
		}
		if r.Float64() < s.Cancels {
			o.CancelIn = 1 + r.Int64N(patient)
		}
	}
	d.Offline = make([]int64, len(d.Reset.Couriers))
	// The last courier stays, so that a day can always be finished.
	for i := range max(len(d.Offline)-1, 0) {
		if r.Float64() < s.Offline {
			d.Offline[i] = 1 + int64((0.05+0.85*r.Float64())*float64(s.Day))
		}
	}
}

// Capacity mixes of the scenarios.
var (
	one   []int // every courier takes one order
	two   = []int{2}
	three = []int{3}
	four  = []int{4}
	mixed = []int{1, 2, 3, 4}
)

// Scenarios is the standard set the comparison runs: small and large days, few and
// many couriers, short and long trips, steady and peaked demand, and capacities
// from one order per courier to four.
func Scenarios() []Scenario {
	const day = 12 * 3600
	return []Scenario{
		{Name: "tiny-3c", Restaurants: 5, Couriers: 3, Orders: 60, Day: 4 * 3600, Area: 60, Radius: 20, Seats: mixed},
		{Name: "few-couriers-cap1", Restaurants: 40, Couriers: 8, Orders: 600, Day: day, Area: 80, Radius: 25, Seats: one},
		{Name: "few-couriers-cap4", Restaurants: 40, Couriers: 8, Orders: 600, Day: day, Area: 80, Radius: 25, Seats: four},
		{Name: "small-balanced", Restaurants: 30, Couriers: 20, Orders: 600, Day: day, Area: 80, Radius: 30, Seats: mixed},
		{Name: "many-couriers-light", Restaurants: 100, Couriers: 150, Orders: 1000, Day: day, Area: 150, Radius: 30, Seats: two},
		{Name: "light-wide-map", Restaurants: 150, Couriers: 200, Orders: 800, Day: day, Area: 400, Radius: 0, Seats: mixed},
		{Name: "mid-local-cap1", Restaurants: 120, Couriers: 60, Orders: 1800, Day: day, Area: 150, Radius: 30, Seats: one},
		{Name: "mid-local-cap3", Restaurants: 120, Couriers: 40, Orders: 2400, Day: day, Area: 150, Radius: 30, Seats: three},
		{Name: "mid-clustered-peaks", Restaurants: 150, Couriers: 60, Orders: 2500, Day: day, Area: 250, Radius: 30, Clusters: 6, Peaks: true, Seats: mixed},
		{Name: "full-local", Restaurants: 300, Couriers: 120, Orders: 5000, Day: day, Area: 150, Radius: 30, Seats: mixed},
		{Name: "full-wide-local", Restaurants: 300, Couriers: 200, Orders: 5000, Day: day, Area: 400, Radius: 40, Peaks: true, Seats: mixed},
		{Name: "full-uniform", Restaurants: 300, Couriers: 200, Orders: 5000, Day: day, Area: 400, Radius: 0, Seats: mixed},
		{Name: "full-downtown", Restaurants: 300, Couriers: 60, Orders: 5000, Day: day, Area: 50, Radius: 15, Peaks: true, Seats: mixed},
		{Name: "full-uniform-cap1", Restaurants: 300, Couriers: 200, Orders: 5000, Day: day, Area: 400, Radius: 0, Seats: one},
		{Name: "overload-uniform", Restaurants: 100, Couriers: 40, Orders: 3000, Day: day, Area: 150, Radius: 0, Seats: two},
		{Name: "skewed-prices", Restaurants: 100, Couriers: 25, Orders: 2000, Day: day, Area: 120, Radius: 35, SkewPrices: true, Peaks: true, Seats: mixed},
		{Name: "short-day-burst", Restaurants: 60, Couriers: 40, Orders: 1500, Day: 3 * 3600, Area: 100, Radius: 30, Seats: four},
	}
}

// Holdout is a set of unlike days that played no part in tuning the planner.
func Holdout() []Scenario {
	const day = 10 * 3600
	return []Scenario{
		{Name: "one-courier", Restaurants: 3, Couriers: 1, Orders: 120, Day: day, Area: 40, Radius: 15, Seats: three},
		{Name: "five-couriers-wide", Restaurants: 20, Couriers: 5, Orders: 300, Day: day, Area: 400, Radius: 40, Seats: two},
		{Name: "instant-prep", Restaurants: 50, Couriers: 20, Orders: 1200, Day: day, Area: 100, Radius: 30, PrepMin: 0, PrepMax: 60, Seats: mixed},
		{Name: "slow-prep", Restaurants: 50, Couriers: 20, Orders: 1200, Day: day, Area: 100, Radius: 30, PrepMin: 1800, PrepMax: 3600, Seats: four},
		{Name: "short-hops", Restaurants: 80, Couriers: 8, Orders: 3000, Day: day, Area: 40, Radius: 4, Seats: three},
		{Name: "one-restaurant", Restaurants: 1, Couriers: 15, Orders: 900, Day: day, Area: 100, Radius: 40, Seats: four},
		{Name: "large-skewed-wide", Restaurants: 300, Couriers: 120, Orders: 5000, Day: day, Area: 300, Radius: 60, SkewPrices: true, Peaks: true, Seats: mixed},
		{Name: "few-restaurants-clusters", Restaurants: 12, Couriers: 40, Orders: 1500, Day: day, Area: 300, Radius: 50, Clusters: 3, Seats: two},
		{Name: "burst-hour", Restaurants: 100, Couriers: 100, Orders: 2000, Day: 3600, Area: 120, Radius: 30, Seats: one},
		{Name: "sparse-trickle", Restaurants: 40, Couriers: 10, Orders: 60, Day: day, Area: 250, Radius: 40, Seats: mixed},
		{Name: "small-day-cap1", Restaurants: 10, Couriers: 6, Orders: 250, Day: 6 * 3600, Area: 60, Radius: 20, Seats: one},
	}
}

// Conditions is the set of days with what stage 3 adds: traffic, shifts,
// scheduled orders and late reports, one at a time and together.
func Conditions() []Scenario {
	const day = 12 * 3600
	base := func(name string, couriers, orders int) Scenario {
		return Scenario{Name: name, Restaurants: 80, Couriers: couriers, Orders: orders, Day: day,
			Area: 120, Radius: 30, Seats: mixed}
	}
	with := func(s Scenario, change func(*Scenario)) Scenario {
		change(&s)
		return s
	}
	return []Scenario{
		with(base("traffic-rush", 20, 700), func(s *Scenario) { s.Traffic = "rush" }),
		with(base("traffic-heavy", 60, 2000), func(s *Scenario) { s.Traffic = "heavy"; s.Seats = three }),
		with(base("traffic-quick", 30, 2400), func(s *Scenario) { s.Traffic = "quick" }),
		with(base("traffic-minutely", 50, 2000), func(s *Scenario) { s.Traffic = "minutely"; s.Seats = two }),
		with(base("shifts-halves", 60, 2000), func(s *Scenario) { s.Shifts = "halves" }),
		with(base("shifts-staggered", 60, 2000), func(s *Scenario) { s.Shifts = "staggered"; s.Seats = one }),
		with(base("shifts-short", 80, 2000), func(s *Scenario) { s.Shifts = "short" }),
		with(base("shifts-peaks", 60, 2500), func(s *Scenario) { s.Shifts = "peaks"; s.Peaks = true }),
		with(base("shifts-mixed-few", 8, 300), func(s *Scenario) { s.Shifts = "mixed" }),
		with(base("shifts-gap", 30, 900), func(s *Scenario) { s.Shifts = "gap"; s.Seats = four }),
		with(base("scheduled-20", 30, 1800), func(s *Scenario) { s.Scheduled = 0.2 }),
		with(base("scheduled-50", 40, 2400), func(s *Scenario) { s.Scheduled = 0.5; s.Peaks = true }),
		with(base("scheduled-all", 30, 1500), func(s *Scenario) { s.Scheduled = 1 }),
		with(base("late-30", 30, 1500), func(s *Scenario) { s.Late = 0.3 }),
		with(base("late-most", 20, 800), func(s *Scenario) { s.Late = 0.8; s.LateMax = 1800 }),
		with(base("all-mid", 60, 2500), func(s *Scenario) {
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "rush", "staggered", 0.3, 0.2
		}),
		with(base("all-full", 200, 5000), func(s *Scenario) {
			s.Restaurants, s.Area, s.Radius, s.Peaks = 300, 300, 40, true
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "rush", "mixed", 0.25, 0.15
		}),
		with(base("all-tight", 20, 1500), func(s *Scenario) {
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "heavy", "halves", 0.3, 0.2
		}),
		with(base("all-light", 100, 1000), func(s *Scenario) {
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "quick", "staggered", 0.3, 0.1
		}),
		with(base("all-tiny", 4, 90), func(s *Scenario) {
			s.Restaurants, s.Day, s.Area, s.Radius = 6, 6*3600, 60, 20
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "rush", "halves", 0.3, 0.2
		}),
	}
}

// Unseen is a second set of such days that played no part in tuning.
func Unseen() []Scenario {
	const day = 10 * 3600
	return []Scenario{
		{Name: "two-couriers-shifts", Restaurants: 4, Couriers: 2, Orders: 150, Day: day, Area: 40, Radius: 15,
			Seats: three, Shifts: "halves"},
		{Name: "ramp-wide", Restaurants: 200, Couriers: 100, Orders: 3000, Day: day, Area: 300, Radius: 40,
			Seats: mixed, Traffic: "ramp"},
		{Name: "scheduled-peaks-cap1", Restaurants: 80, Couriers: 60, Orders: 1500, Day: day, Area: 120, Radius: 30,
			Peaks: true, Scheduled: 0.6, Ahead: 3600},
		{Name: "scheduled-far", Restaurants: 40, Couriers: 30, Orders: 1500, Day: day, Area: 100, Radius: 30,
			Seats: mixed, Scheduled: 0.7, Ahead: 8 * 3600},
		{Name: "short-shifts-heavy", Restaurants: 200, Couriers: 120, Orders: 4000, Day: day, Area: 150, Radius: 30,
			Seats: mixed, Shifts: "short", Traffic: "heavy"},
		{Name: "all-minutely-full", Restaurants: 300, Couriers: 150, Orders: 5000, Day: day, Area: 250, Radius: 40,
			Seats: mixed, Shifts: "mixed", Traffic: "minutely", Scheduled: 0.2, Late: 0.3},
		{Name: "all-overload", Restaurants: 100, Couriers: 40, Orders: 3000, Day: day, Area: 150, Radius: 0,
			Seats: two, Peaks: true, Shifts: "peaks", Traffic: "rush", Scheduled: 0.15, Late: 0.1},
		{Name: "all-downtown", Restaurants: 300, Couriers: 60, Orders: 5000, Day: day, Area: 50, Radius: 15,
			Seats: mixed, Peaks: true, Shifts: "staggered", Traffic: "rush", Scheduled: 0.3, Late: 0.1},
		{Name: "gap-scheduled", Restaurants: 30, Couriers: 20, Orders: 700, Day: day, Area: 80, Radius: 25,
			Seats: mixed, Shifts: "gap", Scheduled: 0.5},
		{Name: "late-long-cap4", Restaurants: 60, Couriers: 30, Orders: 1500, Day: day, Area: 100, Radius: 30,
			Seats: four, Late: 0.5, LateMax: 3600},
		{Name: "skewed-all", Restaurants: 100, Couriers: 40, Orders: 2000, Day: day, Area: 200, Radius: 40,
			Seats: mixed, SkewPrices: true, Shifts: "mixed", Traffic: "ramp", Scheduled: 0.3, Late: 0.1},
		{Name: "burst-short-shifts", Restaurants: 60, Couriers: 90, Orders: 1500, Day: 3 * 3600, Area: 100, Radius: 30,
			Seats: two, Shifts: "short", Scheduled: 0.2},
	}
}
