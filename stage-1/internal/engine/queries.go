package engine

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"dispatch/internal/model"
)

const (
	defaultLimit = 50
	maxLimit     = 200
)

// query runs a read under the read lock. view returns the value to render, which
// must not share memory that a later request modifies.
func (e *Engine) query(token string, view func(caller) (any, *Error)) Response {
	value, fail, seq := func() (any, *Error, uint64) {
		e.mu.RLock()
		defer e.mu.RUnlock()
		who, fail := e.authenticate(token)
		if fail != nil {
			return nil, fail, e.seq()
		}
		value, fail := view(who)
		return value, fail, e.seq()
	}()
	var resp Response
	if fail != nil {
		resp = ErrorResponse(fail)
	} else {
		resp = jsonResponse(http.StatusOK, value)
	}
	e.wait(seq)
	return resp
}

// GetOrder handles GET /orders/{order_id}.
func (e *Engine) GetOrder(token, id string) Response {
	return e.query(token, func(who caller) (any, *Error) {
		if who.role != roleCustomer && who.role != roleOps {
			return nil, errForbidden
		}
		i, ok := e.st.orders[id]
		if !ok || who.role == roleCustomer && e.st.world.Orders[i].CustomerID != who.id {
			return nil, NotFound("no such order")
		}
		return e.st.orderView(i), nil
	})
}

// GetCourier handles GET /couriers/{courier_id}.
func (e *Engine) GetCourier(token, id string) Response {
	return e.query(token, func(who caller) (any, *Error) {
		if who.role != roleOps && !(who.role == roleCourier && who.id == id) {
			return nil, errForbidden
		}
		i, ok := e.st.couriers[id]
		if !ok {
			return nil, NotFound("no such courier")
		}
		return e.st.courierView(i), nil
	})
}

// page reads the limit and after parameters. position maps an order id given as
// after to its place in the listing.
func page(q url.Values, position func(id string) (int, bool)) (start, limit int, fail *Error) {
	limit = defaultLimit
	if values, ok := q["limit"]; ok {
		n, err := parseLimit(values)
		if err != nil {
			return 0, 0, err
		}
		limit = n
	}
	if values, ok := q["after"]; ok {
		if len(values) != 1 {
			return 0, 0, Invalid("after must be given once")
		}
		i, found := position(values[0])
		if !found {
			return 0, 0, Invalid("after is not a known order")
		}
		start = i + 1
	}
	return start, limit, nil
}

func parseLimit(values []string) (int, *Error) {
	fail := Invalid("limit must be an integer from 1 to 200")
	if len(values) != 1 || values[0] == "" {
		return 0, fail
	}
	for _, r := range values[0] {
		if r < '0' || r > '9' {
			return 0, fail
		}
	}
	n, err := strconv.Atoi(values[0])
	if err != nil || n < 1 || n > maxLimit {
		return 0, fail
	}
	return n, nil
}

type orderList struct {
	Orders  []OrderView `json:"orders"`
	HasMore bool        `json:"has_more"`
}

// ListOrders handles GET /orders. badQuery reports a query string that could not
// be parsed.
func (e *Engine) ListOrders(token string, q url.Values, badQuery *Error) Response {
	return e.query(token, func(who caller) (any, *Error) {
		if who.role != roleOps {
			return nil, errForbidden
		}
		if badQuery != nil {
			return nil, badQuery
		}
		var status model.OrderStatus
		if values, ok := q["status"]; ok {
			if len(values) != 1 {
				return nil, Invalid("status must be given once")
			}
			switch s := model.OrderStatus(values[0]); s {
			case model.Placed, model.Dispatched, model.PickedUp, model.Delivered:
				status = s
			default:
				return nil, Invalid("unknown status")
			}
		}
		// Orders are stored in (placed_at, order_id) order: accepted times never
		// decrease and ids have a fixed width and increase.
		start, limit, fail := page(q, func(id string) (int, bool) {
			i, ok := e.st.orders[id]
			return i, ok
		})
		if fail != nil {
			return nil, fail
		}
		result := orderList{Orders: []OrderView{}}
		orders := e.st.world.Orders
		// Undispatched orders are indexed, so listing them does not scan the day.
		if status == model.Placed {
			pending := e.st.world.Pending
			for _, i := range pending[sort.SearchInts(pending, start):] {
				if len(result.Orders) == limit {
					result.HasMore = true
					break
				}
				result.Orders = append(result.Orders, e.st.orderView(i))
			}
			return result, nil
		}
		for i := start; i < len(orders); i++ {
			if status != "" && orders[i].Status != status {
				continue
			}
			if len(result.Orders) == limit {
				result.HasMore = true
				break
			}
			result.Orders = append(result.Orders, e.st.orderView(i))
		}
		return result, nil
	})
}

type ledgerList struct {
	Entries []model.LedgerEntry `json:"entries"`
	HasMore bool                `json:"has_more"`
}

// Ledger handles GET /ledger.
func (e *Engine) Ledger(token string, q url.Values, badQuery *Error) Response {
	return e.query(token, func(who caller) (any, *Error) {
		if who.role != roleOps {
			return nil, errForbidden
		}
		if badQuery != nil {
			return nil, badQuery
		}
		start, limit, fail := page(q, func(id string) (int, bool) {
			i, ok := e.st.ledgerPos[id]
			return i, ok
		})
		if fail != nil {
			return nil, fail
		}
		end := min(start+limit, len(e.st.ledger))
		return ledgerList{
			Entries: append([]model.LedgerEntry{}, e.st.ledger[start:end]...),
			HasMore: end < len(e.st.ledger),
		}, nil
	})
}

// SummaryView is the response of GET /summary.
type SummaryView struct {
	At              int64 `json:"at"`
	Accepted        int   `json:"accepted"`
	Delivered       int   `json:"delivered"`
	Value           int64 `json:"value"`
	RestaurantTotal int64 `json:"restaurant_total"`
	CourierTotal    int64 `json:"courier_total"`
	PlatformTotal   int64 `json:"platform_total"`
}

// Summary handles GET /summary.
func (e *Engine) Summary(token string) Response {
	return e.query(token, func(who caller) (any, *Error) {
		if who.role != roleOps {
			return nil, errForbidden
		}
		v := SummaryView{At: e.st.at, Accepted: len(e.st.world.Orders), Delivered: len(e.st.ledger)}
		for i := range e.st.world.Orders {
			if value, ok := e.st.world.Orders[i].Value(e.st.at); ok {
				v.Value += value
			}
		}
		for _, entry := range e.st.ledger {
			v.RestaurantTotal += entry.Restaurant
			v.CourierTotal += entry.Courier
			v.PlatformTotal += entry.Platform
		}
		return v, nil
	})
}
