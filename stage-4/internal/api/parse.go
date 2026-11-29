package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// parseJSON parses exactly one JSON value. Numbers stay as json.Number so that
// integers are never rounded, strings must be Unicode text so that they are
// never altered, and objects with a repeated field are rejected.
func parseJSON(data []byte) (any, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("not valid JSON")
	}
	if unpairedSurrogate(data) {
		return nil, errors.New("a string escapes half of a surrogate pair")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return parseValue(dec)
}

// unpairedSurrogate reports whether valid JSON text escapes one half of a UTF-16
// surrogate pair without the other. Such a string is not Unicode text: the
// decoder would replace the half with U+FFFD, making different strings equal.
func unpairedSurrogate(data []byte) bool {
	// In valid JSON a backslash only starts an escape inside a string, and \u is
	// always followed by four hexadecimal digits and, later, a closing quote.
	escaped := func(at int) rune {
		n, _ := strconv.ParseUint(string(data[at:at+4]), 16, 32)
		return rune(n)
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++ // the escaped character, which may itself be a backslash
		if data[i] != 'u' {
			continue
		}
		first := escaped(i + 1)
		i += 4
		if !utf16.IsSurrogate(first) {
			continue
		}
		if data[i+1] != '\\' || data[i+2] != 'u' || utf16.DecodeRune(first, escaped(i+3)) == utf8.RuneError {
			return true
		}
		i += 6
	}
	return false
}

func parseValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	if delim == '[' {
		list := []any{}
		for dec.More() {
			v, err := parseValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err = dec.Token()
		return list, err
	}
	object := map[string]any{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, ok := key.(string)
		if !ok {
			return nil, errors.New("invalid object")
		}
		if _, dup := object[name]; dup {
			return nil, errors.New("repeated field " + strconv.Quote(name))
		}
		if object[name], err = parseValue(dec); err != nil {
			return nil, err
		}
	}
	_, err = dec.Token()
	return object, err
}

// checker validates a parsed body and remembers the first failure, so that the
// code describing a body reads as a list of its fields.
type checker struct{ err *engine.Error }

func (c *checker) fail(message string) {
	if c.err == nil {
		c.err = engine.Invalid(message)
	}
}

// object requires v to be an object with exactly the named fields.
func (c *checker) object(v any, what string, fields ...string) map[string]any {
	return c.objectWith(v, what, nil, fields...)
}

// objectWith requires v to be an object with the named fields and no others,
// except that it may also have any of the optional ones.
func (c *checker) objectWith(v any, what string, optional []string, fields ...string) map[string]any {
	m, ok := v.(map[string]any)
	if !ok {
		c.fail(what + " must be an object")
		return nil
	}
	for _, f := range fields {
		if _, present := m[f]; !present {
			c.fail("missing field " + f + " in " + what)
		}
	}
	allowed := len(fields)
	for _, f := range optional {
		if _, present := m[f]; present {
			allowed++
		}
	}
	if len(m) > allowed {
		c.fail("unknown field in " + what)
	}
	return m
}

func (c *checker) text(v any, name string) string {
	s, ok := v.(string)
	if !ok {
		c.fail(name + " must be a string")
	}
	return s
}

// integer requires a number written as an integer within [lo, hi].
func (c *checker) integer(v any, name string, lo, hi int64) int64 {
	n, ok := v.(json.Number)
	if ok && !strings.ContainsAny(n.String(), ".eE") {
		if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil && i >= lo && i <= hi {
			return i
		}
	}
	c.fail(name + " must be an integer from " + strconv.FormatInt(lo, 10) + " to " + strconv.FormatInt(hi, 10))
	return 0
}

func (c *checker) list(v any, name string) []any {
	l, ok := v.([]any)
	if !ok {
		c.fail(name + " must be an array")
	}
	return l
}

func (c *checker) location(v any, name string) model.Location {
	m := c.object(v, name, "x", "y")
	return model.Location{
		X: int(c.integer(m["x"], name+".x", 0, model.MapMax)),
		Y: int(c.integer(m["y"], name+".y", 0, model.MapMax)),
	}
}

// decode parses a body and hands its value to read, which checks the fields.
func decode(data []byte, read func(c *checker, v any)) *engine.Error {
	v, err := parseJSON(data)
	if err != nil {
		return engine.Invalid("malformed body: " + err.Error())
	}
	var c checker
	read(&c, v)
	return c.err
}

func parsePlaceOrder(data []byte) (body engine.PlaceOrderBody, fail *engine.Error) {
	fail = decode(data, func(c *checker, v any) {
		m := c.objectWith(v, "body", []string{"scheduled_for", "second_restaurant_id"},
			"restaurant_id", "dropoff", "price", "at")
		body.RestaurantID = c.text(m["restaurant_id"], "restaurant_id")
		body.Dropoff = c.location(m["dropoff"], "dropoff")
		body.Price = c.integer(m["price"], "price", model.MinPrice, model.MaxPrice)
		body.At = c.integer(m["at"], "at", 0, model.MaxTime)
		if v, present := m["scheduled_for"]; present {
			t := c.integer(v, "scheduled_for", 0, model.MaxTime)
			body.ScheduledFor = &t
		}
		if v, present := m["second_restaurant_id"]; present {
			id := c.text(v, "second_restaurant_id")
			body.SecondRestaurantID = &id
		}
	})
	return body, fail
}

// parseReport reads a courier report. Its event decides the fields: an offline
// report names no order, every other one does.
func parseReport(data []byte) (body engine.ReportBody, fail *engine.Error) {
	fail = decode(data, func(c *checker, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			c.fail("body must be an object")
			return
		}
		body.Event = c.text(m["event"], "event")
		switch body.Event {
		case engine.EventOffline:
			c.object(v, "body", "event", "at")
		case engine.EventPickedUp, engine.EventSecondPickedUp, engine.EventDelivered, engine.EventUndo:
			c.object(v, "body", "event", "order_id", "at")
			body.OrderID = c.text(m["order_id"], "order_id")
		default:
			c.fail("event must be picked_up, second_picked_up, delivered, offline or undo")
		}
		body.At = c.integer(m["at"], "at", 0, model.MaxTime)
	})
	return body, fail
}

func parseCancel(data []byte) (body engine.CancelBody, fail *engine.Error) {
	fail = decode(data, func(c *checker, v any) {
		m := c.object(v, "body", "at")
		body.At = c.integer(m["at"], "at", 0, model.MaxTime)
	})
	return body, fail
}

func parseTick(data []byte) (body engine.TickBody, fail *engine.Error) {
	fail = decode(data, func(c *checker, v any) {
		m := c.object(v, "body", "at")
		body.At = c.integer(m["at"], "at", 0, model.MaxTime)
	})
	return body, fail
}

func parseReset(data []byte) (body engine.ResetBody, fail *engine.Error) {
	fail = decode(data, func(c *checker, v any) {
		m := c.objectWith(v, "body", []string{"traffic"}, "restaurants", "couriers", "customers", "ops_token")
		if v, present := m["traffic"]; present {
			// A table that is present but empty is not the same as none.
			body.Traffic = []model.Rate{}
			for _, item := range c.list(v, "traffic") {
				r := c.object(item, "traffic entry", "from", "seconds_per_block")
				body.Traffic = append(body.Traffic, model.Rate{
					From: c.integer(r["from"], "from", 0, model.MaxTime),
					SecondsPerBlock: c.integer(r["seconds_per_block"], "seconds_per_block",
						model.MinSecondsPerBlock, model.MaxSecondsPerBlock),
				})
			}
		}
		for _, item := range c.list(m["restaurants"], "restaurants") {
			r := c.object(item, "restaurant", "restaurant_id", "location", "prep_seconds")
			body.Restaurants = append(body.Restaurants, model.Restaurant{
				ID:          c.text(r["restaurant_id"], "restaurant_id"),
				Location:    c.location(r["location"], "location"),
				PrepSeconds: c.integer(r["prep_seconds"], "prep_seconds", 0, model.MaxTime),
			})
		}
		for _, item := range c.list(m["couriers"], "couriers") {
			r := c.objectWith(item, "courier", []string{"capacity", "shift"}, "courier_id", "location", "token")
			seed := engine.CourierSeed{
				ID:       c.text(r["courier_id"], "courier_id"),
				Location: c.location(r["location"], "location"),
				Token:    c.text(r["token"], "token"),
			}
			if v, present := r["capacity"]; present {
				seed.Capacity = int(c.integer(v, "capacity", model.MinCapacity, model.MaxCapacity))
			}
			if v, present := r["shift"]; present {
				s := c.object(v, "shift", "start", "end")
				seed.Shift = &model.Shift{
					Start: c.integer(s["start"], "shift.start", 0, model.MaxTime),
					End:   c.integer(s["end"], "shift.end", 0, model.MaxTime),
				}
			}
			body.Couriers = append(body.Couriers, seed)
		}
		for _, item := range c.list(m["customers"], "customers") {
			r := c.object(item, "customer", "customer_id", "token")
			body.Customers = append(body.Customers, model.Customer{
				ID:    c.text(r["customer_id"], "customer_id"),
				Token: c.text(r["token"], "token"),
			})
		}
		body.OpsToken = c.text(m["ops_token"], "ops_token")
	})
	return body, fail
}
