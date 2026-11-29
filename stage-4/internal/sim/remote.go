package sim

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dispatch/internal/engine"
)

// Exchange is a request with an idempotency key and the response it got.
type Exchange struct {
	Path   string `json:"path"`
	Token  string `json:"token"`
	Key    []byte `json:"key"`
	Body   string `json:"body"`
	Status int    `json:"status"`
	Reply  string `json:"reply"`
}

// Remote is a running service of any stage reached over HTTP. It notes every
// request that carries an idempotency key in Log. A request that cannot be made
// at all is answered with status 0 and the reason.
type Remote struct {
	Base  string
	Stage int
	Log   *[]Exchange

	client http.Client
}

// NewRemote reaches the service of the given stage at base.
func NewRemote(base string, stage int, log *[]Exchange) *Remote {
	return &Remote{Base: base, Stage: stage, Log: log, client: http.Client{Timeout: 30 * time.Second}}
}

// Send makes one request.
func (r *Remote) Send(method, path, token string, key []byte, body string) engine.Response {
	req, err := http.NewRequest(method, r.Base+path, strings.NewReader(body))
	if err != nil {
		return engine.Response{Body: []byte(err.Error())}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != nil {
		req.Header.Set("Idempotency-Key", string(key))
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return engine.Response{Body: []byte(err.Error())}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return engine.Response{Body: []byte(err.Error())}
	}
	return engine.Response{Status: resp.StatusCode, Body: data}
}

func encode(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err) // only plain request bodies are encoded
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// post sends a state-changing request and notes it.
func (r *Remote) post(call engine.Call, body any) engine.Response {
	key := []byte(call.Keys[0])
	// Some keys are not text: a key is a string of bytes.
	if n, err := strconv.Atoi(strings.TrimPrefix(call.Keys[0], "k")); err == nil && n%17 == 0 {
		key = append(key, 0xff, 0xe9)
	}
	text := encode(body)
	resp := r.Send("POST", call.Path, call.Token, key, text)
	if r.Log != nil {
		*r.Log = append(*r.Log, Exchange{call.Path, call.Token, key, text, resp.Status, string(resp.Body)})
	}
	return resp
}

// Reset implements Service, leaving out what the stage does not know.
func (r *Remote) Reset(body engine.ResetBody) engine.Response {
	var couriers []map[string]any
	for _, seed := range body.Couriers {
		c := map[string]any{"courier_id": seed.ID, "location": seed.Location, "token": seed.Token}
		if r.Stage >= 2 && seed.Capacity > 0 {
			c["capacity"] = seed.Capacity
		}
		if r.Stage >= 3 && seed.Shift != nil {
			c["shift"] = seed.Shift
		}
		couriers = append(couriers, c)
	}
	reset := map[string]any{"restaurants": body.Restaurants, "couriers": couriers,
		"customers": body.Customers, "ops_token": body.OpsToken}
	if r.Stage >= 3 && body.Traffic != nil {
		reset["traffic"] = body.Traffic
	}
	return r.Send("POST", "/_test/reset", "", nil, encode(reset))
}

// PlaceOrder implements Service.
func (r *Remote) PlaceOrder(c engine.Call, b engine.PlaceOrderBody, _ *engine.Error) engine.Response {
	return r.post(c, b)
}

// Cancel implements Service.
func (r *Remote) Cancel(c engine.Call, _ string, b engine.CancelBody, _ *engine.Error) engine.Response {
	return r.post(c, b)
}

// Report implements Service.
func (r *Remote) Report(c engine.Call, _ string, b engine.ReportBody, _ *engine.Error) engine.Response {
	if b.Event == engine.EventOffline {
		return r.post(c, map[string]any{"event": b.Event, "at": b.At})
	}
	return r.post(c, b)
}

// Tick implements Service.
func (r *Remote) Tick(c engine.Call, b engine.TickBody, _ *engine.Error) engine.Response {
	return r.post(c, b)
}

func (r *Remote) read(path, token string, q url.Values) engine.Response {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return r.Send("GET", path, token, nil, "")
}

// Summary implements Service.
func (r *Remote) Summary(token string, q url.Values, _ *engine.Error) engine.Response {
	return r.read("/summary", token, q)
}

// GetOrder implements Service.
func (r *Remote) GetOrder(token, id string, q url.Values, _ *engine.Error) engine.Response {
	return r.read("/orders/"+url.PathEscape(id), token, q)
}

// ListOrders implements Service.
func (r *Remote) ListOrders(token string, q url.Values, _ *engine.Error) engine.Response {
	return r.read("/orders", token, q)
}

// Ledger implements Service.
func (r *Remote) Ledger(token string, q url.Values, _ *engine.Error) engine.Response {
	return r.read("/ledger", token, q)
}
