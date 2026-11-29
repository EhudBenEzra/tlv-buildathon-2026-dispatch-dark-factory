// Command upgradecheck proves the upgrades from running services of the earlier
// stages. Courier, customer and operations apps (package sim) play a day against
// an earlier service and, in the middle of it, with couriers on their way and,
// from stage 3, late reports behind them, the state moves into a later service,
// along any chain of stages that ends in stage 4. At every move the tool checks
// that every response sent so far is repeated byte for byte, that the day and its
// past read as they did, that the estimates are those of the apps and that
// reports older than a courier's last one are still refused. After the last move
// the courier apps take back reports the earlier service accepted, and the day is
// carried to its end with cancellations, couriers going offline, reports taken
// back and orders from two restaurants, every response checked against the rules.
// All of it must survive a restart and a further export and import.
//
//	upgradecheck -path 1-2-3-4 -stage1 http://localhost:8001 -stage2 http://localhost:8002 \
//	  -stage3 http://localhost:8003 -new http://localhost:8004 -second http://localhost:8005 \
//	  -restart 'docker kill s4 && docker start s4'
//
// All services are reset or imported into, so never point it at data worth
// keeping.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"dispatch/internal/engine"
	"dispatch/internal/sim"
)

// moment is what the day looked like at a tick.
type moment struct {
	At      int64            `json:"at"`
	Summary map[string]any   `json:"summary"`
	Orders  []map[string]any `json:"orders"`
	logged  int              // requests sent by then
}

// history is everything a later service must agree with.
type history struct {
	Exchanges []sim.Exchange   `json:"exchanges"`
	Moments   []moment         `json:"moments"`
	Orders    []map[string]any `json:"orders"`
	Ledger    []map[string]any `json:"ledger"`
	Summary   map[string]any   `json:"summary"`
	Couriers  []map[string]any `json:"couriers"`
	// ETA is when the courier apps expect each order under way to arrive.
	ETA map[string]int64 `json:"eta"`
}

type check struct {
	day     sim.Day
	log     []sim.Exchange
	moments []moment
	current *sim.Remote
	every   int64
}

func get(s *sim.Remote, path string, into any) {
	resp := s.Send("GET", path, "ops", nil, "")
	if resp.Status != 200 {
		log.Fatalf("GET %s: %d %s", path, resp.Status, resp.Body)
	}
	if err := json.Unmarshal(resp.Body, into); err != nil {
		log.Fatalf("GET %s: %v", path, err)
	}
}

// pages reads a whole list.
func pages(s *sim.Remote, path, field string) []map[string]any {
	all := []map[string]any{}
	after := ""
	for {
		var page map[string]json.RawMessage
		get(s, path+"?limit=200"+after, &page)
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

func (c *check) couriersOf(s *sim.Remote) []map[string]any {
	var all []map[string]any
	for _, seed := range c.day.Reset.Couriers {
		var v map[string]any
		get(s, "/couriers/"+seed.ID, &v)
		all = append(all, v)
	}
	return all
}

// ticked notes the day as it reads at some ticks before the last move.
func (c *check) ticked(stage int, at int64) error {
	if stage == 4 || at/60%c.every != 0 {
		return nil
	}
	m := moment{At: at, Orders: pages(c.current, "/orders", "orders"), logged: len(c.log)}
	get(c.current, "/summary", &m.Summary)
	// A read of the past has no estimate.
	for _, o := range m.Orders {
		if _, ok := o["eta"]; ok {
			o["eta"] = nil
		}
	}
	c.moments = append(c.moments, m)
	return nil
}

type reportBody struct {
	Event   string `json:"event"`
	OrderID string `json:"order_id"`
	At      *int64 `json:"at"`
}

// settled drops the moments that a late report has since rewritten, and counts
// the late reports.
func (c *check) settled() (kept []moment, late int) {
	highest := int64(0)
	earliest := make([]int64, len(c.log)+1) // earliest report accepted from each request on
	earliest[len(c.log)] = 1 << 62
	var isLate []bool
	for _, x := range c.log {
		var b reportBody
		ok := (x.Status == 200 || x.Status == 201) && json.Unmarshal([]byte(x.Body), &b) == nil && b.At != nil
		isLate = append(isLate, ok && b.Event != "" && *b.At < highest)
		if ok {
			highest = max(highest, *b.At)
		}
	}
	for i := len(c.log) - 1; i >= 0; i-- {
		earliest[i] = earliest[i+1]
		var b reportBody
		x := c.log[i]
		if x.Status == 200 && json.Unmarshal([]byte(x.Body), &b) == nil && b.Event != "" && b.At != nil {
			earliest[i] = min(earliest[i], *b.At)
		}
		if isLate[i] {
			late++
		}
	}
	for _, m := range c.moments {
		if earliest[m.logged] > m.At {
			kept = append(kept, m)
		}
	}
	return kept, late
}

func (c *check) snapshot(s *sim.Remote, eta map[string]int64) (history, int) {
	moments, late := c.settled()
	h := history{Exchanges: slices.Clone(c.log), Moments: moments, Orders: pages(s, "/orders", "orders"),
		Ledger: pages(s, "/ledger", "entries"), Couriers: c.couriersOf(s), ETA: eta}
	get(s, "/summary", &h.Summary)
	return h, late
}

func same(what string, got, want any) {
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		log.Fatalf("%s differs:\n got %.600s\nwant %.600s", what, g, w)
	}
}

// added removes from a view the fields the service of the history did not have,
// checking that each says that nothing of the kind has happened. A stage 4
// service must have them all.
func added(when string, stage int, got, old, defaults map[string]any) map[string]any {
	for field, want := range defaults {
		if _, had := old[field]; had {
			continue
		}
		v, ok := got[field]
		if !ok && stage < 4 {
			continue
		}
		if !ok || !reflect.DeepEqual(v, want) {
			log.Fatalf("%s: %s of %v, want %v", when, field, got, want)
		}
		delete(got, field)
	}
	return got
}

var (
	orderDefaults = map[string]any{"scheduled_for": nil, "cancelled_at": nil, "second_restaurant_id": nil,
		"second_ready_at": nil, "second_picked_up_at": nil}
	ledgerDefaults  = map[string]any{"second_restaurant_id": nil, "second_restaurant": float64(0)}
	summaryDefaults = map[string]any{"cancelled": float64(0)}
)

// verify checks that a service of the given stage agrees with the history.
func (c *check) verify(s *sim.Remote, h history, when string) {
	before := time.Now()
	for _, x := range h.Exchanges {
		r := s.Send("POST", x.Path, x.Token, x.Key, x.Body)
		if r.Status != x.Status || string(r.Body) != x.Reply {
			log.Fatalf("%s: repeat of %s %s: %d %s\nfirst: %d %s", when, x.Path, x.Body, r.Status, r.Body, x.Status, x.Reply)
		}
	}
	orders := pages(s, "/orders", "orders")
	if len(orders) != len(h.Orders) {
		log.Fatalf("%s: %d orders, want %d", when, len(orders), len(h.Orders))
	}
	estimates := 0
	for i, o := range orders {
		if s.Stage >= 3 {
			want, underway := h.ETA[o["order_id"].(string)]
			if underway {
				estimates++
			}
			if underway && o["eta"] != float64(want) || !underway && o["eta"] != nil {
				log.Fatalf("%s: eta of %v, the courier apps expect %d (%t)", when, o, want, underway)
			}
			if _, had := h.Orders[i]["eta"]; !had {
				delete(o, "eta")
			}
		}
		same(when+": order", added(when, s.Stage, o, h.Orders[i], orderDefaults), h.Orders[i])
	}
	if s.Stage >= 3 && estimates != len(h.ETA) {
		log.Fatalf("%s: %d estimates, the apps have %d", when, estimates, len(h.ETA))
	}
	ledger := pages(s, "/ledger", "entries")
	if len(ledger) != len(h.Ledger) {
		log.Fatalf("%s: %d ledger entries, want %d", when, len(ledger), len(h.Ledger))
	}
	for i, e := range ledger {
		added(when, s.Stage, e, h.Ledger[i], ledgerDefaults)
	}
	same(when+": ledger", ledger, h.Ledger)
	var summary map[string]any
	get(s, "/summary", &summary)
	same(when+": summary", added(when, s.Stage, summary, h.Summary, summaryDefaults), h.Summary)
	couriers := c.couriersOf(s)
	for i, v := range couriers {
		old := h.Couriers[i]
		want := map[string]any{}
		for k, x := range old {
			want[k] = x
		}
		if _, ok := want["capacity"]; !ok && s.Stage >= 2 { // a stage 1 record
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
		got := added(when, s.Stage, v, old, map[string]any{"offline": false})
		if s.Stage >= 3 {
			if _, had := want["shift"]; !had {
				want["shift"] = nil
			}
		}
		same(fmt.Sprintf("%s: courier %v", when, v["courier_id"]), got, want)
	}
	reads := 0
	for _, m := range h.Moments {
		if s.Stage < 2 {
			break
		}
		var past map[string]any
		get(s, fmt.Sprintf("/summary?as_of=%d", m.At), &past)
		same(fmt.Sprintf("%s: summary as of %d", when, m.At), added(when, s.Stage, past, m.Summary, summaryDefaults), m.Summary)
		placed := map[string]bool{}
		for k, o := range m.Orders {
			placed[o["order_id"].(string)] = true
			if k%7 != int(m.At/300)%7 { // a rotating sample of the orders
				continue
			}
			var then map[string]any
			get(s, fmt.Sprintf("/orders/%s?as_of=%d", o["order_id"], m.At), &then)
			if _, had := o["eta"]; !had && s.Stage >= 3 {
				if then["eta"] != nil {
					log.Fatalf("%s: a read of the past with an estimate: %v", when, then)
				}
				delete(then, "eta")
			}
			same(fmt.Sprintf("%s: order %s as of %d", when, o["order_id"], m.At),
				added(when, s.Stage, then, o, orderDefaults), o)
			reads++
		}
		for _, o := range h.Orders {
			if id := o["order_id"].(string); !placed[id] {
				r := s.Send("GET", fmt.Sprintf("/orders/%s?as_of=%d", id, m.At), "ops", nil, "")
				if r.Status != 404 {
					log.Fatalf("%s: order %s did not exist at %d: %d %s", when, id, m.At, r.Status, r.Body)
				}
				break
			}
		}
	}
	fmt.Printf("ok  %-36s %4d responses repeated, %2d past summaries and %3d past orders match, %2d estimates agree (%s)\n",
		when, len(h.Exchanges), len(h.Moments), reads, estimates, time.Since(before).Round(time.Millisecond))
}

func transfer(from, to *sim.Remote) []byte {
	doc := from.Send("GET", "/_test/export", "", nil, "")
	if doc.Status != 200 {
		log.Fatalf("export: %d %s", doc.Status, doc.Body)
	}
	if r := to.Send("POST", "/_test/import", "", nil, string(doc.Body)); r.Status != 204 {
		log.Fatalf("import into %s: %d %s", to.Base, r.Status, r.Body)
	}
	return doc.Body
}

func restart(command string, s *sim.Remote) {
	c := exec.Command("sh", "-c", command)
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		log.Fatalf("restart: %v", err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if s.Send("GET", "/health", "", nil, "").Status == 200 {
			return
		}
		if time.Now().After(deadline) {
			log.Fatal("the service did not come back")
		}
	}
}

// describe prints how far along the day is and requires that the move proves
// something.
func describe(stage int, p sim.Probe, h history, late int) {
	couriers, orders, codes := map[any]int{}, map[any]int{}, map[int]int{}
	for _, v := range h.Couriers {
		couriers[v["status"]]++
	}
	for _, o := range h.Orders {
		orders[o["status"]]++
	}
	for _, x := range h.Exchanges {
		codes[x.Status]++
	}
	fmt.Printf("stage %d at %d: couriers %v, orders %v, late reports so far %d, stored responses by status %v\n",
		stage, p.Highest, couriers, orders, late, codes)
	if couriers["to_pickup"] == 0 || couriers["to_dropoff"] == 0 || orders["delivered"] == 0 || orders["placed"] == 0 ||
		codes[409] == 0 || stage == 3 && late == 0 {
		log.Fatal("the day is not far enough along to prove the upgrade; choose another -cut or -seed")
	}
}

func main() {
	path := flag.String("path", "1-2-3-4", "stages the day goes through, ascending and ending in 4")
	urls := map[int]*string{
		1: flag.String("stage1", "http://localhost:8001", "running stage 1 service"),
		2: flag.String("stage2", "http://localhost:8002", "running stage 2 service"),
		3: flag.String("stage3", "http://localhost:8003", "running stage 3 service"),
		4: flag.String("new", "http://localhost:8004", "running stage 4 service"),
	}
	second := flag.String("second", "http://localhost:8005", "another running stage 4 service")
	restartCommand := flag.String("restart", "", "command that kills and restarts the stage 4 service")
	cut := flag.Int64("cut", 3600, "time of day of the first move; the others follow at multiples of it")
	fixture := flag.String("fixture", "", "directory to write the document imported into stage 4 and its history to")
	every := flag.Int64("every", 5, "ticks between the moments noted before the last move")
	seed := flag.Uint64("seed", 7, "day to generate")
	flag.Parse()

	var stages []int
	for _, part := range strings.Split(*path, "-") {
		s, err := strconv.Atoi(part)
		if err != nil || s < 1 || s > 4 || len(stages) > 0 && s <= stages[len(stages)-1] {
			log.Fatalf("path %q", *path)
		}
		stages = append(stages, s)
	}
	if len(stages) < 2 || stages[len(stages)-1] != 4 {
		log.Fatalf("path %q must move into stage 4", *path)
	}
	first := stages[0]
	scenario := sim.Scenario{Restaurants: 6, Couriers: 8, Orders: 90 * (len(stages) + 2), Day: *cut * int64(len(stages)+1),
		Area: 50, Radius: 18, Scheduled: 0.15, Late: 0.3, Two: 0.25, Cancels: 0.12, Offline: 0.3, Undo: 0.08}
	if first >= 2 {
		scenario.Seats = []int{1, 2, 3, 4}
	}
	if first >= 3 {
		scenario.Traffic, scenario.Shifts = "rush", "staggered"
	}
	c := &check{day: scenario.Generate(*seed), every: *every}
	remote := func(stage int) *sim.Remote { return sim.NewRemote(*urls[stage], stage, &c.log) }
	c.current = remote(first)

	course := sim.Course{Stage: first, Ticked: c.ticked, Verify: 7}
	for k := 1; k < len(stages); k++ {
		from, to := stages[k-1], stages[k]
		target := remote(to)
		course.Moves = append(course.Moves, sim.Move{
			Service: target, Stage: to, From: *cut * int64(k), TakeBack: to == 4,
			Enter: func(p sim.Probe) error {
				source := c.current
				h, late := c.snapshot(source, p.ETA)
				describe(from, p, h, late)
				if from < 3 {
					for _, o := range h.Orders {
						if _, ok := o["eta"]; ok {
							log.Fatal("the earlier service already gives estimates")
						}
					}
				}
				doc := transfer(source, target)
				c.current = target
				c.verify(target, h, fmt.Sprintf("imported from stage %d into %d", from, to))
				if to < 4 {
					c.moments = h.Moments
					return nil
				}
				if *fixture != "" {
					name := fmt.Sprintf("stage%d", from)
					if first < from {
						name += "-mixed"
					}
					data, err := json.MarshalIndent(h, "", " ")
					if err == nil {
						err = os.WriteFile(filepath.Join(*fixture, name+"-export.json"), doc, 0o644)
					}
					if err == nil {
						err = os.WriteFile(filepath.Join(*fixture, name+"-history.json"), data, 0o644)
					}
					if err != nil {
						return err
					}
				}
				if *restartCommand != "" {
					restart(*restartCommand, target)
					c.verify(target, h, "after a restart")
				}
				// A copy of the imported state, taken before the day goes on.
				other := sim.NewRemote(*second, 4, nil)
				transfer(target, other)
				c.verify(other, h, "after a further export and import")
				// Reports older than a courier's last one are still too old.
				refused := 0
				for _, v := range p.Couriers {
					if len(v.Route) == 0 || v.Reported == 0 {
						continue
					}
					at := v.Reported - 1
					event := engine.EventDelivered
					if v.Route[0].Action == engine.ActionPickup {
						event = engine.EventPickedUp
					}
					call := engine.Call{Token: v.Token, Path: "/couriers/" + v.ID + "/reports",
						Keys: []string{"stale-" + v.ID}}
					r := target.Report(call, v.ID, engine.ReportBody{Event: event, OrderID: v.Route[0].OrderID, At: at}, nil)
					if r.Status != 409 || !strings.Contains(string(r.Body), "stale_time") {
						return fmt.Errorf("a report before the courier's last one: %d %s", r.Status, r.Body)
					}
					refused++
				}
				if refused == 0 {
					return fmt.Errorf("no courier under way had reported before")
				}
				fmt.Printf("ok  %d reports older than their courier's last one refused\n", refused)
				return nil
			},
		})
	}

	result, err := sim.RunCourse(c.day, c.current, course)
	if err != nil {
		log.Fatal(err)
	}
	last := c.current
	if last.Stage != 4 {
		log.Fatal("the day ended before it reached stage 4")
	}
	// The whole day, read back.
	end, late := c.snapshot(last, map[string]int64{})
	end.Moments = nil
	two := 0
	for _, o := range end.Orders {
		if o["second_restaurant_id"] != nil {
			two++
		}
	}
	// The estimates of what is still under way at the end are the service's own.
	for _, o := range end.Orders {
		if v, ok := o["eta"].(float64); ok {
			end.ETA[o["order_id"].(string)] = int64(v)
		}
	}
	c.verify(last, end, "end of the day")
	if *restartCommand != "" {
		restart(*restartCommand, last)
		c.verify(last, end, "end of day after a restart")
	}
	other := sim.NewRemote(*second, 4, nil)
	transfer(last, other)
	c.verify(other, end, "end of day after export and import")
	fmt.Printf("day finished: %d orders accepted (%d from two restaurants), %d delivered, %d cancelled, %d couriers offline, "+
		"%d orders given back, %d reports taken back (%d of them accepted before the upgrade), %d late reports\n",
		result.Accepted, two, result.Delivered, result.Cancelled, result.Offline, result.Returned, result.Undone,
		result.UndoneAcross, late)
	if result.Cancelled == 0 || result.Offline == 0 || result.UndoneAcross == 0 || result.Undone == result.UndoneAcross ||
		two == 0 || late == 0 {
		log.Fatal("the day did not continue with everything stage 4 adds")
	}
	summary, _ := json.Marshal(end.Summary)
	fmt.Printf("PASS  path %s, seed %d, summary %s\n", *path, *seed, summary)
}
