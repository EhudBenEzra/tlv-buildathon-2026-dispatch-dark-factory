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
// plan full.
func backlog(tb testing.TB) *engine.Engine {
	tb.Helper()
	r := rand.New(rand.NewPCG(3, 4))
	spot := func() model.Location { return model.Location{X: 125 + r.IntN(150), Y: 125 + r.IntN(150)} }
	e := engine.NewVolatile(planner.New(planner.Default()))
	body := engine.ResetBody{OpsToken: "ops", Customers: []model.Customer{{ID: "u", Token: "tu"}}}
	for i := range 300 {
		body.Restaurants = append(body.Restaurants, model.Restaurant{
			ID: strconv.Itoa(i), Location: spot(), PrepSeconds: 300 + int64(r.IntN(900)),
		})
	}
	for i := range 200 {
		body.Couriers = append(body.Couriers, engine.CourierSeed{
			ID: fmt.Sprintf("c%03d", i), Token: fmt.Sprintf("t%03d", i), Location: spot(), Capacity: 4,
		})
	}
	if resp := e.Reset(body); resp.Status != 204 {
		tb.Fatalf("reset: %s", resp.Body)
	}
	clamp := func(v int) int { return min(max(v, 0), model.MapMax) }
	for i := range 5000 {
		rest := r.IntN(300)
		from := body.Restaurants[rest].Location
		resp := e.PlaceOrder(engine.Call{Token: "tu", Path: "/orders", Keys: []string{"o" + strconv.Itoa(i)}},
			engine.PlaceOrderBody{
				RestaurantID: strconv.Itoa(rest), Price: 1000 + int64(r.IntN(15000)), At: 100,
				Dropoff: model.Location{X: clamp(from.X + r.IntN(61) - 30), Y: clamp(from.Y + r.IntN(61) - 30)},
			}, nil)
		if resp.Status != 201 && resp.Status != 409 {
			tb.Fatalf("order: %s", resp.Body)
		}
	}
	return e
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
// answered, so a tick against a full backlog must stay far below 20 ms. The bound
// is loose enough for a busy machine; BenchmarkTickStorm gives the real figure.
func TestTicksAgainstAFullBacklogStayCheap(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
	e := backlog(t)
	tick := ticker(t, e)
	const ticks = 200
	start := time.Now()
	for i := range ticks {
		// Repeated at one time, then with the clock creeping forward.
		tick(400 + int64(max(i-ticks/2, 0)))
	}
	if mean := time.Since(start) / ticks; mean > 20*time.Millisecond {
		t.Errorf("a tick takes %s on average", mean)
	} else {
		t.Logf("a tick takes %s on average", mean)
	}
}

// BenchmarkTickStorm times a tick against a full backlog, repeated at one time
// and with the clock creeping forward, as concurrent clients can send them.
func BenchmarkTickStorm(b *testing.B) {
	for _, step := range []int64{0, 1} {
		b.Run(fmt.Sprintf("clock+%d", step), func(b *testing.B) {
			tick := ticker(b, backlog(b))
			now := int64(400)
			tick(now)
			for b.Loop() {
				tick(now)
				now += step
			}
		})
	}
}
