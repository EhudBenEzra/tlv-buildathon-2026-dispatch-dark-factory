package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"dispatch/internal/api"
	"dispatch/internal/engine"
	"dispatch/internal/planner"
)

type service struct {
	t      *testing.T
	dir    string
	engine *engine.Engine
	server *httptest.Server
	keys   int
	mu     sync.Mutex
}

type reply struct {
	status int
	raw    string
	body   map[string]any
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{t: t, dir: t.TempDir()}
	s.start()
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *service) start() {
	e, err := engine.Open(s.dir, planner.New(planner.Default()))
	if err != nil {
		s.t.Fatalf("open: %v", err)
	}
	s.engine = e
	s.server = httptest.NewServer(api.New(e))
}

func (s *service) stop() {
	s.server.Close()
	if err := s.engine.Close(); err != nil {
		s.t.Errorf("close: %v", err)
	}
}

func (s *service) restart() {
	s.stop()
	s.start()
}

func (s *service) do(method, path, token, key, body string) reply {
	s.t.Helper()
	req, err := http.NewRequest(method, s.server.URL+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := s.server.Client().Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	r := reply{status: resp.StatusCode, raw: string(data)}
	if len(data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&r.body); err != nil {
			s.t.Fatalf("%s %s: response is not a JSON object: %q", method, path, data)
		}
	}
	return r
}

func (s *service) key() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys++
	return "key-" + strconv.Itoa(s.keys)
}

func (s *service) post(path, token, body string) reply {
	s.t.Helper()
	return s.do("POST", path, token, s.key(), body)
}

func (s *service) get(path, token string) reply {
	s.t.Helper()
	return s.do("GET", path, token, "", "")
}

const world = `{
 "restaurants":[{"restaurant_id":"r1","location":{"x":10,"y":12},"prep_seconds":600},
                {"restaurant_id":"r2","location":{"x":200,"y":200},"prep_seconds":0}],
 "couriers":[{"courier_id":"c2","location":{"x":10,"y":14},"token":"tc2"},
             {"courier_id":"c1","location":{"x":10,"y":10},"token":"tc1"}],
 "customers":[{"customer_id":"u1","token":"tu1"},{"customer_id":"u2","token":"tu2"}],
 "ops_token":"ops"}`

func (s *service) reset(body string) {
	s.t.Helper()
	if r := s.do("POST", "/_test/reset", "", "", body); r.status != 204 || r.raw != "" {
		s.t.Fatalf("reset: %d %s", r.status, r.raw)
	}
}

func expect(t *testing.T, r reply, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d: %s", r.status, status, r.raw)
	}
	if code == "" {
		return
	}
	detail, _ := r.body["error"].(map[string]any)
	if detail == nil || detail["code"] != code || detail["message"] == "" {
		t.Fatalf("error %s, want code %s", r.raw, code)
	}
}

func num(v any) int64 {
	n, _ := v.(json.Number).Int64()
	return n
}

func order(at int64) string {
	return fmt.Sprintf(`{"restaurant_id":"r1","dropoff":{"x":30,"y":18},"price":8400,"at":%d}`, at)
}

// placed places an order and returns the order and the dispatches.
func (s *service) placed(at int64) (map[string]any, []any) {
	s.t.Helper()
	r := s.post("/orders", "tu1", order(at))
	expect(s.t, r, 201, "")
	return r.body["order"].(map[string]any), r.body["dispatches"].([]any)
}

func TestHealthAndUnknownRoutes(t *testing.T) {
	s := newService(t)
	expect(t, s.get("/health", ""), 200, "")
	expect(t, s.get("/nothing", ""), 404, "not_found")
	expect(t, s.get("/orders/", "ops"), 404, "not_found")
	// Before any reset no token is known.
	expect(t, s.get("/summary", "ops"), 401, "unauthenticated")
}

func TestOrderObjectAndTimes(t *testing.T) {
	s := newService(t)
	s.reset(world)
	o, dispatches := s.placed(3605)
	if num(o["ready_at"]) != 4205 || num(o["promised_by"]) != 4205+20*26+900 || num(o["placed_at"]) != 3605 {
		t.Fatalf("times: %v", o)
	}
	if len(dispatches) != 1 || o["status"] != "dispatched" || num(o["dispatched_at"]) != 3605 {
		t.Fatalf("dispatch: %v %v", o, dispatches)
	}
	for _, f := range []string{"order_id", "customer_id", "restaurant_id", "dropoff", "price", "status", "placed_at",
		"ready_at", "promised_by", "courier_id", "dispatched_at", "picked_up_at", "delivered_at",
		"scheduled_for", "eta", "cancelled_at", "second_restaurant_id", "second_ready_at", "second_picked_up_at"} {
		if _, ok := o[f]; !ok {
			t.Errorf("order lacks %s", f)
		}
	}
	if len(o) != 19 || o["picked_up_at"] != nil || o["delivered_at"] != nil || o["scheduled_for"] != nil {
		t.Errorf("unexpected order fields: %v", o)
	}
}

func TestCheckOrder(t *testing.T) {
	s := newService(t)
	s.reset(world)
	s.placed(1000)
	if r := s.do("POST", "/orders", "tu1", "k", order(1001)); r.status != 201 {
		t.Fatal(r.raw)
	}
	bad := `{"nonsense":1}`
	// token before everything
	expect(t, s.do("POST", "/orders", "", "", bad), 401, "unauthenticated")
	expect(t, s.do("POST", "/orders", "nobody", "", bad), 401, "unauthenticated")
	expect(t, s.get("/orders/zzz", ""), 401, "unauthenticated")
	// caller before ids and body
	expect(t, s.do("POST", "/orders", "ops", "", bad), 403, "forbidden")
	expect(t, s.do("POST", "/couriers/zzz/reports", "tc1", "", bad), 403, "forbidden")
	expect(t, s.do("POST", "/couriers/c2/reports", "tc1", "", bad), 403, "forbidden")
	expect(t, s.do("POST", "/couriers/c1/reports", "ops", "", bad), 403, "forbidden")
	expect(t, s.do("POST", "/ticks", "tu1", "", bad), 403, "forbidden")
	expect(t, s.get("/couriers/zzz", "tc1"), 403, "forbidden")
	expect(t, s.get("/couriers/c1", "tu1"), 403, "forbidden")
	expect(t, s.get("/orders", "tu1"), 403, "forbidden")
	expect(t, s.get("/orders/o000000001", "tc1"), 403, "forbidden")
	expect(t, s.get("/summary", "tu1"), 403, "forbidden")
	expect(t, s.get("/ledger", "tc1"), 403, "forbidden")
	// ids in the path before the query
	expect(t, s.get("/couriers/zzz", "ops"), 404, "not_found")
	expect(t, s.get("/orders/zzz", "ops"), 404, "not_found")
	// body before repeated key before stale time
	expect(t, s.do("POST", "/orders", "tu1", "k", bad), 422, "validation_failed")
	expect(t, s.do("POST", "/orders", "tu1", "k", order(1002)), 409, "idempotency_key_reuse")
	expect(t, s.do("POST", "/orders", "tu1", "k", order(0)), 409, "idempotency_key_reuse")
	expect(t, s.do("POST", "/orders", "tu1", "fresh", order(0)), 409, "stale_time")
	// stale time before state
	// A courier that has reported nothing yet may send an old report, which the
	// state then refuses; a pickup before the order's dispatch is stale.
	expect(t, s.do("POST", "/couriers/c1/reports", "tc1", "s1", `{"event":"delivered","order_id":"zzz","at":0}`), 409, "wrong_order")
	expect(t, s.do("POST", "/couriers/c1/reports", "tc1", "s2", `{"event":"picked_up","order_id":"o000000001","at":999}`), 409, "stale_time")
	// at equal to the highest accepted time is accepted
	expect(t, s.post("/ticks", "ops", `{"at":1001}`), 200, "")
}

func TestOtherCustomersOrderIsHidden(t *testing.T) {
	s := newService(t)
	s.reset(world)
	o, _ := s.placed(10)
	id := o["order_id"].(string)
	expect(t, s.get("/orders/"+id, "tu1"), 200, "")
	expect(t, s.get("/orders/"+id, "ops"), 200, "")
	expect(t, s.get("/orders/"+id, "tu2"), 404, "not_found")
}

func TestBodyValidation(t *testing.T) {
	s := newService(t)
	s.reset(world)
	orders := []string{
		``, `{`, `[]`, `null`, `"x"`, order(1) + `x`, order(1) + order(1),
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1,"extra":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1,"z":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":400,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":-1,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1.5,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":[1,1],"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":999,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":100001,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":"8400","at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400.0,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":-1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1.5}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1e30}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":99999999999999999999}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":null}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":true}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1,"at":2}`,
		`{"Restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r9","dropoff":{"x":1,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":1,"dropoff":{"x":1,"y":1},"price":8400,"at":1}`,
		`{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":1,"pad":"` + strings.Repeat("x", 70000) + `"}`,
	}
	for _, body := range orders {
		expect(t, s.post("/orders", "tu1", body), 422, "validation_failed")
	}
	for _, body := range []string{`{}`, `{"at":"1"}`, `{"at":1,"x":1}`} {
		expect(t, s.post("/ticks", "ops", body), 422, "validation_failed")
	}
	for _, body := range []string{
		`{"event":"arrived","order_id":"o","at":1}`, `{"event":"delivered","at":1}`,
		`{"event":"delivered","order_id":7,"at":1}`, `{"event":"delivered","order_id":"o","at":1,"x":1}`,
	} {
		expect(t, s.post("/couriers/c1/reports", "tc1", body), 422, "validation_failed")
	}
	// Idempotency keys.
	expect(t, s.do("POST", "/orders", "tu1", "", order(1)), 422, "validation_failed")
	expect(t, s.do("POST", "/ticks", "ops", strings.Repeat("k", 201), `{"at":1}`), 422, "validation_failed")
	expect(t, s.do("POST", "/ticks", "ops", strings.Repeat("k", 200), `{"at":1}`), 200, "")
	// Nothing above created an order.
	r := s.get("/summary", "ops")
	if num(r.body["accepted"]) != 0 {
		t.Fatal(r.raw)
	}
}

func TestInvalidResetChangesNothing(t *testing.T) {
	s := newService(t)
	s.reset(world)
	s.placed(10)
	before := s.get("/orders", "ops").raw
	bad := []string{
		`{}`,
		strings.Replace(world, `"ops_token":"ops"`, `"ops_token":"tu1"`, 1),
		strings.Replace(world, `"ops_token":"ops"`, `"ops_token":""`, 1),
		strings.Replace(world, `"customer_id":"u2"`, `"customer_id":"u1"`, 1),
		strings.Replace(world, `"courier_id":"c2"`, `"courier_id":""`, 1),
		strings.Replace(world, `"restaurant_id":"r2"`, `"restaurant_id":"r1"`, 1),
		strings.Replace(world, `"token":"tc2"`, `"token":"tc1"`, 1),
		strings.Replace(world, `"prep_seconds":600`, `"prep_seconds":-1`, 1),
		strings.Replace(world, `"x":200`, `"x":400`, 1),
		strings.Replace(world, `"token":"tu1"`, `"token":"tu1","name":"a"`, 1),
		strings.Replace(world, `"ops_token":"ops"`, `"ops_token":"ops","orders":[]`, 1),
		`{"restaurants":null,"couriers":[],"customers":[],"ops_token":"o"}`,
	}
	for _, body := range bad {
		expect(t, s.do("POST", "/_test/reset", "", "", body), 422, "validation_failed")
	}
	if after := s.get("/orders", "ops").raw; after != before {
		t.Fatalf("state changed: %s != %s", after, before)
	}
	s.reset(`{"restaurants":[],"couriers":[],"customers":[],"ops_token":"o2"}`)
	expect(t, s.get("/orders", "ops"), 401, "unauthenticated")
	r := s.get("/summary", "o2")
	if num(r.body["at"]) != 0 || num(r.body["accepted"]) != 0 {
		t.Fatal(r.raw)
	}
}

func TestLifecycleReportsAndMoney(t *testing.T) {
	s := newService(t)
	s.reset(world)
	o, dispatches := s.placed(100)
	id := o["order_id"].(string)
	d := dispatches[0].(map[string]any)
	courier := d["courier_id"].(string)
	token := "t" + courier
	other := map[string]string{"c1": "c2", "c2": "c1"}[courier]
	report := func(who, tok, event, orderID string, at int64) reply {
		return s.post("/couriers/"+who+"/reports", tok,
			fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, orderID, at))
	}
	ready := num(o["ready_at"])

	expect(t, report(other, "t"+other, "picked_up", id, 200), 409, "wrong_order")
	expect(t, report(courier, token, "picked_up", "unknown", 200), 409, "wrong_order")
	expect(t, report(courier, token, "picked_up", "", 200), 409, "wrong_order")
	expect(t, report(courier, token, "delivered", id, 200), 409, "wrong_state")
	expect(t, report(courier, token, "picked_up", id, ready-1), 409, "not_ready")
	// Refusals change nothing, not even the highest accepted time.
	if r := s.get("/summary", "ops"); num(r.body["at"]) != 100 {
		t.Fatal(r.raw)
	}
	r := report(courier, token, "picked_up", id, ready)
	expect(t, r, 200, "")
	c := r.body["courier"].(map[string]any)
	if c["status"] != "to_dropoff" || !reflect.DeepEqual(c["location"], map[string]any{"x": json.Number("10"), "y": json.Number("12")}) || c["order_id"] != id {
		t.Fatal(r.raw)
	}
	expect(t, report(courier, token, "picked_up", id, ready), 409, "wrong_state")

	r = report(courier, token, "delivered", id, ready+520)
	expect(t, r, 200, "")
	c = r.body["courier"].(map[string]any)
	if c["status"] != "idle" || c["order_id"] != nil || num(c["delivered_count"]) != 1 ||
		!reflect.DeepEqual(c["location"], map[string]any{"x": json.Number("30"), "y": json.Number("18")}) {
		t.Fatal(r.raw)
	}
	expect(t, report(courier, token, "delivered", id, ready+520), 409, "wrong_order")

	ledger := s.get("/ledger", "ops")
	want := `{"entries":[{"order_id":"` + id + `","courier_id":"` + courier +
		`","restaurant_id":"r1","price":8400,"restaurant":5880,"courier":860,"platform":1660,` +
		`"second_restaurant_id":null,"second_restaurant":0}],"has_more":false}`
	if ledger.raw != want {
		t.Fatalf("ledger %s, want %s", ledger.raw, want)
	}
	sum := s.get("/summary", "ops")
	if num(sum.body["value"]) != 8400 || num(sum.body["delivered"]) != 1 || num(sum.body["restaurant_total"]) != 5880 ||
		num(sum.body["courier_total"]) != 860 || num(sum.body["platform_total"]) != 1660 {
		t.Fatal(sum.raw)
	}
}

func TestCourierFeeIsCapped(t *testing.T) {
	s := newService(t)
	s.reset(`{"restaurants":[{"restaurant_id":"r","location":{"x":0,"y":0},"prep_seconds":0}],
	 "couriers":[{"courier_id":"c","location":{"x":0,"y":0},"token":"tc"}],
	 "customers":[{"customer_id":"u","token":"tu"}],"ops_token":"ops"}`)
	r := s.post("/orders", "tu", `{"restaurant_id":"r","dropoff":{"x":399,"y":399},"price":1001,"at":0}`)
	expect(t, r, 201, "")
	id := r.body["order"].(map[string]any)["order_id"].(string)
	for _, body := range []string{
		`{"event":"picked_up","order_id":"` + id + `","at":0}`,
		`{"event":"delivered","order_id":"` + id + `","at":15960}`,
	} {
		expect(t, s.post("/couriers/c/reports", "tc", body), 200, "")
	}
	l := s.get("/ledger", "ops").body["entries"].([]any)[0].(map[string]any)
	if num(l["restaurant"]) != 700 || num(l["courier"]) != 301 || num(l["platform"]) != 0 {
		t.Fatal(l)
	}
}

func TestValueOfLateAndAbandonedOrders(t *testing.T) {
	for _, tc := range []struct {
		late, value int64
	}{{0, 8400}, {1, 8395}, {900, 4200}, {1799, 4}, {1800, 0}, {1801, -4200}, {99999, -4200}} {
		s := newService(t)
		s.reset(world)
		o, d := s.placed(0)
		id := o["order_id"].(string)
		courier := d[0].(map[string]any)["courier_id"].(string)
		due := num(o["promised_by"])
		for _, body := range []string{
			fmt.Sprintf(`{"event":"picked_up","order_id":%q,"at":%d}`, id, num(o["ready_at"])),
			fmt.Sprintf(`{"event":"delivered","order_id":%q,"at":%d}`, id, due+tc.late),
		} {
			expect(t, s.post("/couriers/"+courier+"/reports", "t"+courier, body), 200, "")
		}
		if r := s.get("/summary", "ops"); num(r.body["value"]) != tc.value {
			t.Errorf("late %d: %s, want value %d", tc.late, r.raw, tc.value)
		}
	}
	s := newService(t)
	s.reset(world)
	o, _ := s.placed(0)
	due := num(o["promised_by"])
	expect(t, s.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, due+1800)), 200, "")
	if r := s.get("/summary", "ops"); num(r.body["value"]) != 0 {
		t.Fatal(r.raw)
	}
	expect(t, s.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, due+1801)), 200, "")
	if r := s.get("/summary", "ops"); num(r.body["value"]) != -4200 {
		t.Fatal(r.raw)
	}
}

func TestRefusalWhenNobodyCanDeliver(t *testing.T) {
	s := newService(t)
	s.reset(`{"restaurants":[{"restaurant_id":"r1","location":{"x":0,"y":0},"prep_seconds":0}],
	 "couriers":[{"courier_id":"c1","location":{"x":399,"y":399},"token":"tc1"}],
	 "customers":[{"customer_id":"u1","token":"tu1"}],"ops_token":"ops"}`)
	body := `{"restaurant_id":"r1","dropoff":{"x":1,"y":1},"price":8400,"at":50}`
	first := s.do("POST", "/orders", "tu1", "k", body)
	expect(t, first, 409, "no_capacity")
	again := s.do("POST", "/orders", "tu1", "k", body)
	if again.status != 409 || again.raw != first.raw {
		t.Fatal(again.raw)
	}
	r := s.get("/summary", "ops")
	if num(r.body["accepted"]) != 0 || num(r.body["at"]) != 0 || num(r.body["value"]) != 0 {
		t.Fatal(r.raw)
	}
}

func TestIdempotency(t *testing.T) {
	s := newService(t)
	s.reset(world)
	body := order(100)
	first := s.do("POST", "/orders", "tu1", "k", body)
	expect(t, first, 201, "")
	expect(t, s.post("/ticks", "ops", `{"at":5000}`), 200, "")
	// Same value, different spelling, long after the time has moved on.
	respelled := "{ \"at\": 100, \"price\": 8400, \"dropoff\": {\"y\": 18, \"x\": 30}, \"restaurant_id\": \"r1\" }"
	for _, b := range []string{body, respelled} {
		if r := s.do("POST", "/orders", "tu1", "k", b); r.status != 201 || r.raw != first.raw {
			t.Fatalf("replay: %d %s", r.status, r.raw)
		}
	}
	// Keys belong to the caller.
	other := s.do("POST", "/orders", "tu2", "k", order(5000))
	expect(t, other, 201, "")
	if r := s.get("/summary", "ops"); num(r.body["accepted"]) != 2 {
		t.Fatal(r.raw)
	}
	// A stale refusal is itself the first response of its key.
	stale := s.do("POST", "/orders", "tu1", "s", order(1))
	expect(t, stale, 409, "stale_time")
	expect(t, s.do("POST", "/orders", "tu1", "s", order(1)), 409, "stale_time")
	expect(t, s.do("POST", "/orders", "tu1", "s", order(6000)), 409, "idempotency_key_reuse")
	// A request rejected before the key check does not use up its key.
	expect(t, s.do("POST", "/orders", "tu1", "v", `{}`), 422, "validation_failed")
	expect(t, s.do("POST", "/orders", "tu1", "v", order(6000)), 201, "")
	// A reset forgets keys.
	s.reset(world)
	expect(t, s.do("POST", "/orders", "tu1", "k", order(7)), 201, "")
}

func TestConcurrentRepeatsActOnce(t *testing.T) {
	s := newService(t)
	s.reset(world)
	var wg sync.WaitGroup
	replies := make([]reply, 50)
	for i := range replies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i] = s.do("POST", "/orders", "tu1", "same", order(10))
		}()
	}
	wg.Wait()
	for _, r := range replies {
		if r.status != 201 || r.raw != replies[0].raw {
			t.Fatalf("differs: %d %s", r.status, r.raw)
		}
	}
	if r := s.get("/summary", "ops"); num(r.body["accepted"]) != 1 {
		t.Fatal(r.raw)
	}
}

func TestOverdueOrdersGoToIdleCouriers(t *testing.T) {
	s := newService(t)
	s.reset(world)
	var ids []string
	for range 8 {
		r := s.post("/orders", "tu1", order(0))
		if r.status == 201 {
			ids = append(ids, r.body["order"].(map[string]any)["order_id"].(string))
		}
	}
	if len(ids) < 3 {
		t.Skip("planner accepted too few orders for the scenario")
	}
	// Both couriers are busy; deliver far past every promise.
	list := s.get("/orders?status=dispatched", "ops").body["orders"].([]any)
	first := list[0].(map[string]any)
	id, courier := first["order_id"].(string), first["courier_id"].(string)
	for _, event := range []string{"picked_up", "delivered"} {
		r := s.post("/couriers/"+courier+"/reports", "t"+courier,
			fmt.Sprintf(`{"event":%q,"order_id":%q,"at":100000}`, event, id))
		expect(t, r, 200, "")
		if event == "delivered" {
			if len(r.body["dispatches"].([]any)) != 1 || r.body["courier"].(map[string]any)["status"] != "to_pickup" {
				t.Fatalf("idle courier left waiting: %s", r.raw)
			}
		}
	}
}

func TestListingAndPaging(t *testing.T) {
	s := newService(t)
	s.reset(world)
	var ids []string
	for i := range 5 {
		// Deliveries next door, so that two couriers can take all five.
		r := s.post("/orders", "tu1",
			fmt.Sprintf(`{"restaurant_id":"r1","dropoff":{"x":10,"y":12},"price":8400,"at":%d}`, i))
		expect(t, r, 201, "")
		ids = append(ids, r.body["order"].(map[string]any)["order_id"].(string))
	}
	listed := func(query string) ([]string, bool) {
		r := s.get("/orders"+query, "ops")
		expect(t, r, 200, "")
		var got []string
		for _, o := range r.body["orders"].([]any) {
			got = append(got, o.(map[string]any)["order_id"].(string))
		}
		return got, r.body["has_more"].(bool)
	}
	if got, more := listed(""); !reflect.DeepEqual(got, ids) || more {
		t.Fatal(got, more)
	}
	if got, more := listed("?limit=2"); !reflect.DeepEqual(got, ids[:2]) || !more {
		t.Fatal(got, more)
	}
	if got, more := listed("?limit=2&after=" + ids[2]); !reflect.DeepEqual(got, ids[3:]) || more {
		t.Fatal(got, more)
	}
	if got, more := listed("?after=" + ids[4]); got != nil || more {
		t.Fatal(got, more)
	}
	// Two couriers carry the first orders; the rest are still placed.
	placed, _ := listed("?status=placed")
	dispatched, _ := listed("?status=dispatched")
	if len(placed)+len(dispatched) != 5 || len(dispatched) == 0 {
		t.Fatal(placed, dispatched)
	}
	if got, more := listed("?status=placed&limit=1&after=" + dispatched[0]); len(got) != 1 || got[0] != placed[0] || more != (len(placed) > 1) {
		t.Fatal(got, more, placed)
	}
	if got, _ := listed("?status=delivered"); got != nil {
		t.Fatal(got)
	}
	for _, q := range []string{"?status=lost", "?status=", "?limit=0", "?limit=201", "?limit=-1", "?limit=a", "?limit=",
		"?limit=1.5", "?after=zzz", "?after=", "?limit=1&limit=2"} {
		expect(t, s.get("/orders"+q, "ops"), 422, "validation_failed")
	}
	expect(t, s.get("/orders?limit=200", "ops"), 200, "")
	for _, q := range []string{"?limit=0", "?after=zzz", "?after=" + ids[0]} {
		expect(t, s.get("/ledger"+q, "ops"), 422, "validation_failed")
	}
	if r := s.get("/ledger", "ops"); r.raw != `{"entries":[],"has_more":false}` {
		t.Fatal(r.raw)
	}
}

// snapshotReads gathers everything the read API shows.
func (s *service) snapshotReads() string {
	var b strings.Builder
	for _, path := range []string{"/orders?limit=200", "/ledger?limit=200", "/summary", "/couriers/c1", "/couriers/c2"} {
		b.WriteString(s.get(path, "ops").raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// progress drives some activity that leaves orders in several states.
func (s *service) progress() (key, body, response string) {
	s.t.Helper()
	s.reset(world)
	body = order(100)
	first := s.do("POST", "/orders", "tu1", "keep", body)
	expect(s.t, first, 201, "")
	for i := range 4 {
		s.post("/orders", "tu2", order(int64(110+i)))
	}
	d := first.body["dispatches"].([]any)[0].(map[string]any)
	courier, id := d["courier_id"].(string), d["order_id"].(string)
	for _, step := range []string{
		fmt.Sprintf(`{"event":"picked_up","order_id":%q,"at":800}`, id),
		fmt.Sprintf(`{"event":"delivered","order_id":%q,"at":1400}`, id),
	} {
		expect(s.t, s.post("/couriers/"+courier+"/reports", "t"+courier, step), 200, "")
	}
	return "keep", body, first.raw
}

func TestStateSurvivesRestart(t *testing.T) {
	s := newService(t)
	key, body, response := s.progress()
	before := s.snapshotReads()
	s.restart()
	if after := s.snapshotReads(); after != before {
		t.Fatalf("after restart:\n%s\nbefore:\n%s", after, before)
	}
	if r := s.do("POST", "/orders", "tu1", key, body); r.status != 201 || r.raw != response {
		t.Fatalf("replay after restart: %d %s", r.status, r.raw)
	}
	expect(t, s.post("/ticks", "ops", `{"at":1399}`), 409, "stale_time")
	expect(t, s.post("/ticks", "ops", `{"at":1500}`), 200, "")
	before = s.snapshotReads()
	s.restart()
	if after := s.snapshotReads(); after != before {
		t.Fatal("second restart differs")
	}
}

func TestExportImport(t *testing.T) {
	s := newService(t)
	key, body, response := s.progress()
	before := s.snapshotReads()
	exported := s.get("/_test/export", "")
	expect(t, exported, 200, "")

	// What the exporting service does next.
	tick := s.do("POST", "/ticks", "ops", "after", `{"at":2500}`).raw
	next := s.do("POST", "/orders", "tu1", "after", order(2501)).raw
	future := s.snapshotReads()

	target := newService(t)
	// A client may re-serialise the document.
	var doc map[string]any
	if err := json.Unmarshal([]byte(exported.raw), &doc); err != nil {
		t.Fatal(err)
	}
	again, err := json.MarshalIndent(doc, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	if r := target.do("POST", "/_test/import", "", "", string(again)); r.status != 204 {
		t.Fatal(r.status, r.raw)
	}
	check := func() {
		t.Helper()
		if got := target.snapshotReads(); got != before {
			t.Fatalf("imported:\n%s\nexported:\n%s", got, before)
		}
	}
	check()
	if r := target.do("POST", "/orders", "tu1", key, body); r.status != 201 || r.raw != response {
		t.Fatal("replay after import", r.raw)
	}
	expect(t, target.do("POST", "/orders", "tu1", key, order(9999)), 409, "idempotency_key_reuse")

	tampered := strings.Replace(exported.raw, `"sha256":"`, `"sha256":"0`, 1)
	flipped := []byte(exported.raw)
	i := strings.Index(exported.raw, `"state":"`) + 40
	flipped[i] = map[bool]byte{true: 'B', false: 'A'}[flipped[i] == 'A']
	for _, bad := range []string{``, `{}`, `[]`, `{"state":"x"}`, tampered, string(flipped),
		strings.Replace(exported.raw, `"version":5`, `"version":6`, 1),
		// The state of this service is not that of an earlier one.
		strings.Replace(exported.raw, `"version":5`, `"version":4`, 1),
		strings.Replace(exported.raw, `"version":5`, `"version":3`, 1),
		strings.Replace(exported.raw, `"version":5`, `"version":2`, 1),
		strings.Replace(exported.raw, `"version":5`, `"version":5,"extra":1`, 1)} {
		expect(t, target.do("POST", "/_test/import", "", "", bad), 422, "validation_failed")
		check()
	}
	if r := target.do("POST", "/ticks", "ops", "after", `{"at":2500}`); r.raw != tick {
		t.Fatalf("imported service decides differently: %s != %s", r.raw, tick)
	}
	if r := target.do("POST", "/orders", "tu1", "after", order(2501)); r.raw != next {
		t.Fatalf("imported service decides differently: %s != %s", r.raw, next)
	}
	if got := target.snapshotReads(); got != future {
		t.Fatal("states diverge after import")
	}
	// The import itself is durable.
	target.restart()
	if got := target.snapshotReads(); got != future {
		t.Fatal("imported state lost by a restart")
	}
}

func TestExportOfEmptyServiceImports(t *testing.T) {
	s := newService(t)
	doc := s.get("/_test/export", "").raw
	s.reset(world)
	if r := s.do("POST", "/_test/import", "", "", doc); r.status != 204 {
		t.Fatal(r.raw)
	}
	expect(t, s.get("/summary", "ops"), 401, "unauthenticated")
}

// TestConcurrentTraffic hammers the service and then checks the rules.
func TestConcurrentTraffic(t *testing.T) {
	s := newService(t)
	s.reset(world)
	var wg sync.WaitGroup
	for w := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				at := int64(i * 400)
				switch w % 5 {
				case 0, 1:
					s.post("/orders", "tu1", order(at))
				case 2:
					s.post("/ticks", "ops", fmt.Sprintf(`{"at":%d}`, at))
				case 3, 4:
					courier := fmt.Sprintf("c%d", 1+w%2)
					r := s.get("/couriers/"+courier, "t"+courier)
					if id, ok := r.body["order_id"].(string); ok {
						event := "picked_up"
						if r.body["status"] == "to_dropoff" {
							event = "delivered"
						}
						s.post("/couriers/"+courier+"/reports", "t"+courier,
							fmt.Sprintf(`{"event":%q,"order_id":%q,"at":%d}`, event, id, at+700))
					}
				}
				s.get("/summary", "ops")
			}
		}()
	}
	wg.Wait()
	orders := s.get("/orders?limit=200", "ops").body["orders"].([]any)
	carrying := map[string]int{}
	delivered := 0
	for _, v := range orders {
		o := v.(map[string]any)
		switch o["status"] {
		case "dispatched", "picked_up":
			carrying[o["courier_id"].(string)]++
		case "delivered":
			delivered++
		}
	}
	for c, n := range carrying {
		if n > 1 {
			t.Fatalf("courier %s carries %d orders", c, n)
		}
	}
	sum := s.get("/summary", "ops")
	if int(num(sum.body["delivered"])) < delivered {
		t.Fatal(sum.raw)
	}
	before := s.snapshotReads()
	s.restart()
	if after := s.snapshotReads(); after != before {
		t.Fatal("restart after concurrent traffic differs")
	}
}
