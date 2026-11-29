package engine

import (
	"encoding/json"
	"net/http"
)

// Error is a refusal of a request, rendered as the service's error document.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Invalid builds a 422 validation_failed error.
func Invalid(message string) *Error {
	return &Error{http.StatusUnprocessableEntity, "validation_failed", message}
}

// NotFound builds a 404 not_found error.
func NotFound(message string) *Error {
	return &Error{http.StatusNotFound, "not_found", message}
}

func conflict(code, message string) *Error {
	return &Error{http.StatusConflict, code, message}
}

var (
	errUnauthenticated = &Error{http.StatusUnauthorized, "unauthenticated", "missing or unknown bearer token"}
	errForbidden       = &Error{http.StatusForbidden, "forbidden", "this caller may not make this call"}
	errKeyReuse        = conflict("idempotency_key_reuse", "the idempotency key was used for a different request")
	errStaleTime       = conflict("stale_time", "at is lower than the highest accepted time")
	errNoCapacity      = conflict("no_capacity", "no courier can take this order")
	errWrongOrder      = conflict("wrong_order", "this is not the courier's current order")
	errWrongState      = conflict("wrong_state", "the courier is not in the state this event needs")
	errNotReady        = conflict("not_ready", "the order is not ready yet")
	errTooLate         = conflict("too_late", "only an order that is placed can be cancelled")
)

// Response is a finished HTTP response. A nil body means no content.
type Response struct {
	Status int
	Body   []byte
}

// ErrorResponse renders an error.
func ErrorResponse(e *Error) Response {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	return jsonResponse(e.Status, struct {
		Error detail `json:"error"`
	}{detail{e.Code, e.Message}})
}

func jsonResponse(status int, v any) Response {
	body, err := json.Marshal(v)
	if err != nil {
		// Every value rendered here is a plain struct of strings and integers.
		panic("encode response: " + err.Error())
	}
	return Response{Status: status, Body: body}
}
