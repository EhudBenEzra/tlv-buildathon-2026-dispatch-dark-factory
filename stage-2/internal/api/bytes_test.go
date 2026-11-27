package api_test

// What a client sends byte for byte must come back unchanged from the journal and
// from an export: otherwise a restart forgets or confuses requests, or the state
// can no longer be loaded at all.

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// importFrom moves the state of s into a fresh service.
func (s *service) importFrom() *service {
	s.t.Helper()
	exported := s.get("/_test/export", "")
	expect(s.t, exported, 200, "")
	target := newService(s.t)
	if r := target.do("POST", "/_test/import", "", "", exported.raw); r.status != 204 {
		s.t.Fatalf("import of the service's own export: %d %s", r.status, r.raw)
	}
	return target
}

// A header value need not be UTF-8: a client may well send Latin-1 text.
func TestKeysOfAnyBytesSurviveRestartAndImport(t *testing.T) {
	s := newService(t)
	s.reset(world)

	type sent struct {
		path, token, key, body string
		first                  reply
	}
	var all []sent
	send := func(path, token, key, body string) {
		t.Helper()
		all = append(all, sent{path, token, key, body, s.do("POST", path, token, key, body)})
	}
	// Keys that differ only in bytes which are not UTF-8, next to the valid text
	// that a lossy encoding would turn them into.
	nextDoor := `{"restaurant_id":"r1","dropoff":{"x":10,"y":12},"price":8400,"at":10}`
	for _, key := range []string{
		"caf\xe9-1", "k\xff", "k\xfe", "k�", "k?", "a\xc3", "aé",
		strings.Repeat("\xff", 200), strings.Repeat("é", 200),
	} {
		send("/orders", "tu1", key, nextDoor)
		if last := all[len(all)-1].first; last.status != 201 {
			t.Fatalf("key %q: %d %s", key, last.status, last.raw)
		}
	}
	for b := 0x80; b <= 0xff; b++ {
		send("/ticks", "ops", "byte-"+string([]byte{byte(b)}), `{"at":20}`)
		expect(t, all[len(all)-1].first, 200, "")
	}
	// Refusals are remembered under such keys too.
	send("/couriers/c1/reports", "tc1", "r\x80", `{"event":"delivered","order_id":"none","at":20}`)
	expect(t, all[len(all)-1].first, 409, "wrong_order")

	orders := map[string]bool{}
	for _, a := range all {
		if a.path == "/orders" {
			orders[a.first.raw] = true
		}
	}
	if len(orders) != 9 {
		t.Fatalf("%d distinct orders for 9 distinct keys", len(orders))
	}

	check := func(s *service, when string) {
		t.Helper()
		before := s.snapshotReads()
		for _, a := range all {
			r := s.do("POST", a.path, a.token, a.key, a.body)
			if r.status != a.first.status || r.raw != a.first.raw {
				t.Fatalf("%s: repeat of key %q: %d %s, first %d %s", when, a.key, r.status, r.raw, a.first.status, a.first.raw)
			}
		}
		expect(t, s.do("POST", "/orders", "tu1", "k\xff", order(30)), 409, "idempotency_key_reuse")
		if after := s.snapshotReads(); after != before {
			t.Fatalf("%s: repeats changed the state", when)
		}
		if r := s.get("/summary", "ops"); num(r.body["accepted"]) != 9 {
			t.Fatalf("%s: %s", when, r.raw)
		}
	}
	check(s, "at once")
	s.restart()
	check(s, "after a restart")
	target := s.importFrom()
	check(target, "after an import")
	target.restart()
	check(target, "after an import and a restart")

	// The limit is 200 characters, whatever their bytes.
	expect(t, s.do("POST", "/ticks", "ops", strings.Repeat("\xfd", 201), `{"at":40}`), 422, "validation_failed")
}

// Ids and tokens are any non-empty strings. Unusual ones are stored exactly, and
// ids end up in the paths remembered with idempotent responses.
func TestUnusualIdsAndTokensSurviveRestartAndImport(t *testing.T) {
	s := newService(t)
	const courier = "שליח/1 ?#% \u2028<&>\U0001F600"
	const token = "töken-א\U0001F511"
	// The bodies spell the characters beyond the first plane as surrogate pairs.
	smile, key := escaped(0xd83d, 0xde00), escaped(0xd83d, 0xdd11)
	restaurant := escaped(0x0000) + smile
	s.reset(`{"restaurants":[{"restaurant_id":"` + restaurant + `","location":{"x":1,"y":1},"prep_seconds":0}],
	 "couriers":[{"courier_id":"שליח/1 ?#% ` + escaped(0x2028) + `<&>` + smile + `","location":{"x":1,"y":1},"token":"töken-א` + key + `"}],
	 "customers":[{"customer_id":"` + escaped(0x0007, 0xfffd) + `","token":"tu"}],"ops_token":"o\\ud800"}`)
	order := `{"restaurant_id":"` + restaurant + `","dropoff":{"x":2,"y":2},"price":5000,"at":0}`
	placed := s.do("POST", "/orders", "tu", "o", order)
	expect(t, placed, 201, "")
	id := placed.body["order"].(map[string]any)["order_id"].(string)
	path := "/couriers/" + url.PathEscape(courier)
	body := fmt.Sprintf(`{"event":"picked_up","order_id":%q,"at":5}`, id)
	first := s.do("POST", path+"/reports", token, "p\xff", body)
	expect(t, first, 200, "")
	seen := s.get(path, token)
	expect(t, seen, 200, "")
	if seen.body["courier_id"] != courier {
		t.Fatalf("courier id altered: %q", seen.body["courier_id"])
	}

	check := func(s *service, when string) {
		t.Helper()
		if r := s.get(path, token); r.raw != seen.raw {
			t.Fatalf("%s: %d %s", when, r.status, r.raw)
		}
		if r := s.do("POST", path+"/reports", token, "p\xff", body); r.status != 200 || r.raw != first.raw {
			t.Fatalf("%s: %d %s", when, r.status, r.raw)
		}
		if r := s.do("POST", "/orders", "tu", "o", order); r.raw != placed.raw {
			t.Fatalf("%s: %d %s", when, r.status, r.raw)
		}
		expect(t, s.get("/summary", `o\ud800`), 200, "")
	}
	s.restart()
	check(s, "after a restart")
	target := s.importFrom()
	check(target, "after an import")
	target.restart()
	check(target, "after an import and a restart")
}

// A string holding half a surrogate pair is not text. Accepting it would store
// something else than was sent and make different values equal.
func TestUnpairedSurrogatesAreMalformed(t *testing.T) {
	s := newService(t)
	s.reset(world)
	for _, bad := range []string{
		strings.Replace(world, `"token":"tu1"`, `"token":"t\ud800"`, 1),
		strings.Replace(world, `"customer_id":"u2"`, `"customer_id":"\udc00"`, 1),
		strings.Replace(world, `"ops_token":"ops"`, `"ops_token":"\ud800\ud800"`, 1),
	} {
		expect(t, s.do("POST", "/_test/reset", "", "", bad), 422, "validation_failed")
	}
	report := func(id string) reply {
		return s.post("/couriers/c1/reports", "tc1", `{"event":"delivered","order_id":"`+id+`","at":1}`)
	}
	for _, id := range []string{
		escaped(0xd800), escaped(0xdc00), escaped(0xdc00, 0xd800), escaped(0xd800) + "x",
		escaped(0xd800, 0x0041), escaped(0xd800) + `\n`, "x" + escaped(0xdbff), "\xff",
	} {
		expect(t, report(id), 422, "validation_failed")
	}
	// Proper pairs, in either case of the digits, and a backslash followed by the
	// letters of an escape.
	for _, id := range []string{
		escaped(0xd83d, 0xde00), `\` + "uD83D" + `\` + "uDE00x",
		`\\` + "ud800", `\\` + escaped(0xd83d, 0xde00), escaped(0x0041),
	} {
		// The point of these cases is what the body spells with escapes.
		if !strings.Contains(id, `\`) {
			t.Fatalf("case %q holds no escape", id)
		}
		expect(t, report(id), 409, "wrong_order")
	}
}

// escaped spells UTF-16 code units as JSON escapes. The source builds them so that
// no tool can fold them into the characters they stand for.
func escaped(units ...uint16) string {
	var b strings.Builder
	for _, u := range units {
		fmt.Fprintf(&b, "%cu%04x", '\\', u)
	}
	return b.String()
}
