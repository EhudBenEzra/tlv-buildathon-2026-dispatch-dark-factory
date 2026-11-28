package api_test

import (
	"sync"
	"testing"
)

func (s *service) export() string {
	s.t.Helper()
	r := s.get("/_test/export", "")
	expect(s.t, r, 200, "")
	return r.raw
}

// accepted imports a document into a service of its own and counts its orders.
func accepted(t *testing.T, into *service, document string) int64 {
	t.Helper()
	if r := into.do("POST", "/_test/import", "", "", document); r.status != 204 {
		t.Fatalf("import: %d %s", r.status, r.raw)
	}
	return num(into.get("/summary", "ops").body["accepted"])
}

// While the state stands still, exports answer with one document; whatever
// changes it shows in the next one.
func TestExportFollowsTheState(t *testing.T) {
	s := newService(t)
	s.reset(world)
	empty := s.export()
	if again := s.export(); again != empty {
		t.Fatal("two exports of one state differ")
	}
	seen := map[string]bool{empty: true}
	changed := func(by string) {
		t.Helper()
		document := s.export()
		if seen[document] {
			t.Fatalf("the export does not show %s", by)
		}
		seen[document] = true
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if r := s.get("/_test/export", ""); r.raw != document {
					t.Errorf("after %s exports in flight together differ", by)
				}
			}()
		}
		wg.Wait()
	}
	s.placed(10)
	changed("an order")
	s.post("/ticks", "ops", `{"at":70}`)
	changed("a tick")
	// A refusal is remembered under its key, so it is part of the state.
	expect(t, s.post("/ticks", "ops", `{"at":1}`), 409, "stale_time")
	changed("a refusal")
	s.reset(world)
	if got := accepted(t, newService(t), s.export()); got != 0 {
		t.Fatal("the export shows the day before the reset", got)
	}
}

// An export asked for after a response shows what that response reported, even
// while other writes and exports are in flight.
func TestExportsDuringWritesAreCurrent(t *testing.T) {
	s := newService(t)
	s.reset(world)
	var wg sync.WaitGroup
	for range 4 {
		scratch := newService(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 15 {
				before := num(s.get("/summary", "ops").body["accepted"])
				r := s.get("/_test/export", "")
				if r.status != 200 {
					t.Error(r.status, r.raw)
					return
				}
				in := scratch.do("POST", "/_test/import", "", "", r.raw)
				after := num(s.get("/summary", "ops").body["accepted"])
				if got := num(scratch.get("/summary", "ops").body["accepted"]); in.status != 204 || got < before || got > after {
					t.Errorf("import %d: the export holds %d orders, between %d and %d expected", in.status, got, before, after)
					return
				}
			}
		}()
	}
	for range 60 {
		s.post("/orders", "tu1", order(0))
	}
	wg.Wait()
}
