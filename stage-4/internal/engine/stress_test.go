package engine_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/model"
	"dispatch/internal/planner"
)

// mostStops bounds the stops one call may evaluate against a full day of orders:
// the re-planning limit of a tick and the walks every call needs on top of it.
var mostStops = int64(planner.Default().TickWork) + 80_000

// TestDegenerateDaysStayCheap drives shapes that no courier app produces but a
// client may: a full day's orders at one instant, no distances at all, couriers
// that never report, and a clock that jumps far past every promise. No single
// call may make the policy work much, and the rules still hold. How long a call
// takes depends on the machine and what else it is doing; the number of stops the
// policy evaluates in it does not.
func TestDegenerateDaysStayCheap(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
	for _, tc := range []struct {
		name   string
		spread int
		prep   int64
		step   int64 // time between orders
	}{
		{"one point, one instant", 1, 50000, 0},
		{"one point, no preparation", 1, 0, 1},
		{"wide, long preparation", 400, 20000, 0},
		{"compact, steady", 30, 600, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := planner.New(planner.Default())
			e := engine.NewVolatile(policy)
			var body engine.ResetBody
			body.OpsToken = "ops"
			body.Customers = []model.Customer{{ID: "u", Token: "tu"}}
			at := func(i int) model.Location {
				return model.Location{X: (i * 37) % tc.spread, Y: (i * 91) % tc.spread}
			}
			for i := range 300 {
				body.Restaurants = append(body.Restaurants, model.Restaurant{ID: strconv.Itoa(i), Location: at(i), PrepSeconds: tc.prep})
			}
			for i := range 200 {
				body.Couriers = append(body.Couriers, engine.CourierSeed{ID: fmt.Sprintf("c%03d", i), Token: fmt.Sprintf("t%03d", i), Location: at(i * 3), Capacity: 1 + i%4})
			}
			if r := e.Reset(body); r.Status != 204 {
				t.Fatalf("reset: %s", r.Body)
			}
			var slowest time.Duration
			var slowestCall, busiestCall string
			var busiest int64
			timed := func(what string, f func() engine.Response) engine.Response {
				start, before := time.Now(), policy.Steps()
				r := f()
				if took := time.Since(start); took > slowest {
					slowest, slowestCall = took, what
				}
				if steps := policy.Steps() - before; steps > busiest {
					busiest, busiestCall = steps, what
				}
				return r
			}
			now := int64(0)
			accepted := 0
			for i := range 5000 {
				now = int64(i) * tc.step
				r := timed("order", func() engine.Response {
					return e.PlaceOrder(engine.Call{Token: "tu", Path: "/orders", Keys: []string{"o" + strconv.Itoa(i)}},
						engine.PlaceOrderBody{RestaurantID: strconv.Itoa(i % 300), Dropoff: at(i * 7), Price: int64(1000 + i%9000), At: now}, nil)
				})
				if r.Status == 201 {
					accepted++
				} else if r.Status != 409 {
					t.Fatalf("order: %s", r.Body)
				}
			}
			dispatched := 0
			for k, jump := range []int64{60, 60, 3600, 60, 100000, 60, 10_000_000, 60} {
				now += jump
				r := timed(fmt.Sprintf("tick %d", k), func() engine.Response {
					return e.Tick(engine.Call{Token: "ops", Path: "/ticks", Keys: []string{"t" + strconv.Itoa(k)}},
						engine.TickBody{At: now}, nil)
				})
				if r.Status != 200 {
					t.Fatalf("tick: %s", r.Body)
				}
				var out struct {
					Dispatches []engine.DispatchView `json:"dispatches"`
				}
				if err := json.Unmarshal(r.Body, &out); err != nil {
					t.Fatal(err)
				}
				dispatched += len(out.Dispatches)
			}
			start := time.Now()
			exported := e.Export()
			exporting := time.Since(start)
			var doc map[string]any
			dec := json.NewDecoder(bytes.NewReader(exported.Body))
			dec.UseNumber()
			if err := dec.Decode(&doc); err != nil {
				t.Fatal(err)
			}
			if r := e.Import(doc); r.Status != 204 {
				t.Fatalf("import: %s", r.Body)
			}
			t.Logf("accepted %d, dispatched by ticks %d, busiest call %d stops (%s), slowest %s (%s), export %s of %d bytes",
				accepted, dispatched, busiest, busiestCall, slowest, slowestCall, exporting, len(exported.Body))
			if busiest > mostStops {
				t.Errorf("%s evaluated %d stops, more than %d", busiestCall, busiest, mostStops)
			}
			// Only something badly wrong takes this long on any machine.
			if slowest > 5*time.Second || exporting > 5*time.Second {
				t.Errorf("too slow: %s %s, export %s", slowestCall, slowest, exporting)
			}
		})
	}
}
