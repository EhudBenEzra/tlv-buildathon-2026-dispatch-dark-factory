package engine

import "dispatch/internal/model"

// OrderView is the order object of the API.
type OrderView struct {
	OrderID      string            `json:"order_id"`
	CustomerID   string            `json:"customer_id"`
	RestaurantID string            `json:"restaurant_id"`
	Dropoff      model.Location    `json:"dropoff"`
	Price        int64             `json:"price"`
	Status       model.OrderStatus `json:"status"`
	PlacedAt     int64             `json:"placed_at"`
	ReadyAt      int64             `json:"ready_at"`
	PromisedBy   int64             `json:"promised_by"`
	CourierID    *string           `json:"courier_id"`
	DispatchedAt *int64            `json:"dispatched_at"`
	PickedUpAt   *int64            `json:"picked_up_at"`
	DeliveredAt  *int64            `json:"delivered_at"`
	ScheduledFor *int64            `json:"scheduled_for"`
	CancelledAt  *int64            `json:"cancelled_at"`
	// The second restaurant of an order from two, null for any other.
	SecondRestaurantID *string `json:"second_restaurant_id"`
	SecondReadyAt      *int64  `json:"second_ready_at"`
	SecondPickedUpAt   *int64  `json:"second_picked_up_at"`
	// ETA is when the order will be delivered, null unless it is under way and
	// the read is not one of the past.
	ETA *int64 `json:"eta"`
}

// Stop actions of a route.
const (
	ActionPickup       = "pickup"
	ActionSecondPickup = "second_pickup"
	ActionDropoff      = "dropoff"
)

// StopView is one stop of a route.
type StopView struct {
	OrderID string `json:"order_id"`
	Action  string `json:"action"`
}

// RouteView is one entry of a routes array.
type RouteView struct {
	CourierID string     `json:"courier_id"`
	Stops     []StopView `json:"stops"`
}

// CourierView is the courier object of the API.
type CourierView struct {
	CourierID      string              `json:"courier_id"`
	Status         model.CourierStatus `json:"status"`
	Location       model.Location      `json:"location"`
	OrderID        *string             `json:"order_id"`
	DeliveredCount int                 `json:"delivered_count"`
	Capacity       int                 `json:"capacity"`
	OrderIDs       []string            `json:"order_ids"`
	Route          []StopView          `json:"route"`
	Shift          *model.Shift        `json:"shift"`
	Offline        bool                `json:"offline"`
}

// DispatchView is one entry of a dispatches array.
type DispatchView struct {
	CourierID string `json:"courier_id"`
	OrderID   string `json:"order_id"`
}

// happened renders a time of an order's history as seen at time asOf: null if
// the event has not occurred, or only occurred later.
func happened(t, asOf int64) *int64 {
	if t == model.NoTime || t > asOf {
		return nil
	}
	return &t
}

// liveOrderView renders an order as it stands, with its estimated delivery.
func (st *state) liveOrderView(i int) OrderView {
	v := st.orderView(i, st.at)
	if v.Status == model.Dispatched || v.Status == model.PickedUp {
		eta := st.eta(i)
		v.ETA = &eta
	}
	return v
}

// holder is the courier that held the order at time t, and since when. An order
// that went back to placed and out again remembers each courier that had it.
func holder(o *model.Order, t int64) (courier int, since int64, ok bool) {
	if o.Courier != model.NoIndex && o.DispatchedAt <= t {
		return o.Courier, o.DispatchedAt, true
	}
	for _, s := range o.Past {
		if s.From <= t && t < s.To {
			return s.Courier, s.From, true
		}
	}
	return model.NoIndex, model.NoTime, false
}

// orderView renders an order as it stood at time asOf, which must not be before
// it was placed. A stop whose report was taken back was never made, at any time;
// everything else shows as it was then. The view carries no estimate. It copies
// every value, so the result stays valid after the lock is released.
func (st *state) orderView(i int, asOf int64) OrderView {
	o := &st.world.Orders[i]
	v := OrderView{
		OrderID:      o.ID,
		CustomerID:   o.CustomerID,
		RestaurantID: o.RestaurantID,
		Dropoff:      o.Dropoff,
		Price:        o.Price,
		Status:       model.Placed,
		PlacedAt:     o.PlacedAt,
		ReadyAt:      o.ReadyAt,
		PromisedBy:   o.PromisedBy,
		PickedUpAt:   happened(o.PickedUpAt, asOf),
		DeliveredAt:  happened(o.DeliveredAt, asOf),
	}
	if o.Scheduled {
		ready := o.ReadyAt
		v.ScheduledFor = &ready
	}
	if o.HasSecond() {
		id, ready := o.SecondRestaurantID, o.SecondReadyAt
		v.SecondRestaurantID, v.SecondReadyAt = &id, &ready
		v.SecondPickedUpAt = happened(o.SecondPickedUpAt, asOf)
	}
	if ci, since, ok := holder(o, asOf); ok {
		v.Status = model.Dispatched
		id := st.world.Couriers[ci].ID
		v.CourierID, v.DispatchedAt = &id, &since
	}
	// The order is picked up once every pickup has been made.
	if v.PickedUpAt != nil && (!o.HasSecond() || v.SecondPickedUpAt != nil) {
		v.Status = model.PickedUp
	}
	if v.DeliveredAt != nil {
		v.Status = model.Delivered
	}
	if o.CancelledBy(asOf) {
		at := o.CancelledAt
		v.Status, v.CancelledAt = model.Cancelled, &at
	}
	return v
}

func (st *state) stopViews(route []model.Stop) []StopView {
	out := make([]StopView, len(route))
	for i, s := range route {
		action := ActionDropoff
		switch {
		case s.Second:
			action = ActionSecondPickup
		case s.Pickup:
			action = ActionPickup
		}
		out[i] = StopView{st.world.Orders[s.Order].ID, action}
	}
	return out
}

func (st *state) courierView(i int) CourierView {
	c := &st.world.Couriers[i]
	v := CourierView{
		CourierID:      c.ID,
		Status:         c.Status(),
		Location:       c.Location,
		DeliveredCount: c.DeliveredCount,
		Capacity:       c.Capacity,
		OrderIDs:       make([]string, 0, len(c.Held)),
		Route:          st.stopViews(c.Route),
		Offline:        c.Offline,
	}
	for _, oi := range c.Held {
		v.OrderIDs = append(v.OrderIDs, st.world.Orders[oi].ID)
	}
	if len(c.Route) > 0 {
		id := st.world.Orders[c.Route[0].Order].ID
		v.OrderID = &id
	}
	if c.Shift != nil {
		shift := *c.Shift
		v.Shift = &shift
	}
	return v
}
