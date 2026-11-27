// Command loadtest drives a running service over HTTP with a generated day, keeps
// a fixed number of requests in flight and reports response times.
//
//	loadtest -url http://localhost:8080 -scenario full-local
//	loadtest -url ... -burst            every order placed at once
//	loadtest -url ... -crash            expects the service to be killed during the
//	                                    run; once it answers again, checks that
//	                                    everything acknowledged is still there
//
// It resets the service, so never point it at data worth keeping.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/model"
	"dispatch/internal/sim"
)

type request struct {
	kind, method, path, token, key, body string
}

type acked struct {
	req    request
	status int
	body   string
}

type client struct {
	base  string
	http  *http.Client
	slots chan struct{}

	mu    sync.Mutex
	times map[string][]time.Duration
	acked []acked
	down  atomic.Bool
}

// do sends one request. It reports false if the service could not be reached.
func (c *client) do(r request) (int, []byte, bool) {
	c.slots <- struct{}{}
	defer func() { <-c.slots }()
	if c.down.Load() {
		return 0, nil, false
	}
	req, err := http.NewRequest(r.method, c.base+r.path, strings.NewReader(r.body))
	if err != nil {
		log.Fatal(err)
	}
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	if r.key != "" {
		req.Header.Set("Idempotency-Key", r.key)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		c.down.Store(true)
		return 0, nil, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	took := time.Since(start)
	if err != nil {
		c.down.Store(true)
		return 0, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.times[r.kind] = append(c.times[r.kind], took)
	if r.key != "" {
		c.acked = append(c.acked, acked{r, resp.StatusCode, string(body)})
	}
	if resp.StatusCode >= 500 {
		log.Fatalf("%s %s: %d %s", r.method, r.path, resp.StatusCode, body)
	}
	return resp.StatusCode, body, true
}

func (c *client) report() {
	c.mu.Lock()
	defer c.mu.Unlock()
	kinds := make([]string, 0, len(c.times))
	for k := range c.times {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	fmt.Printf("%-10s %8s %10s %10s %10s\n", "request", "count", "p50", "p99", "max")
	for _, k := range kinds {
		t := c.times[k]
		slices.Sort(t)
		at := func(q float64) time.Duration { return t[int(q*float64(len(t)-1))].Round(10 * time.Microsecond) }
		fmt.Printf("%-10s %8d %10s %10s %10s\n", k, len(t), at(0.5), at(0.99), at(1))
	}
}

type job struct {
	courier int
	order   string
	event   string
	at      int64
}

type run struct {
	c        *client
	day      sim.Day
	mu       sync.Mutex
	location []model.Location
	index    map[string]int
	drops    map[string]model.Location
	pickups  map[string]model.Location
	ready    map[string]int64
	due      []job
	keys     atomic.Int64
	counts   map[int]int
}

func (r *run) key() string { return "k" + strconv.FormatInt(r.keys.Add(1), 10) }

// dispatched schedules what the courier apps do with the dispatches of a response.
func (r *run) dispatched(at int64, body []byte) {
	var list struct {
		Dispatches []engine.DispatchView `json:"dispatches"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		log.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range list.Dispatches {
		ci := r.index[d.CourierID]
		// The drop-off may not be known yet if the response that created the
		// order is still on its way; the job is completed when it is used.
		r.due = append(r.due, job{courier: ci, order: d.OrderID, event: "", at: at})
	}
}

// resolve turns new dispatches into the two reports that follow them.
func (r *run) resolve() {
	var out []job
	for _, j := range r.due {
		if j.event != "" {
			out = append(out, j)
			continue
		}
		pickupAt, known := r.pickups[j.order]
		if !known {
			out = append(out, j)
			continue
		}
		pickup := max(j.at+model.Travel(r.location[j.courier], pickupAt), r.ready[j.order])
		deliver := pickup + model.Travel(pickupAt, r.drops[j.order])
		r.location[j.courier] = r.drops[j.order]
		out = append(out,
			job{j.courier, j.order, engine.EventPickedUp, pickup},
			job{j.courier, j.order, engine.EventDelivered, deliver})
	}
	r.due = out
}

func (r *run) place(i int, at int64) {
	o := r.day.Orders[i]
	rest := r.day.Reset.Restaurants[o.Restaurant]
	body := fmt.Sprintf(`{"restaurant_id":%q,"dropoff":{"x":%d,"y":%d},"price":%d,"at":%d}`,
		rest.ID, o.Dropoff.X, o.Dropoff.Y, o.Price, at)
	status, data, ok := r.c.do(request{"order", "POST", "/orders", "tu1", r.key(), body})
	if !ok {
		return
	}
	r.count(status)
	if status != 201 {
		return
	}
	var placed struct {
		Order engine.OrderView `json:"order"`
	}
	if err := json.Unmarshal(data, &placed); err != nil {
		log.Fatal(err)
	}
	r.mu.Lock()
	id := placed.Order.OrderID
	r.pickups[id], r.drops[id], r.ready[id] = rest.Location, o.Dropoff, placed.Order.ReadyAt
	r.mu.Unlock()
	r.dispatched(at, data)
}

func (r *run) count(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[status]++
}

func (r *run) courierReport(j job, at int64) {
	c := r.day.Reset.Couriers[j.courier]
	body := fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, j.event, j.order, at)
	status, data, ok := r.c.do(request{"report", "POST", "/couriers/" + c.ID + "/reports", c.Token, r.key(), body})
	if !ok {
		return
	}
	r.count(status)
	if status != 200 {
		log.Fatalf("report %s: %d %s", body, status, data)
	}
	r.dispatched(at, data)
}

func (r *run) tick(at int64) {
	status, data, ok := r.c.do(request{"tick", "POST", "/ticks", "ops", r.key(), fmt.Sprintf(`{"at":%d}`, at)})
	if !ok {
		return
	}
	r.count(status)
	if status != 200 {
		log.Fatalf("tick %d: %d %s", at, status, data)
	}
	r.dispatched(at, data)
}

func (r *run) read(rng int) {
	switch rng % 5 {
	case 0:
		r.c.do(request{kind: "summary", method: "GET", path: "/summary", token: "ops"})
	case 1:
		r.c.do(request{kind: "list", method: "GET", path: "/orders?limit=200", token: "ops"})
	case 2:
		r.c.do(request{kind: "list", method: "GET", path: "/orders?status=delivered&limit=200", token: "ops"})
	case 3:
		r.c.do(request{kind: "ledger", method: "GET", path: "/ledger?limit=200", token: "ops"})
	default:
		c := r.day.Reset.Couriers[rng%len(r.day.Reset.Couriers)]
		r.c.do(request{kind: "courier", method: "GET", path: "/couriers/" + c.ID, token: c.Token})
	}
}

// play sends the day in windows of virtual time. All requests of a window carry
// its end as their time, so they can be in flight together.
func (r *run) play(window int64, reads int, burst bool) {
	next := 0
	for at := window; !r.c.down.Load(); at += window {
		var wg sync.WaitGroup
		spawn := func(f func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f()
			}()
		}
		for next < len(r.day.Orders) && (burst || r.day.Orders[next].At <= at) {
			i := next
			next++
			spawn(func() { r.place(i, at) })
		}
		r.mu.Lock()
		r.resolve()
		perCourier := map[int][]job{}
		var later []job
		for _, j := range r.due {
			if j.event != "" && j.at <= at {
				perCourier[j.courier] = append(perCourier[j.courier], j)
			} else {
				later = append(later, j)
			}
		}
		r.due = later
		pending := len(later)
		r.mu.Unlock()
		for _, jobs := range perCourier {
			spawn(func() {
				// A courier reports its events one after the other.
				for _, j := range jobs {
					r.courierReport(j, at)
				}
			})
		}
		spawn(func() { r.tick(at) })
		for range reads {
			n := rand.IntN(1 << 20)
			spawn(func() { r.read(n) })
		}
		wg.Wait()
		burst = false
		if next == len(r.day.Orders) && pending == 0 && len(perCourier) == 0 {
			return
		}
	}
}

func (r *run) verify() {
	acks := r.c.acked
	r.c.acked = nil
	r.c.down.Store(false)
	var wg sync.WaitGroup
	var wrong atomic.Int64
	for _, a := range acks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := a.req
			req.kind = "replay"
			status, body, ok := r.c.do(req)
			if !ok || status != a.status || string(body) != a.body {
				wrong.Add(1)
				log.Printf("replay of %s %s differs: %d %s, first %d %s", req.path, req.body, status, body, a.status, a.body)
			}
		}()
	}
	wg.Wait()
	// Every acknowledged order and delivery must still be visible.
	status := map[string]model.OrderStatus{}
	after := ""
	for {
		path := "/orders?limit=200"
		if after != "" {
			path += "&after=" + after
		}
		code, body, ok := r.c.do(request{kind: "list", method: "GET", path: path, token: "ops"})
		if !ok || code != 200 {
			log.Fatalf("list after restart: %d %s", code, body)
		}
		var list struct {
			Orders  []engine.OrderView `json:"orders"`
			HasMore bool               `json:"has_more"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			log.Fatal(err)
		}
		for _, o := range list.Orders {
			status[o.OrderID], after = o.Status, o.OrderID
		}
		if !list.HasMore {
			break
		}
	}
	rank := map[model.OrderStatus]int{model.Placed: 1, model.Dispatched: 2, model.PickedUp: 3, model.Delivered: 4}
	missing := 0
	need := func(id string, least model.OrderStatus) {
		if rank[status[id]] < rank[least] {
			missing++
			log.Printf("order %s is %q, acknowledged as at least %q", id, status[id], least)
		}
	}
	for _, a := range acks {
		if a.status != 200 && a.status != 201 {
			continue
		}
		var resp struct {
			Order      *engine.OrderView     `json:"order"`
			Dispatches []engine.DispatchView `json:"dispatches"`
		}
		var sent engine.ReportBody
		if err := json.Unmarshal([]byte(a.body), &resp); err != nil {
			log.Fatal(err)
		}
		if resp.Order != nil {
			need(resp.Order.OrderID, resp.Order.Status)
		}
		for _, d := range resp.Dispatches {
			need(d.OrderID, model.Dispatched)
		}
		if a.req.kind == "report" {
			if err := json.Unmarshal([]byte(a.req.body), &sent); err != nil {
				log.Fatal(err)
			}
			need(sent.OrderID, model.OrderStatus(sent.Event))
		}
	}
	fmt.Printf("verified after restart: %d acknowledged writes replayed, %d differed, %d states lost, %d orders on record\n",
		len(acks), wrong.Load(), missing, len(status))
	if wrong.Load() > 0 || missing > 0 {
		log.Fatal("DURABILITY CHECK FAILED")
	}
}

func (r *run) timed(kind, method, path, body string) []byte {
	start := time.Now()
	req, err := http.NewRequest(method, r.c.base+path, bytes.NewReader([]byte(body)))
	if err != nil {
		log.Fatal(err)
	}
	resp, err := r.c.http.Do(req)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Fatal(err)
	}
	if resp.StatusCode >= 300 {
		log.Fatalf("%s: %d %.200s", path, resp.StatusCode, data)
	}
	fmt.Printf("%s: %s, %d bytes\n", kind, time.Since(start).Round(time.Millisecond), max(len(data), len(body)))
	return data
}

func resetBody(d engine.ResetBody) string {
	type courier struct {
		ID       string         `json:"courier_id"`
		Location model.Location `json:"location"`
		Token    string         `json:"token"`
	}
	var couriers []courier
	for _, c := range d.Couriers {
		couriers = append(couriers, courier{c.ID, c.Location, c.Token})
	}
	data, err := json.Marshal(map[string]any{
		"restaurants": d.Restaurants, "couriers": couriers, "customers": d.Customers, "ops_token": d.OpsToken,
	})
	if err != nil {
		log.Fatal(err)
	}
	return string(data)
}

func main() {
	base := flag.String("url", "http://localhost:8080", "service address")
	name := flag.String("scenario", "full-local", "scenario name")
	seed := flag.Uint64("seed", 1, "scenario seed")
	inFlight := flag.Int("inflight", 50, "requests in flight")
	window := flag.Int64("window", 600, "virtual seconds sent together")
	reads := flag.Int("reads", 60, "reads sent with every window")
	burst := flag.Bool("burst", false, "place every order in the first window")
	crash := flag.Bool("crash", false, "wait for the service to be killed and verify it afterwards")
	flag.Parse()

	var scenario sim.Scenario
	for _, s := range append(sim.Scenarios(), sim.Holdout()...) {
		if s.Name == *name {
			scenario = s
		}
	}
	if scenario.Name == "" {
		log.Fatalf("unknown scenario %q", *name)
	}
	c := &client{
		base:  *base,
		http:  &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 200}},
		slots: make(chan struct{}, *inFlight),
		times: map[string][]time.Duration{},
	}
	r := &run{
		c: c, day: scenario.Generate(*seed), index: map[string]int{}, counts: map[int]int{},
		drops: map[string]model.Location{}, pickups: map[string]model.Location{}, ready: map[string]int64{},
	}
	for i, courier := range r.day.Reset.Couriers {
		r.index[courier.ID] = i
		r.location = append(r.location, courier.Location)
	}
	r.timed("reset", "POST", "/_test/reset", resetBody(r.day.Reset))
	start := time.Now()
	r.play(*window, *reads, *burst)
	elapsed := time.Since(start)
	if *crash {
		if !c.down.Load() {
			log.Fatal("the day ended before the service was killed")
		}
		fmt.Printf("service lost after %s with %d writes acknowledged; waiting for it\n",
			elapsed.Round(time.Millisecond), len(c.acked))
		back := time.Now()
		for {
			resp, err := c.http.Get(c.base + "/health")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					break
				}
			}
			if time.Since(back) > time.Minute {
				log.Fatal("the service did not come back")
			}
			time.Sleep(50 * time.Millisecond)
		}
		fmt.Printf("healthy again after %s\n", time.Since(back).Round(time.Millisecond))
		r.verify()
		c.report()
		return
	}
	fmt.Printf("day played in %s; statuses %v\n", elapsed.Round(time.Millisecond), r.counts)
	c.report()
	req := request{kind: "summary", method: "GET", path: "/summary", token: "ops"}
	_, body, _ := c.do(req)
	fmt.Printf("summary: %s\n", body)
	exported := r.timed("export", "GET", "/_test/export", "")
	r.timed("import", "POST", "/_test/import", string(exported))
	_, after, _ := c.do(req)
	if !bytes.Equal(body, after) {
		log.Fatalf("summary after import differs: %s", after)
	}
}
