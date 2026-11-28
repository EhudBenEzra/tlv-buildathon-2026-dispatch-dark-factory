package engine_test

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/model"
	"dispatch/internal/planner"
)

// backlog builds the heaviest state a client can produce at one instant: 5,000
// orders offered at once to 200 couriers of capacity four, which leaves every
// plan full. With every feature, there is also a traffic table with an entry for
// every second of a day, every courier has a shift, and most orders are wanted
// at times spread over the coming hours, which makes plans long.
func backlog(tb testing.TB, everything bool) (*engine.Engine, *planner.Planner) {
	tb.Helper()
	r := rand.New(rand.NewPCG(3, 4))
	spot := func() model.Location { return model.Location{X: 125 + r.IntN(150), Y: 125 + r.IntN(150)} }
	policy := planner.New(planner.Default())
	e := engine.NewVolatile(policy)
	body := engine.ResetBody{OpsToken: "ops", Customers: []model.Customer{{ID: "u", Token: "tu"}}}
	if everything {
		for t := range int64(86400) {
			body.Traffic = append(body.Traffic, model.Rate{From: t, SecondsPerBlock: 10 + (t*7)%21})
		}
	}
	for i := range 300 {
		body.Restaurants = append(body.Restaurants, model.Restaurant{
			ID: strconv.Itoa(i), Location: spot(), PrepSeconds: 300 + int64(r.IntN(900)),
		})
	}
	for i := range 200 {
		seed := engine.CourierSeed{ID: fmt.Sprintf("c%03d", i), Token: fmt.Sprintf("t%03d", i), Location: spot(), Capacity: 4}
		if everything {
			seed.Shift = &model.Shift{Start: int64(i%3) * 50, End: 3600 + int64(i%40)*1800}
		}
		body.Couriers = append(body.Couriers, seed)
	}
	if resp := e.Reset(body); resp.Status != 204 {
		tb.Fatalf("reset: %s", resp.Body)
	}
	clamp := func(v int) int { return min(max(v, 0), model.MapMax) }
	for i := range 5000 {
		rest := r.IntN(300)
		from := body.Restaurants[rest].Location
		order := engine.PlaceOrderBody{
			RestaurantID: strconv.Itoa(rest), Price: 1000 + int64(r.IntN(15000)), At: 100,
			Dropoff: model.Location{X: clamp(from.X + r.IntN(61) - 30), Y: clamp(from.Y + r.IntN(61) - 30)},
		}
		if everything && i%5 != 0 {
			wanted := 1500 + int64(r.IntN(10*3600))
			order.ScheduledFor = &wanted
		}
		resp := e.PlaceOrder(engine.Call{Token: "tu", Path: "/orders", Keys: []string{"o" + strconv.Itoa(i)}}, order, nil)
		if resp.Status != 201 && resp.Status != 409 {
			tb.Fatalf("order: %s", resp.Body)
		}
	}
	return e, policy
}

// ticker returns a function that sends the next tick at the time it is given.
func ticker(tb testing.TB, e *engine.Engine) func(now int64) {
	n := 0
	return func(now int64) {
		n++
		resp := e.Tick(engine.Call{Token: "ops", Path: "/ticks", Keys: []string{"t" + strconv.Itoa(n)}},
			engine.TickBody{At: now}, nil)
		if resp.Status != 200 {
			tb.Fatalf("tick: %s", resp.Body)
		}
	}
}

// Fifty ticks can be waiting for the one lock, and each has a second to be
// answered, so a tick against a full backlog must stay cheap. The time it takes
// depends on the machine; the number of stops the policy evaluates does not, and
// is what its work limits bound. BenchmarkTickStorm gives the time.
func TestTicksAgainstAFullBacklogStayBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
	// The re-planning limit and the walks every call needs on top of it.
	bound := int64(planner.Default().TickWork) + 80_000
	for _, everything := range []bool{false, true} {
		t.Run(fmt.Sprintf("everything=%t", everything), func(t *testing.T) {
			e, policy := backlog(t, everything)
			tick := ticker(t, e)
			const ticks = 200
			start, most := time.Now(), int64(0)
			for i := range ticks {
				// Repeated at one time, then with the clock creeping forward.
				before := policy.Steps()
				tick(400 + int64(max(i-ticks/2, 0)))
				most = max(most, policy.Steps()-before)
			}
			t.Logf("a tick takes %s on average and evaluates at most %d stops", time.Since(start)/ticks, most)
			if most > bound {
				t.Errorf("a tick evaluated %d stops, more than %d", most, bound)
			}
		})
	}
}

// BenchmarkTickStorm times a tick against a full backlog, repeated at one time
// and with the clock creeping forward, as concurrent clients can send them.
func BenchmarkTickStorm(b *testing.B) {
	for _, everything := range []bool{false, true} {
		for _, step := range []int64{0, 1} {
			b.Run(fmt.Sprintf("everything=%t/clock+%d", everything, step), func(b *testing.B) {
				e, _ := backlog(b, everything)
				tick := ticker(b, e)
				now := int64(400)
				tick(now)
				for b.Loop() {
					tick(now)
					now += step
				}
			})
		}
	}
}
