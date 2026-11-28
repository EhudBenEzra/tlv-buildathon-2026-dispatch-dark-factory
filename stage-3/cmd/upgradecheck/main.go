// Command upgradecheck proves the upgrade from a running stage 1 service. It plays
// the first part of a day against stage 1, noting every response and what the day
// looked like along the way, moves the state into stage 2, and checks that
// responses repeat byte for byte, that the past reads as it was, that the day
// continues correctly, and that all of it survives a restart and a further export
// and import.
//
//	upgradecheck -old http://localhost:8001 -new http://localhost:8002 \
//	  -second http://localhost:8003 -restart 'docker kill s2 && docker start s2'
//
// All three services are reset or imported into, so never point it at data worth
// keeping.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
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
}

type courier struct {
	token    string
	location model.Location
	route    []engine.StopView // non-empty while under way
}

type event struct {
	at      int64
	kind    int // 0 report, 1 order
	courier string
	request int
}

type driver struct {
	day      sim.Day
	client   *http.Client
	base     string
	couriers map[string]*courier
	places   map[string][2]model.Location // order id to pickup and drop-off
	ready    map[string]int64
	events   []event
	log      []exchange
	moments  []moment
	keys     int
	now      int64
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

func (d *driver) orders() []map[string]any {
	var all []map[string]any
	after := ""
	for {
		var page struct {
			Orders  []map[string]any `json:"orders"`
			HasMore bool             `json:"has_more"`
		}
		d.get("/orders?limit=200"+after, &page)
		all = append(all, page.Orders...)
		if !page.HasMore {
			return all
		}
		after = "&after=" + page.Orders[len(page.Orders)-1]["order_id"].(string)
	}
}

func (d *driver) ledger() []map[string]any {
	all := []map[string]any{}
	after := ""
	for {
		var page struct {
			Entries []map[string]any `json:"entries"`
			HasMore bool             `json:"has_more"`
		}
		d.get("/ledger?limit=200"+after, &page)
		all = append(all, page.Entries...)
		if !page.HasMore {
			return all
		}
		after = "&after=" + page.Entries[len(page.Entries)-1]["order_id"].(string)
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

func (d *driver) leave(id string, at int64) {
	c := d.couriers[id]
	next := c.route[0]
	place := d.places[next.OrderID][1]
	if next.Action == engine.ActionPickup {
		place = d.places[next.OrderID][0]
	}
	arrive := at + model.SecondsBlock*model.Blocks(c.location, place)
	if next.Action == engine.ActionPickup {
		arrive = max(arrive, d.ready[next.OrderID])
	}
	d.events = append(d.events, event{at: arrive, kind: 0, courier: id})
}

// apply does what the courier apps do with a successful response. Stage 1 sends
// dispatches only; stage 2 also sends routes.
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
		if len(c.route) > 0 {
			log.Fatalf("courier %s of capacity 1 dispatched while holding an order", a.CourierID)
		}
		c.route = []engine.StopView{{OrderID: a.OrderID, Action: engine.ActionPickup}, {OrderID: a.OrderID, Action: engine.ActionDropoff}}
		touched[a.CourierID] = true
	}
	for _, r := range fx.Routes {
		c := d.couriers[r.CourierID]
		if !slices.Equal(r.Stops, c.route) {
			log.Fatalf("a courier with one order has one possible route, got %v for %v", r.Stops, c.route)
		}
	}
	for _, seed := range d.day.Reset.Couriers {
		if _, onWay := next[seed.ID]; touched[seed.ID] && !onWay && seed.ID != reporter {
			d.leave(seed.ID, d.now)
		}
	}
	if reporter != "" && len(d.couriers[reporter].route) > 0 {
		d.leave(reporter, d.now)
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
		d.places[placed.Order.OrderID] = [2]model.Location{rest.Location, o.Dropoff}
		d.ready[placed.Order.OrderID] = placed.Order.ReadyAt
		d.apply(reply, "")
	default:
		log.Fatalf("order: %d %s", status, reply)
	}
}

func (d *driver) report(id string) {
	c := d.couriers[id]
	stop := c.route[0]
	event, place := engine.EventDelivered, d.places[stop.OrderID][1]
	if stop.Action == engine.ActionPickup {
		event, place = engine.EventPickedUp, d.places[stop.OrderID][0]
	}
	status, reply := d.post("/couriers/"+id+"/reports", c.token,
		fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, stop.OrderID, d.now))
	if status != 200 {
		log.Fatalf("report of %s by %s: %d %s", event, id, status, reply)
	}
	c.location = place
	c.route = c.route[1:]
	d.apply(reply, id)
}

// play advances the day to the tick at until, noting the day after every fifth
// tick, and reports whether anything is still to happen.
func (d *driver) play(until int64) bool {
	for tick := d.now/60*60 + 60; tick <= until; tick += 60 {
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
			d.now = e.at
			if e.kind == 1 {
				d.place(e.request)
			} else {
				d.report(e.courier)
			}
		}
		d.now = tick
		status, reply := d.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, tick))
		if status != 200 {
			log.Fatalf("tick: %d %s", status, reply)
		}
		d.apply(reply, "")
		if tick/60%5 == 0 {
			m := moment{At: tick, Orders: d.orders()}
			d.get("/summary", &m.Summary)
			d.moments = append(d.moments, m)
		}
	}
	return len(d.events) > 0
}

func (d *driver) snapshot() history {
	h := history{Exchanges: d.log, Moments: d.moments, Orders: d.orders(), Ledger: d.ledger(), Couriers: d.couriersNow()}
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

// verify checks that the service at d.base agrees with the history. A stage 1
// history knows nothing of capacity or routes, which must follow from it.
func (d *driver) verify(h history, when string) {
	before := time.Now()
	for _, x := range h.Exchanges {
		status, reply := d.send("POST", x.Path, x.Token, x.Key, x.Body)
		if status != x.Status || reply != x.Reply {
			log.Fatalf("%s: repeat of %s %s: %d %s\nfirst: %d %s", when, x.Path, x.Body, status, reply, x.Status, x.Reply)
		}
	}
	same(when+": orders", d.orders(), h.Orders)
	same(when+": ledger", d.ledger(), h.Ledger)
	var summary map[string]any
	d.get("/summary", &summary)
	same(when+": summary", summary, h.Summary)
	couriers := d.couriersNow()
	for i, c := range couriers {
		want := map[string]any{}
		for k, v := range h.Couriers[i] {
			want[k] = v
		}
		if _, stage1 := want["capacity"]; !stage1 {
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
				same(fmt.Sprintf("%s: order %s as of %d", when, o["order_id"], m.At), then, o)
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
	fmt.Printf("ok  %-40s %d responses repeated, %d past summaries and %d past orders match (%s)\n",
		when, len(h.Exchanges), len(h.Moments), reads, time.Since(before).Round(time.Millisecond))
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

func main() {
	old := flag.String("old", "http://localhost:8001", "running stage 1 service")
	next := flag.String("new", "http://localhost:8002", "running stage 2 service")
	second := flag.String("second", "http://localhost:8003", "another running stage 2 service")
	restart := flag.String("restart", "", "command that kills and restarts the stage 2 service")
	cut := flag.Int64("cut", 5400, "time of day at which the upgrade happens")
	fixture := flag.String("fixture", "", "directory to write the stage 1 document and history to")
	seed := flag.Uint64("seed", 7, "day to generate")
	flag.Parse()

	day := sim.Scenario{Restaurants: 6, Couriers: 7, Orders: 220, Day: 3 * 3600, Area: 50, Radius: 18}.Generate(*seed)
	d := &driver{
		day: day, client: &http.Client{Timeout: 30 * time.Second}, base: *old,
		couriers: map[string]*courier{}, places: map[string][2]model.Location{}, ready: map[string]int64{},
	}
	var couriers []map[string]any
	for _, c := range day.Reset.Couriers {
		d.couriers[c.ID] = &courier{token: c.Token, location: c.Location}
		couriers = append(couriers, map[string]any{"courier_id": c.ID, "location": c.Location, "token": c.Token})
	}
	reset, err := json.Marshal(map[string]any{"restaurants": day.Reset.Restaurants, "couriers": couriers,
		"customers": day.Reset.Customers, "ops_token": day.Reset.OpsToken})
	if err != nil {
		log.Fatal(err)
	}
	if status, body := d.send("POST", "/_test/reset", "", nil, string(reset)); status != 204 {
		log.Fatalf("reset: %d %s", status, body)
	}
	for i, o := range day.Orders {
		d.events = append(d.events, event{at: o.At, kind: 1, request: i})
	}

	// Stage 1: the first part of the day, with some refusals among the replies.
	d.play(*cut / 2)
	d.post("/ticks", "ops", `{"at":0}`)
	d.post("/couriers/c000/reports", "tc000", fmt.Sprintf(`{"event":"delivered","order_id":"none","at":%d}`, d.now))
	d.play(*cut)
	before := d.snapshot()
	statuses := map[any]int{}
	for _, c := range before.Couriers {
		statuses[c["status"]]++
	}
	orders := map[any]int{}
	for _, o := range before.Orders {
		orders[o["status"]]++
	}
	codes := map[int]int{}
	for _, x := range before.Exchanges {
		codes[x.Status]++
	}
	fmt.Printf("stage 1 at %d: couriers %v, orders %v, stored responses by status %v\n", d.now, statuses, orders, codes)
	if statuses["to_pickup"] == 0 || statuses["to_dropoff"] == 0 || orders["delivered"] == 0 || orders["placed"] == 0 || codes[409] == 0 {
		log.Fatal("the day is not far enough along to prove the upgrade; choose another -cut or -seed")
	}

	doc := d.transfer(*old, *next)
	if *fixture != "" {
		h, err := json.MarshalIndent(before, "", " ")
		if err == nil {
			err = os.WriteFile(filepath.Join(*fixture, "stage1-export.json"), doc, 0o644)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(*fixture, "stage1-history.json"), h, 0o644)
		}
		if err != nil {
			log.Fatal(err)
		}
	}
	d.verify(before, "imported from stage 1")
	if *restart != "" {
		command := exec.Command("sh", "-c", *restart)
		command.Stderr = os.Stderr
		if err := command.Run(); err != nil {
			log.Fatalf("restart: %v", err)
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			if resp, err := d.client.Get(d.base + "/health"); err == nil {
				resp.Body.Close()
				break
			}
			if time.Now().After(deadline) {
				log.Fatal("the service did not come back")
			}
		}
		d.verify(before, "after a restart")
	}
	// A copy of the imported state, taken before the day goes on.
	d.transfer(*next, *second)
	d.verify(before, "after a further export and import")

	// Stage 2 carries the day to its end.
	d.base = *next
	old1 := len(before.Ledger)
	end := *cut
	for more := true; more; {
		end += 1800
		more = d.play(end)
		if end > 100*3600 {
			log.Fatal("the day does not end")
		}
	}
	after := d.snapshot()
	same("entries settled by stage 1", after.Ledger[:old1], before.Ledger)
	for _, e := range after.Ledger {
		id := e["order_id"].(string)
		price := int64(e["price"].(float64))
		places := d.places[id]
		want := min(600+10*model.Blocks(places[0], places[1]), price-price*70/100)
		if int64(e["courier"].(float64)) != want || int64(e["restaurant"].(float64)+e["courier"].(float64)+e["platform"].(float64)) != price {
			log.Fatalf("ledger entry %v: the courier should get %d", e, want)
		}
	}
	waiting := 0
	for _, o := range after.Orders {
		if o["status"] != "delivered" {
			waiting++
		}
	}
	fmt.Printf("stage 2 finished the day at %d: %d orders, %d delivered (%d of them after the upgrade), %d not delivered\n",
		d.now, len(after.Orders), len(after.Ledger), len(after.Ledger)-old1, waiting)
	if waiting > 0 || len(after.Ledger) == old1 {
		log.Fatal("the day did not continue properly")
	}
	d.verify(after, "end of the day")
	d.transfer(*next, *second)
	d.verify(after, "end of day after export and import")
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(after.Summary)
	fmt.Printf("PASS  summary %s", buf.String())
}
