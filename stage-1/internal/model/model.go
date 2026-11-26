// Package model holds the domain types and the arithmetic of the map, money and
// day value. It has no dependencies, so the engine and the dispatch policies share
// exactly one definition of every rule expressed here.
package model

// Fixed constants of the domain.
const (
	MapMax         = 399  // largest valid x or y coordinate
	SecondsBlock   = 20   // travel seconds per block
	PromiseSlack   = 900  // seconds added on top of ready_at + travel for promised_by
	LateWindow     = 1800 // lateness after which an order is worth minus half its price
	MinPrice       = 1000
	MaxPrice       = 100000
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

// Travel is the travel time in seconds between two locations.
func Travel(a, b Location) int64 { return SecondsBlock * Blocks(a, b) }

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

// CourierStatus is the state of a courier.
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

// Courier is a courier and its current assignment.
type Courier struct {
	ID             string        `json:"id"`
	Token          string        `json:"token"`
	Status         CourierStatus `json:"status"`
	Location       Location      `json:"location"`
	Order          int           `json:"order"` // index into World.Orders, NoIndex when idle
	DeliveredCount int           `json:"delivered_count"`
}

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

// Value is the value of an order as of time now (the highest accepted time). The
// second result is false while the order has no value yet.
func (o *Order) Value(now int64) (int64, bool) {
	if o.Status == Delivered {
		return DeliveredValue(o.Price, o.PromisedBy, o.DeliveredAt), true
	}
	if now > o.PromisedBy+LateWindow {
		return -(o.Price / 2), true
	}
	return 0, false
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

// Split divides a price between restaurant, courier and platform.
func Split(price int64, restaurant, dropoff Location) (rest, courier, platform int64) {
	rest = price * RestaurantPct / 100
	courier = min(CourierBaseFee+CourierBlkFee*Blocks(restaurant, dropoff), price-rest)
	platform = price - rest - courier
	return rest, courier, platform
}
