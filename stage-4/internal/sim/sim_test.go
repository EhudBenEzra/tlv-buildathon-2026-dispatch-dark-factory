package sim_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"dispatch/internal/engine"
	"dispatch/internal/model"
	"dispatch/internal/planner"
	"dispatch/internal/sim"
)

func ours() model.Policy { return planner.New(planner.Default()) }

// TestRulesAndBaseline plays small days of unlike shapes. Run checks the dispatch
// rules after every response; over the days of each shape the planner must also
// not end behind the starting policy of the specification. Single days of very small
// fleets are noisy, so the comparison needs a handful of them.
func TestRulesAndBaseline(t *testing.T) {
	var scenarios []sim.Scenario
	for _, s := range append(sim.Scenarios(), sim.Holdout()...) {
		if s.Orders <= 1500 {
			scenarios = append(scenarios, s)
		}
	}
	if testing.Short() {
		scenarios = scenarios[:3]
	}
	rows, err := sim.Compare(scenarios, []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, ours)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if gap := sim.Gap(r.Base, r.Ours); gap < 0 {
			t.Errorf("%s: planner %d is behind the baseline %d", r.Scenario.Name, r.Ours.Value, r.Base.Value)
		}
	}
}

// scaled is a scenario with at most the given number of orders, its couriers and
// restaurants reduced in proportion.
func scaled(s sim.Scenario, orders int) sim.Scenario {
	if s.Orders > orders {
		s.Couriers = max(s.Couriers*orders/s.Orders, 2)
		s.Restaurants = max(s.Restaurants*orders/s.Orders, 3)
		s.Day = max(s.Day*int64(orders)/int64(s.Orders), 4*3600)
		s.Orders = orders
	}
	return s
}

// TestConditionsRulesAndBaseline plays small days with traffic, shifts, scheduled
// orders and late reports under both policies. Every response is checked against
// the rules, every estimate of an order under way against the apps own, and over
// the days of each shape the planner must not end behind the starting policy.
func TestConditionsRulesAndBaseline(t *testing.T) {
	scenarios := append(sim.Conditions(), sim.Unseen()...)
	scenarios = append(append(scenarios, sim.Disruptions()...), sim.DisruptionsUnseen()...)
	if testing.Short() {
		scenarios = scenarios[len(scenarios)-4:]
	}
	for _, s := range scenarios {
		s = scaled(s, 600)
		t.Run(s.Name, func(t *testing.T) {
			t.Parallel()
			var base, mine sim.Result
			late, cancelled, offline, undone := 0, 0, 0, 0
			for seed := uint64(1); seed <= 4; seed++ {
				day := s.Generate(seed)
				b, err := sim.RunChecked(day, engine.NewVolatile(sim.Baseline{}), 25)
				if err != nil {
					t.Fatalf("seed %d, starting policy: %v", seed, err)
				}
				o, err := sim.RunChecked(day, engine.NewVolatile(ours()), 25)
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				base.Value, mine.Value = base.Value+b.Value, mine.Value+o.Value
				late += o.Late
				cancelled, offline, undone = cancelled+o.Cancelled, offline+o.Offline, undone+o.Undone
			}
			if s.Cancels > 0 && cancelled == 0 || s.Offline > 0 && offline == 0 || s.Undo > 0 && undone == 0 {
				t.Errorf("%d cancellations, %d couriers offline, %d reports taken back", cancelled, offline, undone)
			}
			if mine.Value < base.Value {
				t.Errorf("planner %d is behind the baseline %d", mine.Value, base.Value)
			}
			if s.Late > 0 && late == 0 {
				t.Error("no report arrived late")
			}
		})
	}
}

func TestDeterministic(t *testing.T) {
	day := sim.Scenarios()[1].Generate(7)
	first, err := sim.Run(day, ours())
	if err != nil {
		t.Fatal(err)
	}
	second, err := sim.Run(day, ours())
	if err != nil {
		t.Fatal(err)
	}
	if first.Value != second.Value || first.Accepted != second.Accepted || first.Requests != second.Requests {
		t.Fatalf("two runs of one day differ: %+v %+v", first, second)
	}
}

// interrupted is a persistent service that, in the middle of the day, keeps
// being restarted from its journal or moved to a fresh instance by export and
// import.
type interrupted struct {
	*engine.Engine
	t     *testing.T
	dir   string
	calls int
}

func (s *interrupted) open() {
	e, err := engine.Open(s.dir, ours())
	if err != nil {
		s.t.Fatalf("after %d calls: %v", s.calls, err)
	}
	s.Engine = e
}

func (s *interrupted) disturb() {
	s.calls++
	switch {
	case s.calls%97 == 0:
		if err := s.Close(); err != nil {
			s.t.Fatal(err)
		}
		s.open()
	case s.calls%131 == 0:
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(s.Export().Body))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			s.t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			s.t.Fatal(err)
		}
		s.dir = s.t.TempDir()
		s.open()
		if r := s.Import(doc); r.Status != 204 {
			s.t.Fatalf("import after %d calls: %s", s.calls, r.Body)
		}
	}
}

func (s *interrupted) Cancel(c engine.Call, id string, b engine.CancelBody, e *engine.Error) engine.Response {
	s.disturb()
	return s.Engine.Cancel(c, id, b, e)
}

func (s *interrupted) PlaceOrder(c engine.Call, b engine.PlaceOrderBody, e *engine.Error) engine.Response {
	s.disturb()
	return s.Engine.PlaceOrder(c, b, e)
}

func (s *interrupted) Report(c engine.Call, id string, b engine.ReportBody, e *engine.Error) engine.Response {
	s.disturb()
	return s.Engine.Report(c, id, b, e)
}

func (s *interrupted) Tick(c engine.Call, b engine.TickBody, e *engine.Error) engine.Response {
	s.disturb()
	return s.Engine.Tick(c, b, e)
}

// TestRestartsAndImportsDoNotChangeDecisions plays a busy day twice, once
// undisturbed, and expects the same outcome: a plain day, and one with traffic,
// shifts, scheduled orders and late reports.
func TestRestartsAndImportsDoNotChangeDecisions(t *testing.T) {
	for _, s := range append(append(sim.Holdout(), sim.Conditions()...), sim.Disruptions()...) {
		switch s.Name {
		case "short-hops":
			s.Orders = 700
			s.Day = 7000
		case "all-mid", "all-four-mid", "new-overload":
			s = scaled(s, 600)
		default:
			continue
		}
		t.Run(s.Name, func(t *testing.T) {
			// Every request waits for the disk; the days can wait together.
			t.Parallel()
			undisturbed(t, s.Generate(5))
		})
	}
}

func undisturbed(t *testing.T, day sim.Day) {
	want, err := sim.Run(day, ours())
	if err != nil {
		t.Fatal(err)
	}
	service := &interrupted{t: t, dir: t.TempDir()}
	service.open()
	got, err := sim.RunOn(day, service)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	if got.Value != want.Value || got.Accepted != want.Accepted || got.Delivered != want.Delivered ||
		got.OnTime != want.OnTime || got.Requests != want.Requests || got.Returned != want.Returned ||
		got.Undone != want.Undone || got.Cancelled != want.Cancelled {
		t.Fatalf("disturbed day: %+v\nundisturbed: %+v", got, want)
	}
	if want.Accepted == want.Orders {
		t.Fatal("the day was meant to be busy enough for refusals")
	}
}

// BenchmarkFullDay plays the largest day the service must handle.
func BenchmarkFullDay(b *testing.B) {
	var day sim.Day
	for _, s := range sim.Scenarios() {
		if s.Name == "full-local" {
			day = s.Generate(1)
		}
	}
	var slowest int64
	for b.Loop() {
		r, err := sim.Run(day, ours())
		if err != nil {
			b.Fatal(err)
		}
		slowest = max(slowest, r.MaxCall.Microseconds())
		b.ReportMetric(float64(r.TotalCall.Microseconds())/float64(r.Requests), "us/request")
	}
	b.ReportMetric(float64(slowest), "slowest-us")
}
