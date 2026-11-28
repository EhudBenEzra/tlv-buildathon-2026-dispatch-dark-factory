// Package model holds the domain types and the arithmetic of the map, money and
// day value. It has no dependencies, so the engine and the dispatch policies share
// exactly one definition of every rule expressed here.
package model

// Fixed constants of the domain.
const (
	MapMax         = 399  // largest valid x or y coordinate
	SecondsBlock   = 20   // travel seconds per block when there is no traffic table
	PromiseSlack   = 900  // seconds added on top of ready_at + travel for promised_by
	LateWindow     = 1800 // lateness after which an order is worth minus half its price
	MinPrice       = 1000
	MaxPrice       = 100000
	MinCapacity    = 1
	MaxCapacity    = 4
	RestaurantPct  = 70
	CourierBaseFee = 600
	CourierBlkFee  = 10
)

// MaxTime is the largest accepted time or duration (the largest integer that every
// JSON consumer represents exactly). Sums of a few such values cannot overflow int64.
const MaxTime = int64(1)<<53 - 1

// Location is a point of the map.
type Location struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// Blocks is the Manhattan distance between two locations.
func Blocks(a, b Location) int64 {
	return int64(abs(a.X-b.X) + abs(a.Y-b.Y))
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// Restaurant is a seeded restaurant.
type Restaurant struct {
	ID          string   `json:"restaurant_id"`
	Location    Location `json:"location"`
	PrepSeconds int64    `json:"prep_seconds"`
}

// Customer is a seeded customer.
type Customer struct {
	ID    string `json:"customer_id"`
	Token string `json:"token"`
}

// CourierStatus is the state of a courier, which its route determines.
type CourierStatus string

// Courier states.
const (
	Idle      CourierStatus = "idle"
	ToPickup  CourierStatus = "to_pickup"
	ToDropoff CourierStatus = "to_dropoff"
)

// NoIndex marks an absent order or courier reference, NoTime an absent time.
const (
	NoIndex = -1
	NoTime  = int64(-1)
)

// Stop is one visit a courier has still to make: the pickup or the drop-off of an
// order.
type Stop struct {
	Order  int  `json:"o"` // index into World.Orders
	Pickup bool `json:"p"`
}

// Courier is a courier, the orders it holds and the way it is taking them.
type Courier struct {
	ID             string   `json:"id"`
	Token          string   `json:"token"`
	Capacity       int      `json:"capacity"`
	Location       Location `json:"location"` // where it was at its last report
	DeliveredCount int      `json:"delivered_count"`
	Held           []int    `json:"held"`  // orders held, in the order of their dispatch
	Route          []Stop   `json:"route"` // stops still to make for the held orders
	// LeftAt is when the courier left Location for the first stop of its route.
	// It is meaningless while the route is empty.
	LeftAt int64  `json:"left_at"`
	Shift  *Shift `json:"shift,omitempty"` // nil: on shift all day; never modified
	// ReportedAt is the at of the courier's last accepted report, 0 before its
	// first. No later report may carry a lower one.
	ReportedAt int64 `json:"reported_at,omitempty"`
}

// Shift is the part of the day a courier works: from Start until just before End.
type Shift struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// OnShift reports whether the courier is on shift at time at, and so may be
// dispatched to.
func (c *Courier) OnShift(at int64) bool {
	return c.Shift == nil || c.Shift.Start <= at && at < c.Shift.End
}

// ValidRoute reports whether route holds exactly the stops that the held orders
// still need (a pickup and then a drop-off for an order not yet picked up, a
// drop-off for one that is) with every pickup ahead of its drop-off.
func ValidRoute(orders []Order, held []int, route []Stop) bool {
	need := 0
	for _, i := range held {
		if orders[i].Status == Dispatched {
			need++
		}
		need++
	}
	if len(route) != need {
		return false
	}
	for _, i := range held {
		pickup, dropoff := -1, -1
		for k, s := range route {
			if s.Order != i {
				continue
			}
			switch {
			case s.Pickup && pickup < 0:
				pickup = k
			case !s.Pickup && dropoff < 0:
				dropoff = k
			default:
				return false
			}
		}
		awaitingPickup := orders[i].Status == Dispatched
		if dropoff < 0 || awaitingPickup != (pickup >= 0) || pickup > dropoff {
			return false
		}
	}
	return true
}

// Status derives the courier's state from its route.
func (c *Courier) Status() CourierStatus {
	switch {
	case len(c.Route) == 0:
		return Idle
	case c.Route[0].Pickup:
		return ToPickup
	default:
		return ToDropoff
	}
}

// Idle reports whether the courier holds no order.
func (c *Courier) Idle() bool { return len(c.Held) == 0 }

// OrderStatus is the state of an order.
type OrderStatus string

// Order states.
const (
	Placed     OrderStatus = "placed"
	Dispatched OrderStatus = "dispatched"
	PickedUp   OrderStatus = "picked_up"
	Delivered  OrderStatus = "delivered"
)

// Order is an accepted order.
type Order struct {
	ID           string      `json:"id"`
	CustomerID   string      `json:"customer_id"`
	RestaurantID string      `json:"restaurant_id"`
	Pickup       Location    `json:"pickup"` // location of the restaurant
	Dropoff      Location    `json:"dropoff"`
	Price        int64       `json:"price"`
	Status       OrderStatus `json:"status"`
	PlacedAt     int64       `json:"placed_at"`
	ReadyAt      int64       `json:"ready_at"`
	PromisedBy   int64       `json:"promised_by"`
	Courier      int         `json:"courier"` // index into World.Couriers, NoIndex before dispatch
	DispatchedAt int64       `json:"dispatched_at"`
	PickedUpAt   int64       `json:"picked_up_at"`
	DeliveredAt  int64       `json:"delivered_at"`
	Pay          int64       `json:"pay"` // share of the courier's travel earned so far
	// Scheduled marks an order the customer wants made for a time of its choosing,
	// which is then its ReadyAt.
	Scheduled bool `json:"scheduled,omitempty"`
}

// Location returns where a stop of the order is.
func (o *Order) Location(pickup bool) Location {
	if pickup {
		return o.Pickup
	}
	return o.Dropoff
}

// DeliveredValue is the value of an order delivered at the given time.
func DeliveredValue(price, promisedBy, deliveredAt int64) int64 {
	late := deliveredAt - promisedBy
	switch {
	case late <= 0:
		return price
	case late <= LateWindow:
		return price * (LateWindow - late) / LateWindow
	default:
		return -(price / 2)
	}
}

// Value is the value of an order as of time now, counting only what had happened
// by then. The second result is false while the order has no value yet.
func (o *Order) Value(now int64) (int64, bool) {
	if o.DeliveredBy(now) {
		return DeliveredValue(o.Price, o.PromisedBy, o.DeliveredAt), true
	}
	if now > o.PromisedBy+LateWindow {
		return -(o.Price / 2), true
	}
	return 0, false
}

// DeliveredBy reports whether the order had been delivered at or before time t.
func (o *Order) DeliveredBy(t int64) bool {
	return o.DeliveredAt != NoTime && o.DeliveredAt <= t
}

// LedgerEntry is the split of a delivered order's price.
type LedgerEntry struct {
	OrderID      string `json:"order_id"`
	CourierID    string `json:"courier_id"`
	RestaurantID string `json:"restaurant_id"`
	Price        int64  `json:"price"`
	Restaurant   int64  `json:"restaurant"`
	Courier      int64  `json:"courier"`
	Platform     int64  `json:"platform"`
}

// LegShare is what each of the orders on board earns of a leg of the courier's
// travel, from one stop to the next.
func LegShare(from, to Location, onBoard int) int64 {
	return CourierBlkFee * Blocks(from, to) / int64(onBoard)
}

// Split divides a price between restaurant, courier and platform. pay is the
// order's share of the courier's travel.
func Split(price, pay int64) (rest, courier, platform int64) {
	rest = price * RestaurantPct / 100
	courier = min(CourierBaseFee+pay, price-rest)
	platform = price - rest - courier
	return rest, courier, platform
}
