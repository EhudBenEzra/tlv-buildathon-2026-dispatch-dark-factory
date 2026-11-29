// Command loadtest drives a running service over HTTP with a generated day, keeps
// a fixed number of requests in flight and reports response times.
//
//	loadtest -url http://localhost:8080 -scenario full-local
//	loadtest -url ... -burst            every order placed at once
//	loadtest -url ... -traffic secondly -shifts mixed -scheduled 0.5 -late 0.2
//	loadtest -url ... -storm 600        ticks in flight together against the backlog
//	loadtest -url ... -two 0.3 -cancels 0.1 -offline 0.2 -undo 0.05
//	loadtest -url ... -exports 3        exports in flight with every window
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

// courier is what the load tool knows of a courier app.
type courier struct {
	location model.Location
	heading  engine.StopView // the stop it is travelling to
	underway bool
	arrival  int64
	offline  bool
	undone   engine.StopView // the last stop it took back
}

// cancellation is a customer's wish to cancel an order at a time.
type cancellation struct {
	at    int64
	order string
}

// travel is the time of a trip started at time at on this day.
func (r *run) travel(a, b model.Location, at int64) int64 { return r.traffic.Travel(a, b, at) }

type run struct {
	c        *client
	day      sim.Day
	traffic  model.Traffic
	late     float64 // share of reports sent with the earlier time the stop was made
	mu       sync.Mutex
	couriers []courier
	drops    map[string]model.Location
	pickups  map[string]model.Location
	ready    map[string]int64
	seconds  map[string]model.Location
	later    map[string]int64 // when the second restaurant of an order is ready
	orders   []string
	cancels  []cancellation
	keys     atomic.Int64
	counts   map[int]int
	storm    int
	undo     float64
	exports  int
}

func (r *run) key() string { return "k" + strconv.FormatInt(r.keys.Add(1), 10) }

func (r *run) place(i int, at int64) {
	o := r.day.Orders[i]
	rest := r.day.Reset.Restaurants[o.Restaurant]
	wanted := ""
	if o.Scheduled {
		wanted = fmt.Sprintf(`,"scheduled_for":%d`, at+rest.PrepSeconds+o.Ahead)
	}
	if o.Two {
		wanted += fmt.Sprintf(`,"second_restaurant_id":%q`, r.day.Reset.Restaurants[o.Second].ID)
	}
	body := fmt.Sprintf(`{"restaurant_id":%q,"dropoff":{"x":%d,"y":%d},"price":%d,"at":%d%s}`,
		rest.ID, o.Dropoff.X, o.Dropoff.Y, o.Price, at, wanted)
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
	defer r.mu.Unlock()
	id := placed.Order.OrderID
	r.pickups[id], r.drops[id], r.ready[id] = rest.Location, o.Dropoff, placed.Order.ReadyAt
	r.orders = append(r.orders, id)
	if o.Two {
		r.seconds[id], r.later[id] = r.day.Reset.Restaurants[o.Second].Location, *placed.Order.SecondReadyAt
	}
	if o.CancelIn > 0 {
		r.cancels = append(r.cancels, cancellation{at + o.CancelIn, id})
	}
}

// due takes out the cancellations whose time has come.
func (r *run) due(at int64) []cancellation {
	r.mu.Lock()
	defer r.mu.Unlock()
	var now []cancellation
	r.cancels = slices.DeleteFunc(r.cancels, func(c cancellation) bool {
		if c.at <= at {
			now = append(now, c)
			return true
		}
		return false
	})
	return now
}

func (r *run) cancel(order string, at int64) {
	status, data, ok := r.c.do(request{"cancel", "POST", "/orders/" + order + "/cancel", "tu1", r.key(),
		fmt.Sprintf(`{"at":%d}`, at)})
	if !ok {
		return
	}
	r.count(status)
	if status != 200 && !(status == 409 && bytes.Contains(data, []byte("too_late"))) {
		log.Fatalf("cancel %s: %d %s", order, status, data)
	}
}

// send reports for a courier something that is not a stop made, or takes one
// back, and returns the courier it leaves.
func (r *run) send(ci int, kind, body string) (engine.CourierView, bool) {
	seed := r.day.Reset.Couriers[ci]
	status, data, ok := r.c.do(request{kind, "POST", "/couriers/" + seed.ID + "/reports", seed.Token, r.key(), body})
	if !ok {
		return engine.CourierView{}, false
	}
	r.count(status)
	var answer struct {
		Courier engine.CourierView `json:"courier"`
	}
	if status != 200 || json.Unmarshal(data, &answer) != nil {
		log.Fatalf("%s %s: %d %s", kind, body, status, data)
	}
	return answer.Courier, true
}

func (r *run) leaves(ci int, at int64) bool {
	return !r.couriers[ci].offline && r.day.Offline[ci] > 0 && r.day.Offline[ci] <= at
}

func (r *run) goOffline(ci int, at int64) {
	r.couriers[ci].offline = true
	if view, ok := r.send(ci, "offline", fmt.Sprintf(`{"event":"offline","at":%d}`, at)); ok {
		r.couriers[ci].underway = false
		r.couriers[ci].location = view.Location
		r.head(ci, view.Route, at)
	}
}

func (r *run) count(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[status]++
}

// head sends a courier toward the first stop of a route it set off on at time at.
func (r *run) head(ci int, route []engine.StopView, at int64) {
	c := &r.couriers[ci]
	if len(route) == 0 {
		c.underway = false
		return
	}
	if c.underway && c.heading == route[0] {
		return
	}
	next := route[0]
	r.mu.Lock()
	place, ready := r.drops[next.OrderID], int64(0)
	switch next.Action {
	case engine.ActionPickup:
		place, ready = r.pickups[next.OrderID], r.ready[next.OrderID]
	case engine.ActionSecondPickup:
		place, ready = r.seconds[next.OrderID], r.later[next.OrderID]
	}
	r.mu.Unlock()
	c.heading, c.underway = next, true
	c.arrival = max(at+r.travel(c.location, place, at), ready)
}

// drive makes one courier report every stop it reaches by the end of the window.
func (r *run) drive(ci int, end int64) {
	seed := r.day.Reset.Couriers[ci]
	c := &r.couriers[ci]
	for c.underway && c.arrival <= end {
		event := map[string]string{engine.ActionPickup: engine.EventPickedUp,
			engine.ActionSecondPickup: engine.EventSecondPickedUp,
			engine.ActionDropoff:      engine.EventDelivered}[c.heading.Action]
		when := end
		if rand.Float64() < r.late {
			// The app had no signal: it reports the time the stop was made,
			// which other requests have by now overtaken.
			when = c.arrival
		}
		body := fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, c.heading.OrderID, when)
		status, data, ok := r.c.do(request{"report", "POST", "/couriers/" + seed.ID + "/reports", seed.Token, r.key(), body})
		if !ok {
			return
		}
		r.count(status)
		if status != 200 {
			log.Fatalf("report %s: %d %s", body, status, data)
		}
		var answer struct {
			Courier engine.CourierView `json:"courier"`
		}
		if err := json.Unmarshal(data, &answer); err != nil {
			log.Fatal(err)
		}
		c.location = answer.Courier.Location
		c.underway = false
		// Some couriers, a third of them, report by mistake now and then.
		stop := c.heading
		if ci%3 == 0 && stop != c.undone && rand.Float64() < 3*r.undo {
			c.undone = stop
			view, ok := r.send(ci, "undo", fmt.Sprintf(`{"event":"undo","order_id":%q,"at":%d}`, stop.OrderID, end))
			if !ok {
				return
			}
			c.location = view.Location
			r.head(ci, view.Route, end)
			continue
		}
		if r.leaves(ci, end) {
			r.goOffline(ci, end)
			continue
		}
		r.head(ci, answer.Courier.Route, end)
	}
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
}

// read sends one of the reads, some of them of the past, which must not lie after
// the accepted time.
func (r *run) read(n int, accepted int64) {
	asOf := ""
	if accepted > 0 {
		asOf = "?as_of=" + strconv.FormatInt(int64(n)*7919%(accepted+1), 10)
	}
	get := func(kind, path, token string) {
		r.c.do(request{kind: kind, method: "GET", path: path, token: token})
	}
	switch n % 12 {
	case 0:
		get("summary", "/summary", "ops")
	case 1:
		get("summary-past", "/summary"+asOf, "ops")
	case 2:
		get("list", "/orders?limit=200", "ops")
	case 3:
		get("list", "/orders?status=delivered&limit=200", "ops")
	case 4:
		get("ledger", "/ledger?limit=200", "ops")
	case 5:
		c := r.day.Reset.Couriers[n%len(r.day.Reset.Couriers)]
		get("courier", "/couriers/"+c.ID, c.Token)
	case 6, 7:
		get("couriers", "/couriers", "ops")
	case 8:
		// Orders under way carry estimates.
		get("list-eta", "/orders?status=picked_up&limit=200", "ops")
	case 9:
		get("list-eta", "/orders?status=dispatched&limit=200", "ops")
	case 10:
		get("list", "/orders?status=cancelled&limit=200", "ops")
	default:
		r.mu.Lock()
		var id string
		if len(r.orders) > 0 {
			id = r.orders[n%len(r.orders)]
		}
		r.mu.Unlock()
		if id != "" {
			// An order placed after the time asked about is answered 404.
			get("order-past", "/orders/"+id+asOf, "ops")
		}
	}
}

// follow brings the courier apps up to date with the routes the service holds,
// which they set off on at time at.
func (r *run) follow(at int64) {
	status, data, ok := r.c.do(request{kind: "couriers", method: "GET", path: "/couriers", token: "ops"})
	if !ok {
		return
	}
	var list struct {
		Couriers []engine.CourierView `json:"couriers"`
	}
	if status != 200 || json.Unmarshal(data, &list) != nil {
		log.Fatalf("couriers: %d %.200s", status, data)
	}
	index := map[string]int{}
	for i, c := range r.day.Reset.Couriers {
		index[c.ID] = i
	}
	for _, c := range list.Couriers {
		r.head(index[c.CourierID], c.Route, at)
	}
}

// play sends the day in windows of virtual time. All requests of a window carry
// its end as their time, so they can be in flight together.
func (r *run) play(window int64, reads int, burst bool) {
	next := 0
	for at := window; !r.c.down.Load(); at += window {
		r.follow(at - window)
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
		busy := 0
		for ci := range r.couriers {
			if r.couriers[ci].underway {
				busy++
				spawn(func() { r.drive(ci, at) })
			} else if r.leaves(ci, at) {
				spawn(func() { r.goOffline(ci, at) })
			}
		}
		for _, c := range r.due(at) {
			spawn(func() { r.cancel(c.order, at) })
		}
		for range r.exports {
			spawn(func() { r.c.do(request{kind: "export", method: "GET", path: "/_test/export"}) })
		}
		spawn(func() { r.tick(at) })
		for range reads {
			n := rand.IntN(1 << 20)
			spawn(func() { r.read(n, at-window) })
		}
		wg.Wait()
		burst = false
		// Ticks crowd in at a few moments, with the whole backlog there is.
		if r.storm > 0 && (at == window || at == 4*window || at == 40*window || at == 150*window) {
			start := time.Now()
			var ticks sync.WaitGroup
			for range r.storm {
				ticks.Add(1)
				go func() {
					defer ticks.Done()
					r.tick(at)
				}()
			}
			ticks.Wait()
			fmt.Printf("%d ticks at %d took %s\n", r.storm, at, time.Since(start).Round(time.Millisecond))
		}
		if next == len(r.day.Orders) && busy == 0 && at > r.day.Orders[len(r.day.Orders)-1].At+7200 {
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
	two := map[string]bool{}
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
			two[o.OrderID] = o.SecondRestaurantID != nil
		}
		if !list.HasMore {
			break
		}
	}
	rank := map[model.OrderStatus]int{model.Placed: 1, model.Dispatched: 2, model.PickedUp: 3, model.Delivered: 4}
	// An order of a courier that went offline or took a report back may
	// legitimately be behind what was once acknowledged.
	returns := map[string]bool{}
	for _, a := range acks {
		if (a.req.kind == "offline" || a.req.kind == "undo") && a.status == 200 {
			returns[strings.TrimSuffix(strings.TrimPrefix(a.req.path, "/couriers/"), "/reports")] = true
		}
	}
	unsure := map[string]bool{}
	for _, a := range acks {
		var resp struct {
			Dispatches []engine.DispatchView `json:"dispatches"`
		}
		var report engine.ReportBody
		// The dispatch of an order a courier reported may never have been
		// acknowledged: the app may have learnt of it by reading.
		if courier, ok := strings.CutPrefix(a.req.path, "/couriers/"); ok &&
			json.Unmarshal([]byte(a.req.body), &report) == nil {
			unsure[report.OrderID] = unsure[report.OrderID] || returns[strings.TrimSuffix(courier, "/reports")]
		}
		if json.Unmarshal([]byte(a.body), &resp) == nil {
			for _, d := range resp.Dispatches {
				unsure[d.OrderID] = unsure[d.OrderID] || returns[d.CourierID]
			}
		}
	}
	missing, checked := 0, 0
	need := func(id string, least model.OrderStatus) {
		got := status[id]
		switch {
		case got == "":
		case unsure[id]:
			return
		case least == model.Cancelled || got == model.Cancelled:
			// Only a placed order can be cancelled, and it stays so.
			if got == model.Cancelled && (least == model.Cancelled || least == model.Placed) {
				checked++
				return
			}
		case rank[got] >= rank[least]:
			checked++
			return
		}
		missing++
		log.Printf("order %s is %q, acknowledged as at least %q", id, got, least)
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
		if a.req.kind == "export" {
			continue
		}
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
			least := model.OrderStatus(sent.Event)
			// One of two pickups leaves an order dispatched.
			if two[sent.OrderID] && least != model.Delivered || sent.Event == engine.EventSecondPickedUp {
				least = model.Dispatched
			}
			need(sent.OrderID, least)
		}
	}
	fmt.Printf("verified after restart: %d acknowledged writes replayed, %d differed, %d states checked, %d lost, "+
		"%d orders on record\n", len(acks), wrong.Load(), checked, missing, len(status))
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
	type seed struct {
		ID       string         `json:"courier_id"`
		Location model.Location `json:"location"`
		Token    string         `json:"token"`
		Capacity int            `json:"capacity,omitempty"`
		Shift    *model.Shift   `json:"shift,omitempty"`
	}
	var couriers []seed
	for _, c := range d.Couriers {
		couriers = append(couriers, seed{c.ID, c.Location, c.Token, c.Capacity, c.Shift})
	}
	body := map[string]any{
		"restaurants": d.Restaurants, "couriers": couriers, "customers": d.Customers, "ops_token": d.OpsToken,
	}
	if d.Traffic != nil {
		body["traffic"] = d.Traffic
	}
	data, err := json.Marshal(body)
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
	window := flag.Int64("window", 120, "virtual seconds sent together")
	reads := flag.Int("reads", 60, "reads sent with every window")
	burst := flag.Bool("burst", false, "place every order in the first window")
	capacity := flag.Int("capacity", 0, "capacity of every courier, 0 to keep the scenario mix")
	crash := flag.Bool("crash", false, "wait for the service to be killed and verify it afterwards")
	traffic := flag.String("traffic", "", "traffic profile instead of the scenario's")
	shifts := flag.String("shifts", "", "shift pattern instead of the scenario's")
	scheduled := flag.Float64("scheduled", -1, "share of scheduled orders instead of the scenario's")
	late := flag.Float64("late", -1, "share of late reports instead of the scenario's")
	storm := flag.Int("storm", 0, "ticks to send together at four moments of the day")
	two := flag.Float64("two", -1, "share of two-restaurant orders instead of the scenario's")
	cancels := flag.Float64("cancels", -1, "share of orders cancelled instead of the scenario's")
	offline := flag.Float64("offline", -1, "share of couriers going offline instead of the scenario's")
	undo := flag.Float64("undo", -1, "share of stops taken back instead of the scenario's")
	exports := flag.Int("exports", 0, "exports in flight with every window")
	flag.Parse()

	var scenario sim.Scenario
	all := append(append(sim.Scenarios(), sim.Holdout()...), append(sim.Conditions(), sim.Unseen()...)...)
	all = append(all, append(sim.Disruptions(), sim.DisruptionsUnseen()...)...)
	for _, s := range all {
		if s.Name == *name {
			scenario = s
		}
	}
	if scenario.Name == "" {
		log.Fatalf("unknown scenario %q", *name)
	}
	if *traffic != "" {
		scenario.Traffic = *traffic
	}
	if *shifts != "" {
		scenario.Shifts = *shifts
	}
	if *scheduled >= 0 {
		scenario.Scheduled = *scheduled
	}
	if *late >= 0 {
		scenario.Late = *late
	}
	for value, field := range map[*float64]*float64{two: &scenario.Two, cancels: &scenario.Cancels,
		offline: &scenario.Offline, undo: &scenario.Undo} {
		if *value >= 0 {
			*field = *value
		}
	}
	c := &client{
		base:  *base,
		http:  &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 200}},
		slots: make(chan struct{}, *inFlight),
		times: map[string][]time.Duration{},
	}
	r := &run{
		c: c, day: scenario.Generate(*seed), counts: map[int]int{},
		drops: map[string]model.Location{}, pickups: map[string]model.Location{}, ready: map[string]int64{},
		seconds: map[string]model.Location{}, later: map[string]int64{},
		undo: scenario.Undo, exports: *exports,
	}
	table, err := model.NewTraffic(r.day.Reset.Traffic)
	if err != nil {
		log.Fatal(err)
	}
	r.traffic, r.late, r.storm = table, scenario.Late, *storm
	for i := range r.day.Reset.Couriers {
		if *capacity > 0 {
			r.day.Reset.Couriers[i].Capacity = *capacity
		}
		r.couriers = append(r.couriers, courier{location: r.day.Reset.Couriers[i].Location})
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
