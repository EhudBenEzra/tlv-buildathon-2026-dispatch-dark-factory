// Package engine is the state machine of the service. It owns all state, applies
// every request under one lock in the order the specification checks them, and
// journals the effects before any response leaves.
package engine

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"dispatch/internal/model"
)

// snapshot is the complete serialisable state: the first frame of the journal and
// the content of an export.
type snapshot struct {
	Restaurants []model.Restaurant  `json:"restaurants"`
	Traffic     []model.Rate        `json:"traffic,omitempty"`
	Couriers    []model.Courier     `json:"couriers"`
	Customers   []model.Customer    `json:"customers"`
	OpsToken    string              `json:"ops_token"`
	Orders      []model.Order       `json:"orders"`
	Ledger      []model.LedgerEntry `json:"ledger"`
	At          int64               `json:"at"`
	Replies     []*idemRecord       `json:"replies"`
	Plan        model.Plan          `json:"plan"`
}

type role uint8

const (
	roleCustomer role = iota + 1
	roleCourier
	roleOps
)

type caller struct {
	role    role
	id      string // customer or courier id, empty for ops
	courier int    // courier index when role is roleCourier
}

// scope names the caller for idempotency keys.
func (c caller) scope() string {
	switch c.role {
	case roleCustomer:
		return "customer:" + c.id
	case roleCourier:
		return "courier:" + c.id
	default:
		return "ops"
	}
}

type idemKey struct{ scope, key string }

// idemRecord is a completed response that a repeat of its request must receive.
//
// The journal and the export are JSON, whose strings hold only Unicode text, so
// anything a client can choose byte by byte must not be stored as a string. That
// is the key alone: it is a raw header value and need not be UTF-8. A byte slice
// travels as base64 and comes back unchanged. The other strings are Unicode by
// construction: ids and request fields come from bodies that are checked for it,
// and the path is a route made of those ids.
type idemRecord struct {
	Scope    string `json:"scope"`
	Key      []byte `json:"key_bytes"`
	Path     string `json:"path"`
	Request  string `json:"request"` // canonical form of the request body
	Status   int    `json:"status"`
	Response string `json:"response"`
}

// state is the in-memory state with the indices derived from it.
type state struct {
	world     model.World
	customers []model.Customer
	opsToken  string
	ledger    []model.LedgerEntry
	at        int64

	replies   map[idemKey]*idemRecord
	replyList []*idemRecord // creation order; records are immutable

	tokens      map[string]caller
	restaurants map[string]int
	couriers    map[string]int
	orders      map[string]int
	ledgerPos   map[string]int
	ledgerOrder []int // per ledger entry, the index of its order
}

func orderID(index int) string { return fmt.Sprintf("o%09d", index+1) }

func emptySnapshot() *snapshot { return &snapshot{} }

// buildState turns a snapshot into a state, rejecting any inconsistency. It takes
// ownership of the snapshot.
func buildState(s *snapshot) (*state, error) {
	traffic, err := model.NewTraffic(s.Traffic)
	if err != nil {
		return nil, err
	}
	st := &state{
		world: model.World{
			Traffic:     traffic,
			Restaurants: s.Restaurants,
			Couriers:    s.Couriers,
			Orders:      s.Orders,
			Plan:        s.Plan,
		},
		customers:   s.Customers,
		opsToken:    s.OpsToken,
		ledger:      s.Ledger,
		at:          s.At,
		replies:     make(map[idemKey]*idemRecord, len(s.Replies)),
		replyList:   s.Replies,
		tokens:      make(map[string]caller),
		restaurants: make(map[string]int, len(s.Restaurants)),
		couriers:    make(map[string]int, len(s.Couriers)),
		orders:      make(map[string]int, len(s.Orders)),
		ledgerPos:   make(map[string]int, len(s.Ledger)),
	}
	w := &st.world
	if st.at < 0 {
		return nil, errors.New("negative time")
	}

	sort.Slice(w.Restaurants, func(i, j int) bool { return w.Restaurants[i].ID < w.Restaurants[j].ID })
	if !sort.SliceIsSorted(w.Couriers, func(i, j int) bool { return w.Couriers[i].ID < w.Couriers[j].ID }) {
		return nil, errors.New("couriers out of order")
	}

	addToken := func(token string, c caller) error {
		if token == "" {
			return errors.New("empty token")
		}
		if _, dup := st.tokens[token]; dup {
			return errors.New("duplicate token")
		}
		st.tokens[token] = c
		return nil
	}
	// A state that was never reset has no ops token.
	if st.opsToken != "" {
		st.tokens[st.opsToken] = caller{role: roleOps, courier: model.NoIndex}
	}
	for i, r := range w.Restaurants {
		if _, dup := st.restaurants[r.ID]; dup || r.ID == "" {
			return nil, errors.New("invalid restaurant id")
		}
		if !validLocation(r.Location) || r.PrepSeconds < 0 || r.PrepSeconds > model.MaxTime {
			return nil, errors.New("invalid restaurant")
		}
		st.restaurants[r.ID] = i
	}
	customerIDs := make(map[string]bool, len(st.customers))
	for _, c := range st.customers {
		if customerIDs[c.ID] || c.ID == "" {
			return nil, errors.New("invalid customer id")
		}
		customerIDs[c.ID] = true
		if err := addToken(c.Token, caller{role: roleCustomer, id: c.ID, courier: model.NoIndex}); err != nil {
			return nil, err
		}
	}
	for i := range w.Couriers {
		c := &w.Couriers[i]
		if _, dup := st.couriers[c.ID]; dup || c.ID == "" {
			return nil, errors.New("invalid courier id")
		}
		st.couriers[c.ID] = i
		if err := addToken(c.Token, caller{role: roleCourier, id: c.ID, courier: i}); err != nil {
			return nil, err
		}
		if !validLocation(c.Location) || c.DeliveredCount < 0 || c.LeftAt < 0 || c.ReportedAt < 0 ||
			c.Capacity < model.MinCapacity || c.Capacity > model.MaxCapacity || !validShift(c.Shift) {
			return nil, errors.New("invalid courier")
		}
	}
	held := make(map[int]bool)
	for i := range w.Couriers {
		c := &w.Couriers[i]
		if len(c.Held) > c.Capacity {
			return nil, errors.New("courier over capacity")
		}
		if r := c.Last; r != nil && !validReport(r, len(w.Orders), len(c.Held)) {
			return nil, errors.New("invalid report to take back")
		}
		for _, idx := range c.Held {
			if idx < 0 || idx >= len(w.Orders) || held[idx] || w.Orders[idx].Courier != i ||
				(w.Orders[idx].Status != model.Dispatched && w.Orders[idx].Status != model.PickedUp) {
				return nil, errors.New("courier holds an invalid order")
			}
			held[idx] = true
		}
		if !model.ValidRoute(w.Orders, c.Held, c.Route) {
			return nil, errors.New("courier route does not match its orders")
		}
	}
	for i := range w.Orders {
		o := &w.Orders[i]
		if o.ID != orderID(i) {
			return nil, errors.New("invalid order id")
		}
		if !customerIDs[o.CustomerID] || !validLocation(o.Pickup) || !validLocation(o.Dropoff) {
			return nil, errors.New("invalid order reference")
		}
		if _, ok := st.restaurants[o.RestaurantID]; !ok {
			return nil, errors.New("invalid order restaurant")
		}
		if o.HasSecond() {
			if _, ok := st.restaurants[o.SecondRestaurantID]; !ok || o.SecondRestaurantID == o.RestaurantID ||
				!validLocation(o.Second) {
				return nil, errors.New("invalid second restaurant")
			}
		} else if o.SecondPickedUpAt != model.NoTime {
			return nil, errors.New("a second pickup without a second restaurant")
		}
		for _, s := range o.Past {
			if s.Courier < 0 || s.Courier >= len(w.Couriers) || s.From < 0 || s.To < s.From {
				return nil, errors.New("invalid order history")
			}
		}
		switch o.Status {
		case model.Placed, model.Cancelled:
			if o.Courier != model.NoIndex || o.PickedUpAt != model.NoTime || o.SecondPickedUpAt != model.NoTime {
				return nil, errors.New("an order nobody holds with a courier or a pickup")
			}
			if o.Status == model.Placed {
				w.Pending = append(w.Pending, i)
			}
		case model.Dispatched, model.PickedUp:
			if !held[i] || o.Collected() != (o.Status == model.PickedUp) {
				return nil, errors.New("active order without its courier or with the wrong status")
			}
		case model.Delivered:
			if o.Courier < 0 || o.Courier >= len(w.Couriers) {
				return nil, errors.New("delivered order without a courier")
			}
		default:
			return nil, errors.New("invalid order status")
		}
		st.orders[o.ID] = i
	}
	for i, e := range st.ledger {
		idx, ok := st.orders[e.OrderID]
		if !ok || w.Orders[idx].Status != model.Delivered {
			return nil, errors.New("ledger entry without a delivered order")
		}
		if _, dup := st.ledgerPos[e.OrderID]; dup {
			return nil, errors.New("duplicate ledger entry")
		}
		st.ledgerPos[e.OrderID] = i
		st.ledgerOrder = append(st.ledgerOrder, idx)
	}
	for _, r := range st.replyList {
		if r == nil {
			return nil, errors.New("missing reply")
		}
		k := idemKey{r.Scope, string(r.Key)}
		if _, dup := st.replies[k]; dup {
			return nil, errors.New("duplicate reply")
		}
		st.replies[k] = r
	}

	if len(w.Plan.Queues) > len(w.Couriers) {
		return nil, errors.New("too many queues")
	}
	for len(w.Plan.Queues) < len(w.Couriers) {
		w.Plan.Queues = append(w.Plan.Queues, nil)
	}
	// A plan is only an intention that its policy reconciles with the state on
	// every use, so all it must not do is point outside the orders.
	for _, q := range w.Plan.Queues {
		for _, s := range q {
			if s.Order < 0 || s.Order >= len(w.Orders) {
				return nil, errors.New("invalid plan entry")
			}
		}
	}
	stats := &w.Plan.Stats
	if stats.Total < 0 || stats.Lag < 0 || int64(len(stats.Samples)) != min(stats.Total, model.SampleCap) {
		return nil, errors.New("invalid statistics")
	}
	return st, nil
}

// validReport reports whether what an undo would take back points at orders
// that exist.
func validReport(r *model.Report, orders, held int) bool {
	for _, share := range r.Pay {
		if share.Order < 0 || share.Order >= orders {
			return false
		}
	}
	return r.Stop.Order >= 0 && r.Stop.Order < orders && validLocation(r.From) &&
		r.Held >= 0 && r.Held <= held && r.Place >= 0 && r.Place <= held
}

func validShift(s *model.Shift) bool {
	return s == nil || 0 <= s.Start && s.Start < s.End && s.End <= model.MaxTime
}

func validLocation(l model.Location) bool {
	return l.X >= 0 && l.X <= model.MapMax && l.Y >= 0 && l.Y <= model.MapMax
}

// snapshot copies the state into serialisable form. The copy shares nothing that a
// later request modifies, so it can be encoded without the lock.
func (st *state) snapshot() *snapshot {
	w := &st.world
	queues := make([][]model.Stop, len(w.Plan.Queues))
	for i, q := range w.Plan.Queues {
		queues[i] = slices.Clone(q)
	}
	stats := w.Plan.Stats
	stats.Samples = append([]model.Sample(nil), stats.Samples...)
	couriers := slices.Clone(w.Couriers)
	for i := range couriers {
		couriers[i].Held = slices.Clone(couriers[i].Held)
		couriers[i].Route = slices.Clone(couriers[i].Route)
	}
	return &snapshot{
		Restaurants: w.Restaurants,     // immutable between resets
		Traffic:     w.Traffic.Table(), // immutable between resets
		Couriers:    couriers,
		Customers:   st.customers, // immutable between resets
		OpsToken:    st.opsToken,
		Orders:      append([]model.Order(nil), w.Orders...),
		Ledger:      st.ledger[:len(st.ledger):len(st.ledger)], // never changed in place
		At:          st.at,
		Replies:     st.replyList[:len(st.replyList):len(st.replyList)], // append only
		Plan:        model.Plan{Queues: queues, Stats: stats},
	}
}
