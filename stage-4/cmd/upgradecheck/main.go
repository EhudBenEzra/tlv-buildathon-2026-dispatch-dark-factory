// Command upgradecheck proves the upgrades from running services of the earlier
// stages. It plays the first part of a day against the earlier service, noting
// every response, what the day looked like along the way and when the courier
// apps expect each order under way to arrive. It then moves the state into stage
// 3 and checks that responses repeat byte for byte, that the past reads as it
// was, that the estimates are those of the apps, that reports older than a
// courier's last one are still refused, that the day continues correctly, with
// some reports now arriving late, and that all of it survives a restart and a
// further export and import.
//
//	upgradecheck -path 1-2-3 -stage1 http://localhost:8001 -stage2 http://localhost:8002 \
//	  -new http://localhost:8003 -second http://localhost:8004 \
//	  -restart 'docker kill s3 && docker start s3'
//
// The path names the services the day goes through: 1-3, 2-3, or 1-2-3 for a day
// begun in stage 1, imported into stage 2, continued there and then imported
// into stage 3. All services are reset or imported into, so never point it at
// data worth keeping.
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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/model"
	"dispatch/internal/sim"
)

// exchange is a request with an idempotency key and the response it got.
type exchange struct {
	Path   string `json:"path"`
	Token  string `json:"token"`
	Key    []byte `json:"key"`
	Body   string `json:"body"`
	Status int    `json:"status"`
	Reply  string `json:"reply"`
}

// moment is what the day looked like when the last request of a second was done.
type moment struct {
	At      int64            `json:"at"`
	Summary map[string]any   `json:"summary"`
	Orders  []map[string]any `json:"orders"`
}

// history is everything a later service must agree with.
type history struct {
	Exchanges []exchange       `json:"exchanges"`
	Moments   []moment         `json:"moments"`
	Orders    []map[string]any `json:"orders"`
	Ledger    []map[string]any `json:"ledger"`
	Summary   map[string]any   `json:"summary"`
	Couriers  []map[string]any `json:"couriers"`
	// ETA is when the courier apps expect each order under way to arrive.
	ETA map[string]int64 `json:"eta"`
}

// courier is what a courier app knows.
type courier struct {
	token    string
	capacity int
	location model.Location    // of its last report
	held     []string          // orders held
	route    []engine.StopView // non-empty exactly while under way
	leftAt   int64             // when it left location for the first stop
	reported int64             // the at of its last report
}

type order struct {
	pickup, dropoff model.Location
	ready, pay      int64
	onBoard         bool
}

type event struct {
	at      int64 // when it is sent
	kind    int   // 0 report, 1 order
	courier string
	made    int64 // when the stop of a report was made
	request int
}

type driver struct {
	day      sim.Day
	client   *http.Client
	base     string
	couriers map[string]*courier
	orders   map[string]*order
	fees     map[string]int64
	events   []event
	log      []exchange
	moments  []moment
	every    int64 // ticks between moments, 0 for none
	keys     int
	now      int64   // the time of the event being played
	highest  int64   // the highest accepted at
	late     float64 // share of reports that arrive late
	lateSent int
	random   *rand.Rand
}

func (d *driver) send(method, path, token string, key []byte, body string) (int, string) {
	req, err := http.NewRequest(method, d.base+path, strings.NewReader(body))
	if err != nil {
		log.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != nil {
		req.Header.Set("Idempotency-Key", string(key))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

func (d *driver) get(path string, into any) {
	status, body := d.send("GET", path, "ops", nil, "")
	if status != 200 {
		log.Fatalf("GET %s: %d %s", path, status, body)
	}
	if err := json.Unmarshal([]byte(body), into); err != nil {
		log.Fatalf("GET %s: %v", path, err)
	}
}

// post sends a state-changing request under a fresh key and notes the exchange.
func (d *driver) post(path, token, body string) (int, string) {
	d.keys++
	key := []byte("k" + strconv.Itoa(d.keys))
	if d.keys%17 == 0 {
		key = append(key, 0xff, 0xe9) // a key that is not UTF-8
	}
	status, reply := d.send("POST", path, token, key, body)
	d.log = append(d.log, exchange{path, token, key, body, status, reply})
	return status, reply
}

func (d *driver) pages(path, field string) []map[string]any {
	all := []map[string]any{}
	after := ""
	for {
		var page map[string]json.RawMessage
		separator := "?"
		if strings.HasSuffix(path, "&") {
			separator = ""
		}
		d.get(path+separator+"limit=200"+after, &page)
		var items []map[string]any
		var more bool
		if err := json.Unmarshal(page[field], &items); err != nil {
			log.Fatal(err)
		}
		if err := json.Unmarshal(page["has_more"], &more); err != nil {
			log.Fatal(err)
		}
		all = append(all, items...)
		if !more {
			return all
		}
		after = "&after=" + items[len(items)-1]["order_id"].(string)
	}
}

func (d *driver) couriersNow() []map[string]any {
	var all []map[string]any
	for _, seed := range d.day.Reset.Couriers {
		var c map[string]any
		d.get("/couriers/"+seed.ID, &c)
		all = append(all, c)
	}
	return all
}

func stopPlace(o *order, s engine.StopView) model.Location {
	if s.Action == engine.ActionPickup {
		return o.pickup
	}
	return o.dropoff
}

// travel on a day without a traffic table, which every upgraded day is.
func travel(a, b model.Location) int64 { return model.SecondsBlock * model.Blocks(a, b) }

// expected is when the courier apps expect every order under way to arrive.
func (d *driver) expected() map[string]int64 {
	out := map[string]int64{}
	for _, c := range d.couriers {
		t, from := c.leftAt, c.location
		for _, s := range c.route {
			o := d.orders[s.OrderID]
			to := stopPlace(o, s)
			made := t + travel(from, to)
			if s.Action == engine.ActionPickup {
				made = max(made, o.ready)
			}
			made = max(made, d.highest)
			if s.Action == engine.ActionDropoff {
				out[s.OrderID] = made
			}
			t, from = made, to
		}
	}
	return out
}

func (d *driver) leave(id string, at int64) {
	c := d.couriers[id]
	c.leftAt = at
	next := c.route[0]
	o := d.orders[next.OrderID]
	made := at + travel(c.location, stopPlace(o, next))
	if next.Action == engine.ActionPickup {
		made = max(made, o.ready)
	}
	send := made
	if d.random.Float64() < d.late {
		send += 1 + d.random.Int64N(600)
	}
	d.events = append(d.events, event{at: max(send, d.now), kind: 0, courier: id, made: made})
}

// apply does what the courier apps do with a successful response. Stage 1 sends
// dispatches only; later stages also send routes.
func (d *driver) apply(body, reporter string) {
	var fx struct {
		Dispatches []engine.DispatchView `json:"dispatches"`
		Routes     []engine.RouteView    `json:"routes"`
	}
	if err := json.Unmarshal([]byte(body), &fx); err != nil {
		log.Fatal(err)
	}
	next := map[string]engine.StopView{}
	for id, c := range d.couriers {
		if id != reporter && len(c.route) > 0 {
			next[id] = c.route[0]
		}
	}
	touched := map[string]bool{}
	for _, a := range fx.Dispatches {
		c := d.couriers[a.CourierID]
		if len(c.held) >= c.capacity {
			log.Fatalf("courier %s dispatched beyond its capacity", a.CourierID)
		}
		c.held = append(c.held, a.OrderID)
		c.route = append(c.route, engine.StopView{OrderID: a.OrderID, Action: engine.ActionPickup},
			engine.StopView{OrderID: a.OrderID, Action: engine.ActionDropoff})
		touched[a.CourierID] = true
	}
	for _, r := range fx.Routes {
		c := d.couriers[r.CourierID]
		if len(r.Stops) != len(c.route) {
			log.Fatalf("route %v does not replace %v", r.Stops, c.route)
		}
		for _, s := range r.Stops {
			if !slices.Contains(c.route, s) {
				log.Fatalf("route %v names a stop %s does not owe", r.Stops, r.CourierID)
			}
		}
		if was, onWay := next[r.CourierID]; onWay && r.Stops[0] != was {
			log.Fatalf("courier %s was on its way to %v and was sent to %v", r.CourierID, was, r.Stops[0])
		}
		c.route = slices.Clone(r.Stops)
	}
	for _, seed := range d.day.Reset.Couriers {
		if _, onWay := next[seed.ID]; touched[seed.ID] && !onWay && seed.ID != reporter {
			d.leave(seed.ID, d.highest)
		}
	}
	if reporter != "" && len(d.couriers[reporter].route) > 0 {
		d.leave(reporter, d.highest)
	}
}

func (d *driver) place(i int) {
	o := d.day.Orders[i]
	rest := d.day.Reset.Restaurants[o.Restaurant]
	body := fmt.Sprintf(`{"restaurant_id":%q,"dropoff":{"x":%d,"y":%d},"price":%d,"at":%d}`,
		rest.ID, o.Dropoff.X, o.Dropoff.Y, o.Price, d.now)
	status, reply := d.post("/orders", "tu1", body)
	switch status {
	case 409:
	case 201:
		var placed struct {
			Order engine.OrderView `json:"order"`
		}
		if err := json.Unmarshal([]byte(reply), &placed); err != nil {
			log.Fatal(err)
		}
		d.orders[placed.Order.OrderID] = &order{pickup: rest.Location, dropoff: o.Dropoff, ready: placed.Order.ReadyAt}
		d.highest = d.now
		d.apply(reply, "")
	default:
		log.Fatalf("order: %d %s", status, reply)
	}
}

func reportBody(s engine.StopView, at int64) string {
	event := engine.EventDelivered
	if s.Action == engine.ActionPickup {
		event = engine.EventPickedUp
	}
	return fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, s.OrderID, at)
}

func (d *driver) report(id string, made int64) {
	c := d.couriers[id]
	stop := c.route[0]
	o := d.orders[stop.OrderID]
	status, reply := d.post("/couriers/"+id+"/reports", c.token, reportBody(stop, made))
	if status != 200 {
		log.Fatalf("report of %v by %s made at %d, sent at %d: %d %s", stop, id, made, d.now, status, reply)
	}
	if made < d.highest {
		d.lateSent++
	}
	d.highest = max(d.highest, made)
	here := stopPlace(o, stop)
	var onBoard []*order
	for _, held := range c.held {
		if d.orders[held].onBoard {
			onBoard = append(onBoard, d.orders[held])
		}
	}
	for _, x := range onBoard {
		x.pay += model.LegShare(c.location, here, len(onBoard))
	}
	c.location, c.reported = here, made
	c.route = c.route[1:]
	if stop.Action == engine.ActionPickup {
		o.onBoard = true
	} else {
		o.onBoard = false
		c.held = slices.DeleteFunc(c.held, func(h string) bool { return h == stop.OrderID })
		_, d.fees[stop.OrderID], _ = model.Split(d.price(stop.OrderID), o.pay)
	}
	d.apply(reply, id)
}

// price asks the service for an order's price.
func (d *driver) price(id string) int64 {
	var o engine.OrderView
	d.get("/orders/"+id, &o)
	return o.Price
}

// play advances the day to the tick at until and reports whether anything is
// still to happen.
func (d *driver) play(until int64) bool {
	for tick := d.highest/60*60 + 60; tick <= until; tick += 60 {
		for {
			best := -1
			for i, e := range d.events {
				if e.at <= tick && (best < 0 || e.at < d.events[best].at || e.at == d.events[best].at && e.kind < d.events[best].kind) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			e := d.events[best]
			d.events = slices.Delete(d.events, best, best+1)
			d.now = max(d.now, e.at)
			if e.kind == 1 {
				// A customer's request cannot be older than the day.
				d.now = max(d.now, d.highest)
				d.place(e.request)
			} else {
				d.report(e.courier, e.made)
			}
		}
		d.now = tick
		status, reply := d.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, tick))
		if status != 200 {
			log.Fatalf("tick: %d %s", status, reply)
		}
		d.highest = tick
		d.apply(reply, "")
		if d.every > 0 && tick/60%d.every == 0 {
			m := moment{At: tick, Orders: d.pages("/orders", "orders")}
			d.get("/summary", &m.Summary)
			d.moments = append(d.moments, m)
		}
	}
	return len(d.events) > 0
}

func (d *driver) snapshot() history {
	h := history{Exchanges: slices.Clone(d.log), Moments: slices.Clone(d.moments), Orders: d.pages("/orders", "orders"),
		Ledger: d.pages("/ledger", "entries"), Couriers: d.couriersNow(), ETA: d.expected()}
	d.get("/summary", &h.Summary)
	return h
}

func same(what string, got, want any) {
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		log.Fatalf("%s differs:\n got %.600s\nwant %.600s", what, g, w)
	}
}

// asKnownBy removes from an order read from stage 3 what the service of the
// history did not say, checking that there is nothing to say: no order of an
// earlier stage is scheduled, and a read of the past has no estimate.
func asKnownBy(when string, o, known map[string]any, eta *int64) map[string]any {
	if _, ok := known["eta"]; ok {
		return o
	}
	if v, ok := o["scheduled_for"]; !ok || v != nil {
		log.Fatalf("%s: scheduled_for of %v", when, o)
	}
	got, ok := o["eta"]
	switch {
	case !ok, eta == nil && got != nil:
		log.Fatalf("%s: eta of %v, expected none", when, o)
	case eta != nil && got != float64(*eta):
		log.Fatalf("%s: eta of %v, the courier apps expect %d", when, o, *eta)
	}
	delete(o, "scheduled_for")
	delete(o, "eta")
	return o
}

// verify checks that the service at d.base agrees with the history. A history of
// an earlier stage knows nothing of later fields, which must follow from it.
func (d *driver) verify(h history, when string) {
	before := time.Now()
	for _, x := range h.Exchanges {
		status, reply := d.send("POST", x.Path, x.Token, x.Key, x.Body)
		if status != x.Status || reply != x.Reply {
			log.Fatalf("%s: repeat of %s %s: %d %s\nfirst: %d %s", when, x.Path, x.Body, status, reply, x.Status, x.Reply)
		}
	}
	orders := d.pages("/orders", "orders")
	if len(orders) != len(h.Orders) {
		log.Fatalf("%s: %d orders, want %d", when, len(orders), len(h.Orders))
	}
	estimates := 0
	for i, o := range orders {
		var eta *int64
		if v, ok := h.ETA[o["order_id"].(string)]; ok {
			eta = &v
			estimates++
			if got := o["eta"]; got != float64(v) {
				log.Fatalf("%s: eta of %v, the courier apps expect %d", when, o, v)
			}
		} else if o["eta"] != nil {
			log.Fatalf("%s: eta of %v, expected none", when, o)
		}
		same(when+": order", asKnownBy(when, o, h.Orders[i], eta), h.Orders[i])
	}
	if estimates != len(h.ETA) {
		log.Fatalf("%s: %d estimates, the apps have %d", when, estimates, len(h.ETA))
	}
	same(when+": ledger", d.pages("/ledger", "entries"), h.Ledger)
	var summary map[string]any
	d.get("/summary", &summary)
	same(when+": summary", summary, h.Summary)
	couriers := d.couriersNow()
	for i, c := range couriers {
		want := map[string]any{}
		for k, v := range h.Couriers[i] {
			want[k] = v
		}
		if _, ok := want["capacity"]; !ok { // a stage 1 record
			want["capacity"] = float64(1)
			ids, route := []any{}, []any{}
			stop := func(action string) any {
				return map[string]any{"order_id": want["order_id"], "action": action}
			}
			switch want["status"] {
			case "to_pickup":
				ids, route = []any{want["order_id"]}, []any{stop("pickup"), stop("dropoff")}
			case "to_dropoff":
				ids, route = []any{want["order_id"]}, []any{stop("dropoff")}
			}
			want["order_ids"], want["route"] = ids, route
		}
		want["shift"] = h.Couriers[i]["shift"]
		same(fmt.Sprintf("%s: courier %v", when, c["courier_id"]), c, want)
	}
	var list struct {
		Couriers []map[string]any `json:"couriers"`
	}
	d.get("/couriers", &list)
	same(when+": GET /couriers", list.Couriers, couriers)
	reads := 0
	for _, m := range h.Moments {
		var past map[string]any
		d.get(fmt.Sprintf("/summary?as_of=%d", m.At), &past)
		same(fmt.Sprintf("%s: summary as of %d", when, m.At), past, m.Summary)
		placed := map[string]bool{}
		for k, o := range m.Orders {
			placed[o["order_id"].(string)] = true
			if k%7 == int(m.At/300)%7 { // a rotating sample of the orders
				var then map[string]any
				d.get(fmt.Sprintf("/orders/%s?as_of=%d", o["order_id"], m.At), &then)
				// Moments were read live before the upgrade: stage 1 and 2 have
				// no estimate, and neither does a read of the past.
				same(fmt.Sprintf("%s: order %s as of %d", when, o["order_id"], m.At), asKnownBy(when, then, o, nil), o)
				reads++
			}
		}
		for _, o := range h.Orders {
			if id := o["order_id"].(string); !placed[id] {
				status, body := d.send("GET", fmt.Sprintf("/orders/%s?as_of=%d", id, m.At), "ops", nil, "")
				if status != 404 {
					log.Fatalf("%s: order %s did not exist at %d: %d %s", when, id, m.At, status, body)
				}
				break
			}
		}
	}
	fmt.Printf("ok  %-34s %d responses repeated, %d past summaries and %d past orders match, %d estimates agree (%s)\n",
		when, len(h.Exchanges), len(h.Moments), reads, estimates, time.Since(before).Round(time.Millisecond))
}

func (d *driver) transfer(from, to string) []byte {
	d.base = from
	status, doc := d.send("GET", "/_test/export", "", nil, "")
	if status != 200 {
		log.Fatalf("export: %d %s", status, doc)
	}
	d.base = to
	if status, body := d.send("POST", "/_test/import", "", nil, doc); status != 204 {
		log.Fatalf("import into %s: %d %s", to, status, body)
	}
	return []byte(doc)
}

func (d *driver) restart(command string) {
	c := exec.Command("sh", "-c", command)
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		log.Fatalf("restart: %v", err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if resp, err := d.client.Get(d.base + "/health"); err == nil {
			resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			log.Fatal("the service did not come back")
		}
	}
}

// stale sends, for every courier under way that has reported before, its next
// stop with an at just before that report, which must be refused as stale.
func (d *driver) stale() int {
	sent := 0
	for _, seed := range d.day.Reset.Couriers {
		c := d.couriers[seed.ID]
		if len(c.route) == 0 || c.reported == 0 {
			continue
		}
		status, reply := d.post("/couriers/"+seed.ID+"/reports", c.token, reportBody(c.route[0], c.reported-1))
		if status != 409 || !strings.Contains(reply, "stale_time") {
			log.Fatalf("a report before the courier's last one: %d %s", status, reply)
		}
		sent++
	}
	return sent
}

// midway reports whether couriers are under way to pickups and to drop-offs and
// some orders wait for dispatch.
func (d *driver) midway() bool {
	to := map[string]bool{}
	for _, c := range d.couriers {
		if len(c.route) > 0 {
			to[c.route[0].Action] = true
		}
	}
	placed := d.pages("/orders?status=placed&", "orders")
	return to[engine.ActionPickup] && to[engine.ActionDropoff] && len(placed) > 0
}

// reset loads the day into a service of the given stage.
func (d *driver) reset(stage string) {
	var couriers []map[string]any
	for _, seed := range d.day.Reset.Couriers {
		c := map[string]any{"courier_id": seed.ID, "location": seed.Location, "token": seed.Token}
		capacity := 1
		if stage != "1" && seed.Capacity > 0 {
			c["capacity"], capacity = seed.Capacity, seed.Capacity
		}
		couriers = append(couriers, c)
		d.couriers[seed.ID] = &courier{token: seed.Token, location: seed.Location, capacity: capacity}
	}
	body, err := json.Marshal(map[string]any{"restaurants": d.day.Reset.Restaurants, "couriers": couriers,
		"customers": d.day.Reset.Customers, "ops_token": d.day.Reset.OpsToken})
	if err != nil {
		log.Fatal(err)
	}
	if status, reply := d.send("POST", "/_test/reset", "", nil, string(body)); status != 204 {
		log.Fatalf("reset: %d %s", status, reply)
	}
}

func describe(stage string, d *driver, h history) {
	statuses := map[any]int{}
	for _, c := range h.Couriers {
		statuses[c["status"]]++
	}
	orders := map[any]int{}
	for _, o := range h.Orders {
		orders[o["status"]]++
	}
	codes := map[int]int{}
	for _, x := range h.Exchanges {
		codes[x.Status]++
	}
	fmt.Printf("stage %s at %d: couriers %v, orders %v, stored responses by status %v\n", stage, d.highest, statuses, orders, codes)
	if statuses["to_pickup"] == 0 || statuses["to_dropoff"] == 0 || orders["delivered"] == 0 || orders["placed"] == 0 || codes[409] == 0 {
		log.Fatal("the day is not far enough along to prove the upgrade; choose another -cut or -seed")
	}
}

func main() {
	path := flag.String("path", "1-2-3", "services the day goes through: 1-3, 2-3 or 1-2-3")
	stage1 := flag.String("stage1", "http://localhost:8001", "running stage 1 service")
	stage2 := flag.String("stage2", "http://localhost:8002", "running stage 2 service")
	next := flag.String("new", "http://localhost:8003", "running stage 3 service")
	second := flag.String("second", "http://localhost:8004", "another running stage 3 service")
	restart := flag.String("restart", "", "command that kills and restarts the stage 3 service")
	cut := flag.Int64("cut", 5400, "time of day of the first upgrade")
	fixture := flag.String("fixture", "", "directory to write the document imported into stage 3 and its history to")
	every := flag.Int64("every", 5, "ticks between the moments noted before the upgrade")
	seed := flag.Uint64("seed", 7, "day to generate")
	late := flag.Float64("late", 0.25, "share of reports arriving late after the upgrade")
	flag.Parse()

	stages := strings.Split(*path, "-")
	scenario := sim.Scenario{Restaurants: 6, Couriers: 7, Orders: 220, Day: 3 * 3600, Area: 50, Radius: 18}
	if stages[0] != "1" {
		scenario.Seats, scenario.Orders = []int{1, 2, 3, 4}, 300
	}
	day := scenario.Generate(*seed)
	d := &driver{
		day: day, client: &http.Client{Timeout: 30 * time.Second}, every: *every,
		couriers: map[string]*courier{}, orders: map[string]*order{}, fees: map[string]int64{},
		random: rand.New(rand.NewPCG(*seed, 99)),
	}
	url := map[string]string{"1": *stage1, "2": *stage2}
	d.base = url[stages[0]]
	d.reset(stages[0])
	for i, o := range day.Orders {
		d.events = append(d.events, event{at: o.At, kind: 1, request: i})
	}

	// The first part of the day, with some refusals among the replies.
	d.play(*cut / 2)
	d.post("/ticks", "ops", `{"at":0}`)
	d.post("/couriers/c000/reports", "tc000", fmt.Sprintf(`{"event":"delivered","order_id":"none","at":%d}`, d.highest))
	d.play(*cut)
	before := d.snapshot()
	describe(stages[0], d, before)

	if stages[0] == "1" && stages[1] == "2" {
		d.transfer(*stage1, *stage2)
		// Stage 2 knows routes: record the day as it reads it.
		d.moments = nil
		for _, c := range d.couriers {
			c.capacity = 1
		}
		// Go on until couriers are on both kinds of leg, with orders waiting.
		at := *cut + *cut/2
		d.play(at)
		for ; at < 2**cut && !d.midway(); at += 60 {
			d.play(at + 60)
		}
		before = d.snapshot()
		describe("2", d, before)
	}
	for _, o := range before.Orders {
		if _, ok := o["eta"]; ok {
			log.Fatal("the earlier service already gives estimates")
		}
	}
	source := url[stages[len(stages)-2]]

	doc := d.transfer(source, *next)
	if *fixture != "" {
		name := "stage1"
		if stages[len(stages)-2] == "2" {
			name = "stage2" + strings.Repeat("-mixed", map[bool]int{true: 1}[stages[0] == "2"])
		}
		h, err := json.MarshalIndent(before, "", " ")
		if err == nil {
			err = os.WriteFile(filepath.Join(*fixture, name+"-export.json"), doc, 0o644)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(*fixture, name+"-history.json"), h, 0o644)
		}
		if err != nil {
			log.Fatal(err)
		}
	}
	d.verify(before, "imported into stage 3")
	if *restart != "" {
		d.restart(*restart)
		d.verify(before, "after a restart")
	}
	// A copy of the imported state, taken before the day goes on.
	d.transfer(*next, *second)
	d.verify(before, "after a further export and import")

	// Stage 3 carries the day to its end.
	d.base = *next
	refused := d.stale()
	d.every, d.late = 0, *late
	settled := len(before.Ledger)
	end := d.highest
	checks := 0
	for more := true; more; {
		end += 600
		more = d.play(end)
		expected := d.expected()
		for _, o := range d.pages("/orders", "orders") {
			want, underway := expected[o["order_id"].(string)]
			if underway && o["eta"] != float64(want) || !underway && o["eta"] != nil {
				log.Fatalf("at %d: eta of %v, the courier apps expect %d (%t)", d.highest, o, want, underway)
			}
			if underway {
				checks++
			}
		}
		if end > 100*3600 {
			log.Fatal("the day does not end")
		}
	}
	after := d.snapshot()
	same("entries settled before the upgrade", after.Ledger[:settled], before.Ledger)
	for _, e := range after.Ledger[settled:] {
		id := e["order_id"].(string)
		if want := d.fees[id]; int64(e["courier"].(float64)) != want ||
			int64(e["restaurant"].(float64)+e["courier"].(float64)+e["platform"].(float64)) != int64(e["price"].(float64)) {
			log.Fatalf("ledger entry %v: the courier should get %d", e, want)
		}
	}
	waiting := 0
	for _, o := range after.Orders {
		if o["status"] != "delivered" {
			waiting++
		}
	}
	fmt.Printf("stage 3 finished the day at %d: %d orders, %d delivered (%d of them after the upgrade), %d not delivered; "+
		"%d late reports accepted, %d older reports refused, %d estimates checked\n",
		d.highest, len(after.Orders), len(after.Ledger), len(after.Ledger)-settled, waiting, d.lateSent, refused, checks)
	if waiting > 0 || len(after.Ledger) == settled || d.lateSent == 0 || refused == 0 || checks == 0 {
		log.Fatal("the day did not continue properly")
	}
	// Late reports have rewritten parts of the past of the day since the upgrade.
	after.Moments = before.Moments
	d.verify(after, "end of the day")
	if *restart != "" {
		d.restart(*restart)
		d.verify(after, "end of day after a restart")
	}
	d.transfer(*next, *second)
	d.verify(after, "end of day after export and import")
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(after.Summary)
	fmt.Printf("PASS  path %s, summary %s", *path, buf.String())
}
