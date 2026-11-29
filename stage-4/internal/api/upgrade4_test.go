package api_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// testdata also holds documents of the stage 3 service: a day with traffic,
// shifts, scheduled orders and late reports, and one that began in stage 1 and
// went through stage 2.

func TestImportOfStage3Export(t *testing.T) {
	for _, name := range []string{"stage3", "stage3-mixed"} {
		t.Run(name, func(t *testing.T) {
			document, h := loadFixture(t, name)
			if len(h.Exchanges) == 0 || len(h.Moments) == 0 || len(h.Ledger) == 0 || len(h.ETA) == 0 {
				t.Fatal("the fixture does not cover a day in progress")
			}
			s := newService(t)
			if r := s.do("POST", "/_test/import", "", "", document); r.status != 204 {
				t.Fatalf("import: %d %s", r.status, r.raw)
			}
			s.checkUpgraded(h, "imported")
			s.restart()
			s.checkUpgraded(h, "after a restart")
			target := s.importFrom()
			target.checkUpgraded(h, "after a further export and import")
			target.restart()
			target.checkUpgraded(h, "after that and a restart")
			target.checkContinues(h)
		})
	}
}

// reported is an accepted report of a stop that an earlier service answered.
type reported struct {
	token, event, order string
	location            any // where the courier was after it
}

// reportsOf collects, per courier, the reports of stops in a history.
func reportsOf(t *testing.T, h *stage1History) map[string][]reported {
	t.Helper()
	out := map[string][]reported{}
	for _, x := range h.Exchanges {
		id, ok := strings.CutPrefix(x.Path, "/couriers/")
		if !ok || x.Status != 200 {
			continue
		}
		var request struct {
			Event   string `json:"event"`
			OrderID string `json:"order_id"`
		}
		if err := json.Unmarshal([]byte(x.Body), &request); err != nil {
			t.Fatal(err)
		}
		courier := plain(t, x.Reply)["courier"].(map[string]any)
		id = strings.TrimSuffix(id, "/reports")
		out[id] = append(out[id], reported{x.Token, request.Event, request.OrderID, courier["location"]})
	}
	return out
}

// A courier's last report can be taken back even when an earlier service accepted
// it. Every courier of every document that has reported at least twice is tried on
// its own: a courier's first report alone leaves no trace of where it set out
// from.
func TestUndoOfAReportMadeBeforeTheUpgrade(t *testing.T) {
	for _, name := range []string{"stage1", "stage2", "stage2-mixed", "stage3", "stage3-mixed"} {
		t.Run(name, func(t *testing.T) {
			document, h := loadFixture(t, name)
			now := int64(h.Summary["at"].(float64))
			s := newService(t)
			undone := map[string]int{}
			for courier, reports := range reportsOf(t, h) {
				if len(reports) < 2 {
					continue
				}
				last, previous := reports[len(reports)-1], reports[len(reports)-2]
				if r := s.do("POST", "/_test/import", "", "", document); r.status != 204 {
					t.Fatalf("import: %d %s", r.status, r.raw)
				}
				read := func(path string) map[string]any {
					t.Helper()
					r := s.get(path, "ops")
					expect(t, r, 200, "")
					return plain(t, r.raw)
				}
				before := read("/couriers/" + courier)
				orderBefore := read("/orders/" + last.order)
				summaryBefore := read("/summary")
				send := func(order string, at int64) reply {
					t.Helper()
					return s.post("/couriers/"+courier+"/reports", last.token,
						fmt.Sprintf(`{"event":"undo","order_id":%q,"at":%d}`, order, at))
				}
				if now > 0 {
					expect(t, send(last.order, now-1), 409, "stale_time")
				}
				expect(t, send("o999999999", now), 409, "wrong_order")
				r := send(last.order, now)
				expect(t, r, 200, "")
				expect(t, send(last.order, now), 409, "wrong_state")

				after := read("/couriers/" + courier)
				if !reflect.DeepEqual(after["location"], previous.location) {
					t.Fatalf("%s: located at %v, was at %v before its report", courier, after["location"], previous.location)
				}
				action := map[string]string{"picked_up": "pickup", "delivered": "dropoff"}[last.event]
				route := after["route"].([]any)
				if want := map[string]any{"order_id": last.order, "action": action}; len(route) == 0 ||
					!reflect.DeepEqual(route[0], want) {
					t.Fatalf("%s: route %v does not start with the stop taken back %v", courier, route, want)
				}
				o := read("/orders/" + last.order)
				switch last.event {
				case "picked_up":
					if o["status"] != "dispatched" || o["picked_up_at"] != nil {
						t.Fatalf("%v", o)
					}
					if past := read(fmt.Sprintf("/orders/%s?as_of=%d", last.order, now)); past["picked_up_at"] != nil {
						t.Fatalf("the pickup was never made: %v", past)
					}
				case "delivered":
					if o["status"] != "picked_up" || o["delivered_at"] != nil || o["courier_id"] != courier ||
						after["delivered_count"] != before["delivered_count"].(float64)-1 {
						t.Fatalf("%v %v", o, after)
					}
					ids := after["order_ids"].([]any)
					found := false
					for _, id := range ids {
						found = found || id == last.order
					}
					if !found {
						t.Fatalf("%s does not hold %s again: %v", courier, last.order, ids)
					}
					for _, e := range read("/ledger?limit=200")["entries"].([]any) {
						if e.(map[string]any)["order_id"] == last.order {
							t.Fatalf("the ledger still holds %v", e)
						}
					}
					summary := read("/summary")
					if summary["delivered"] != summaryBefore["delivered"].(float64)-1 {
						t.Fatalf("%v after %v", summary, summaryBefore)
					}
					past := read(fmt.Sprintf("/summary?as_of=%d", now))
					if !reflect.DeepEqual(past, summary) {
						t.Fatalf("as of now %v, now %v", past, summary)
					}
				}
				// Orders given back are placed again, unless dispatched anew.
				for _, id := range before["order_ids"].([]any) {
					v := read("/orders/" + id.(string))
					if v["status"] == "placed" && (v["courier_id"] != nil || v["dispatched_at"] != nil) {
						t.Fatalf("%v", v)
					}
				}
				// The courier makes the stop again, and the day agrees with itself
				// after a restart.
				again := now + 100_000
				expect(t, s.post("/couriers/"+courier+"/reports", last.token,
					fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, last.event, last.order, again)), 200, "")
				if v := read("/orders/" + last.order); v[last.event+"_at"] != float64(again) {
					t.Fatalf("%v", v)
				}
				if last.event == "delivered" {
					entries := read("/ledger?limit=200")["entries"].([]any)
					entry := entries[len(entries)-1].(map[string]any)
					var first map[string]any
					for _, e := range h.Ledger {
						if e["order_id"] == last.order {
							first = e
						}
					}
					// The same leg earns the same pay.
					if entry["order_id"] != last.order || entry["courier"] != first["courier"] ||
						orderBefore["price"] != entry["price"] {
						t.Fatalf("delivered again: %v, first %v", entry, first)
					}
				}
				snapshot := s.snapshotReads()
				s.restart()
				if s.snapshotReads() != snapshot {
					t.Fatal("a restart changed the state")
				}
				undone[last.event]++
			}
			if undone["picked_up"] == 0 && undone["delivered"] == 0 {
				t.Fatalf("nothing was taken back: %v", undone)
			}
			t.Log(undone)
		})
	}
}
