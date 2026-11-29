// Package model holds the domain types and the arithmetic of the map, money and
// day value. It has no dependencies, so the engine and the dispatch policies share
// exactly one definition of every rule expressed here.
package model

// Fixed constants of the domain.
const (
	MapMax         = 399  // largest valid x or y coordinate
	SecondsBlock   = 20   // travel seconds per block when there is no traffic table
	PromiseSlack   = 900  // seconds added on top of ready and travel for promised_by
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

// Stop is one visit a courier has still to make: a pickup of an order, at its
// restaurant or at its second one, or its drop-off.
type Stop struct {
	Order  int  `json:"o"` // index into World.Orders
	Pickup bool `json:"p"`
	Second bool `json:"s,omitempty"` // the pickup at the second restaurant
}

// PickupStop, SecondPickupStop and DropoffStop name the stops of an order.
func PickupStop(order int) Stop       { return Stop{Order: order, Pickup: true} }
func SecondPickupStop(order int) Stop { return Stop{Order: order, Pickup: true, Second: true} }
func DropoffStop(order int) Stop      { return Stop{Order: order} }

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
	Offline    bool  `json:"offline,omitempty"` // it takes no work for the rest of the day
	// Last is what an undo would take back: the courier's last accepted report,
	// if that was the report of a stop, else nil. It is never modified.
	Last *Report `json:"last,omitempty"`
}

// Report is what the report of a stop changed, kept so that it can be taken back.
type Report struct {
	Stop Stop     `json:"stop"`
	From Location `json:"from"`          // where the courier was before it
	Pay  []Share  `json:"pay,omitempty"` // what it added to the orders on board
	// Held is the number of orders the courier held once the report had taken
	// effect, before the dispatches of its response: any held after these has
	// been dispatched to it since.
	Held int `json:"held"`
	// Place is where a delivered order stood among the orders held.
	Place int `json:"place,omitempty"`
}

// Share is the travel pay one order received from one leg.
type Share struct {
	Order  int   `json:"order"`
	Amount int64 `json:"amount"`
}

// Shift is the part of the day a courier works: from Start until just before End.
type Shift struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// OnShift reports whether the courier is on shift at time at.
func (c *Courier) OnShift(at int64) bool {
	return c.Shift == nil || c.Shift.Start <= at && at < c.Shift.End
}

// Dispatchable reports whether the courier may be given an order at time at,
// capacity aside: it is on shift and has not gone offline.
func (c *Courier) Dispatchable(at int64) bool { return !c.Offline && c.OnShift(at) }

// ValidRoute reports whether route holds exactly the stops that the held orders
// still need (each pickup not yet made, then a drop-off) with every pickup ahead
// of its order's drop-off.
func ValidRoute(orders []Order, held []int, route []Stop) bool {
	need := 0
	for _, i := range held {
		o := &orders[i]
		if o.PickedUpAt == NoTime {
			need++
		}
		if o.HasSecond() && o.SecondPickedUpAt == NoTime {
			need++
		}
		need++
	}
	if len(route) != need {
		return false
	}
	for _, i := range held {
		o := &orders[i]
		pickup, second, dropoff := -1, -1, -1
		for k, s := range route {
			if s.Order != i {
				continue
			}
			switch {
			case s.Pickup && !s.Second && pickup < 0:
				pickup = k
			case s.Pickup && s.Second && second < 0:
				second = k
			case !s.Pickup && !s.Second && dropoff < 0:
				dropoff = k
			default:
				return false
			}
		}
		if dropoff < 0 || (o.PickedUpAt == NoTime) != (pickup >= 0) ||
			(o.HasSecond() && o.SecondPickedUpAt == NoTime) != (second >= 0) ||
			pickup > dropoff || second > dropoff {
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
	PickedUp   OrderStatus = "picked_up" // every pickup has been made
	Delivered  OrderStatus = "delivered"
	Cancelled  OrderStatus = "cancelled"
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
	Courier      int         `json:"courier"` // index into World.Couriers, NoIndex while no courier holds or held it
	DispatchedAt int64       `json:"dispatched_at"`
	PickedUpAt   int64       `json:"picked_up_at"`
	DeliveredAt  int64       `json:"delivered_at"`
	Pay          int64       `json:"pay"` // share of the courier's travel earned so far
	// Scheduled marks an order the customer wants made for a time of its choosing,
	// which is then its ReadyAt.
	Scheduled   bool  `json:"scheduled,omitempty"`
	CancelledAt int64 `json:"cancelled_at,omitempty"` // meaningful when Status is Cancelled
	// The second restaurant of an order from two; its id is empty for any other.
	SecondRestaurantID string   `json:"second_restaurant_id,omitempty"`
	Second             Location `json:"second"`
	SecondReadyAt      int64    `json:"second_ready_at,omitempty"`
	SecondPickedUpAt   int64    `json:"second_picked_up_at"` // NoTime until made, and always for one restaurant
	// Past lists the couriers that held the order and gave it back, oldest first.
	// Entries are only ever appended.
	Past []Spell `json:"past,omitempty"`
}

// Spell is a time during which a courier held an order that it did not deliver:
// from its dispatch until it went back to placed.
type Spell struct {
	Courier int   `json:"courier"`
	From    int64 `json:"from"`
	To      int64 `json:"to"`
}

// HasSecond reports whether the order comes from two restaurants.
func (o *Order) HasSecond() bool { return o.SecondRestaurantID != "" }

// OnBoard reports whether a courier is carrying some of the order: it has been
// picked up somewhere and not delivered.
func (o *Order) OnBoard() bool {
	return o.Status != Delivered && (o.PickedUpAt != NoTime || o.SecondPickedUpAt != NoTime)
}

// Collected reports whether every pickup of the order has been made.
func (o *Order) Collected() bool {
	return o.PickedUpAt != NoTime && (!o.HasSecond() || o.SecondPickedUpAt != NoTime)
}

// Place returns where a stop of the order is.
func (o *Order) Place(s Stop) Location {
	switch {
	case !s.Pickup:
		return o.Dropoff
	case s.Second:
		return o.Second
	default:
		return o.Pickup
	}
}

// Ready is when the food of a pickup stop is ready.
func (o *Order) Ready(s Stop) int64 {
	if s.Second {
		return o.SecondReadyAt
	}
	return o.ReadyAt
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
	if o.CancelledBy(now) {
		return 0, true
	}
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

// CancelledBy reports whether the order had been cancelled at or before time t.
func (o *Order) CancelledBy(t int64) bool {
	return o.Status == Cancelled && o.CancelledAt <= t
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
	// The second restaurant of the order and its part; null and 0 for one.
	SecondRestaurantID *string `json:"second_restaurant_id"`
	SecondRestaurant   int64   `json:"second_restaurant"`
}

// LegShare is what each of the orders on board earns of a leg of the courier's
// travel, from one stop to the next.
func LegShare(from, to Location, onBoard int) int64 {
	return CourierBlkFee * Blocks(from, to) / int64(onBoard)
}

// Split divides a price between the restaurants together, the courier and the
// platform. pay is the order's share of the courier's travel.
func Split(price, pay int64) (restaurants, courier, platform int64) {
	restaurants = price * RestaurantPct / 100
	courier = min(CourierBaseFee+pay, price-restaurants)
	platform = price - restaurants - courier
	return restaurants, courier, platform
}

// SecondPart is the part of what the restaurants get that goes to the second of
// two.
func SecondPart(restaurants int64) int64 { return restaurants / 2 }
