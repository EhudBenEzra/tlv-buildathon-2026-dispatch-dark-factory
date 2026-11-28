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
	// ETA is when the order will be delivered, null unless it is under way and
	// the read is not one of the past.
	ETA *int64 `json:"eta"`
}

// Stop actions of a route.
const (
	ActionPickup  = "pickup"
	ActionDropoff = "dropoff"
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

// orderView renders an order as it stood at time asOf, which must not be before
// it was placed. It carries no estimate. It copies every value, so the result
// stays valid after the lock is released.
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
		DispatchedAt: happened(o.DispatchedAt, asOf),
		PickedUpAt:   happened(o.PickedUpAt, asOf),
		DeliveredAt:  happened(o.DeliveredAt, asOf),
	}
	if o.Scheduled {
		ready := o.ReadyAt
		v.ScheduledFor = &ready
	}
	if v.DispatchedAt != nil {
		v.Status = model.Dispatched
		id := st.world.Couriers[o.Courier].ID
		v.CourierID = &id
	}
	if v.PickedUpAt != nil {
		v.Status = model.PickedUp
	}
	if v.DeliveredAt != nil {
		v.Status = model.Delivered
	}
	return v
}

func (st *state) stopViews(route []model.Stop) []StopView {
	out := make([]StopView, len(route))
	for i, s := range route {
		action := ActionDropoff
		if s.Pickup {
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
