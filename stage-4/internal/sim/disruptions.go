package sim

// Disruptions is the set of days with what stage 4 adds: cancellations, couriers
// going offline, reports taken back and orders from two restaurants, one at a time
// and together, without and with the conditions of stage 3.
func Disruptions() []Scenario {
	const day = 12 * 3600
	base := func(name string, couriers, orders int, change func(*Scenario)) Scenario {
		s := Scenario{Name: name, Restaurants: 80, Couriers: couriers, Orders: orders, Day: day,
			Area: 120, Radius: 30, Seats: mixed}
		change(&s)
		return s
	}
	return []Scenario{
		base("cancel-10", 30, 1500, func(s *Scenario) { s.Cancels = 0.1 }),
		base("cancel-half-tight", 15, 1500, func(s *Scenario) { s.Cancels, s.Patient = 0.5, 1800 }),
		base("offline-quarter", 40, 1800, func(s *Scenario) { s.Offline = 0.25 }),
		base("offline-most", 60, 1500, func(s *Scenario) { s.Offline = 0.7; s.Seats = four }),
		base("undo-5", 30, 1500, func(s *Scenario) { s.Undo = 0.05 }),
		base("undo-30", 20, 900, func(s *Scenario) { s.Undo = 0.3; s.Seats = three }),
		base("two-20", 40, 1800, func(s *Scenario) { s.Two = 0.2 }),
		base("two-all", 50, 1500, func(s *Scenario) { s.Two = 1 }),
		base("two-cap1", 60, 1500, func(s *Scenario) { s.Two = 0.5; s.Seats = one }),
		base("new-mid", 50, 2200, func(s *Scenario) {
			s.Two, s.Cancels, s.Offline, s.Undo = 0.25, 0.08, 0.15, 0.04
		}),
		base("new-tiny", 4, 90, func(s *Scenario) {
			s.Restaurants, s.Day, s.Area, s.Radius = 6, 6*3600, 60, 20
			s.Two, s.Cancels, s.Offline, s.Undo = 0.3, 0.1, 0.3, 0.1
		}),
		base("new-light", 100, 1000, func(s *Scenario) {
			s.Two, s.Cancels, s.Offline, s.Undo = 0.3, 0.1, 0.2, 0.05
		}),
		base("new-overload", 25, 2500, func(s *Scenario) {
			s.Two, s.Cancels, s.Offline, s.Undo, s.Peaks = 0.25, 0.15, 0.15, 0.03, true
		}),
		base("all-four-mid", 60, 2500, func(s *Scenario) {
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "rush", "staggered", 0.25, 0.2
			s.Two, s.Cancels, s.Offline, s.Undo = 0.25, 0.08, 0.15, 0.04
		}),
		base("all-four-full", 200, 5000, func(s *Scenario) {
			s.Restaurants, s.Area, s.Radius, s.Peaks = 300, 300, 40, true
			s.Traffic, s.Shifts, s.Scheduled, s.Late = "rush", "mixed", 0.2, 0.15
			s.Two, s.Cancels, s.Offline, s.Undo = 0.2, 0.08, 0.1, 0.03
		}),
	}
}

// DisruptionsUnseen is a second such set, of other shapes, which set none of the
// planner's parameters: four of its days served once to reject two further ones.
func DisruptionsUnseen() []Scenario {
	const day = 10 * 3600
	return []Scenario{
		{Name: "one-courier-new", Restaurants: 3, Couriers: 2, Orders: 120, Day: day, Area: 40, Radius: 15,
			Seats: three, Two: 0.4, Cancels: 0.15, Offline: 1, Undo: 0.1},
		{Name: "wide-two", Restaurants: 200, Couriers: 120, Orders: 2500, Day: day, Area: 300, Radius: 40,
			Seats: mixed, Two: 0.6, Cancels: 0.05},
		{Name: "downtown-new", Restaurants: 300, Couriers: 60, Orders: 5000, Day: day, Area: 50, Radius: 15,
			Seats: mixed, Peaks: true, Two: 0.2, Cancels: 0.1, Offline: 0.2, Undo: 0.02},
		{Name: "uniform-new-cap2", Restaurants: 150, Couriers: 150, Orders: 3000, Day: day, Area: 250, Radius: 0,
			Seats: two, Two: 0.15, Cancels: 0.08, Offline: 0.15, Undo: 0.03},
		{Name: "scheduled-cancels", Restaurants: 40, Couriers: 30, Orders: 1500, Day: day, Area: 100, Radius: 30,
			Seats: mixed, Scheduled: 0.6, Ahead: 4 * 3600, Cancels: 0.3, Patient: 3 * 3600, Two: 0.2},
		{Name: "burst-offline", Restaurants: 100, Couriers: 100, Orders: 2000, Day: 3600, Area: 120, Radius: 30,
			Seats: one, Offline: 0.4, Cancels: 0.1},
		{Name: "clusters-undo", Restaurants: 12, Couriers: 40, Orders: 1500, Day: day, Area: 300, Radius: 50,
			Clusters: 3, Seats: two, Undo: 0.15, Two: 0.2},
		{Name: "instant-new", Restaurants: 50, Couriers: 20, Orders: 1200, Day: day, Area: 100, Radius: 30,
			PrepMin: 0, PrepMax: 60, Seats: mixed, Two: 0.3, Cancels: 0.2, Offline: 0.2, Undo: 0.05},
		{Name: "shifts-offline", Restaurants: 80, Couriers: 50, Orders: 1800, Day: day, Area: 120, Radius: 30,
			Seats: mixed, Shifts: "short", Offline: 0.35, Undo: 0.03, Two: 0.15},
		{Name: "full-new", Restaurants: 300, Couriers: 200, Orders: 5000, Day: day, Area: 400, Radius: 40,
			Seats: mixed, Peaks: true, Shifts: "halves", Traffic: "minutely", Scheduled: 0.15, Late: 0.2,
			Two: 0.3, Cancels: 0.1, Offline: 0.2, Undo: 0.05},
	}
}
