// Package api maps HTTP onto the engine: routing, headers, and the syntactic
// validation of bodies. Which check wins is decided by the engine.
package api

import (
	"io"
	"log"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"

	"dispatch/internal/console"
	"dispatch/internal/engine"
)

// Body size limits.
const (
	maxBody       = 64 << 10
	maxResetBody  = 64 << 20
	maxImportBody = 512 << 20
)

// Server is the HTTP handler of the service.
type Server struct{ engine *engine.Engine }

// New builds the handler.
func New(e *engine.Engine) *Server { return &Server{engine: e} }

// isRead reports whether a request only reads.
func isRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// ServeHTTP routes a request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("api: panic serving %s %s: %v\n%s", r.Method, r.URL.Path, p, debug.Stack())
			write(w, engine.ErrorResponse(&engine.Error{
				Status: http.StatusInternalServerError, Code: "internal_error", Message: "unexpected failure",
			}))
		}
	}()
	if isRead(r) && console.Serve(w, r.URL.Path) {
		return
	}
	write(w, s.route(w, r))
}

func write(w http.ResponseWriter, resp engine.Response) {
	if resp.Body == nil {
		w.WriteHeader(resp.Status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	// A failed write means the client went away; there is nobody to tell.
	_, _ = w.Write(resp.Body)
}

func notFound() engine.Response {
	return engine.ErrorResponse(engine.NotFound("no such resource"))
}

// segments splits the path into its decoded parts. An id containing a slash can
// be addressed as %2F.
func segments(u *url.URL) ([]string, bool) {
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	for i, p := range parts {
		decoded, err := url.PathUnescape(p)
		if err != nil || decoded == "" {
			return nil, false
		}
		parts[i] = decoded
	}
	return parts, true
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) engine.Response {
	parts, ok := segments(r.URL)
	if !ok {
		return notFound()
	}
	get := isRead(r)
	post := r.Method == http.MethodPost

	switch {
	case len(parts) == 1 && parts[0] == "health" && get:
		return engine.Response{Status: http.StatusOK, Body: []byte(`{"status":"ok"}`)}

	case len(parts) == 2 && parts[0] == "_test":
		switch {
		case parts[1] == "reset" && post:
			return s.reset(w, r)
		case parts[1] == "export" && get:
			return s.engine.Export()
		case parts[1] == "import" && post:
			return s.importState(w, r)
		}

	case len(parts) == 1 && parts[0] == "orders" && post:
		data, tooBig := readBody(w, r, maxBody)
		body, fail := parsePlaceOrder(data)
		return s.engine.PlaceOrder(call(r), body, first(tooBig, fail))

	case len(parts) == 1 && parts[0] == "orders" && get:
		q, bad := query(r)
		return s.engine.ListOrders(token(r), q, bad)

	case len(parts) == 3 && parts[0] == "orders" && parts[2] == "cancel" && post:
		data, tooBig := readBody(w, r, maxBody)
		body, fail := parseCancel(data)
		return s.engine.Cancel(call(r), parts[1], body, first(tooBig, fail))

	case len(parts) == 2 && parts[0] == "orders" && get:
		q, bad := query(r)
		return s.engine.GetOrder(token(r), parts[1], q, bad)

	case len(parts) == 1 && parts[0] == "couriers" && get:
		return s.engine.ListCouriers(token(r))

	case len(parts) == 2 && parts[0] == "couriers" && get:
		return s.engine.GetCourier(token(r), parts[1])

	case len(parts) == 3 && parts[0] == "couriers" && parts[2] == "reports" && post:
		data, tooBig := readBody(w, r, maxBody)
		body, fail := parseReport(data)
		return s.engine.Report(call(r), parts[1], body, first(tooBig, fail))

	case len(parts) == 1 && parts[0] == "ticks" && post:
		data, tooBig := readBody(w, r, maxBody)
		body, fail := parseTick(data)
		return s.engine.Tick(call(r), body, first(tooBig, fail))

	case len(parts) == 1 && parts[0] == "ledger" && get:
		q, bad := query(r)
		return s.engine.Ledger(token(r), q, bad)

	case len(parts) == 1 && parts[0] == "summary" && get:
		q, bad := query(r)
		return s.engine.Summary(token(r), q, bad)
	}
	return notFound()
}

func (s *Server) reset(w http.ResponseWriter, r *http.Request) engine.Response {
	data, tooBig := readBody(w, r, maxResetBody)
	body, fail := parseReset(data)
	if fail = first(tooBig, fail); fail != nil {
		return engine.ErrorResponse(fail)
	}
	return s.engine.Reset(body)
}

func (s *Server) importState(w http.ResponseWriter, r *http.Request) engine.Response {
	data, fail := readBody(w, r, maxImportBody)
	if fail != nil {
		return engine.ErrorResponse(fail)
	}
	v, err := parseJSON(data)
	if err != nil {
		return engine.ErrorResponse(engine.Invalid("malformed body: " + err.Error()))
	}
	fields, ok := v.(map[string]any)
	if !ok {
		return engine.ErrorResponse(engine.Invalid("body must be an object"))
	}
	return s.engine.Import(fields)
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *engine.Error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return nil, engine.Invalid("the body could not be read or is too large")
	}
	return data, nil
}

func first(a, b *engine.Error) *engine.Error {
	if a != nil {
		return a
	}
	return b
}

func token(r *http.Request) string {
	scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}

func call(r *http.Request) engine.Call {
	return engine.Call{Token: token(r), Path: r.URL.Path, Keys: r.Header.Values("Idempotency-Key")}
}

func query(r *http.Request) (url.Values, *engine.Error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, engine.Invalid("malformed query string")
	}
	return q, nil
}
