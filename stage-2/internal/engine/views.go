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
}

// CourierView is the courier object of the API.
type CourierView struct {
	CourierID      string              `json:"courier_id"`
	Status         model.CourierStatus `json:"status"`
	Location       model.Location      `json:"location"`
	OrderID        *string             `json:"order_id"`
	DeliveredCount int                 `json:"delivered_count"`
}

// DispatchView is one entry of a dispatches array.
type DispatchView struct {
	CourierID string `json:"courier_id"`
	OrderID   string `json:"order_id"`
}

func optionalTime(t int64) *int64 {
	if t == model.NoTime {
		return nil
	}
	return &t
}

// orderView renders an order. It copies every value, so the result stays valid
// after the lock is released.
func (st *state) orderView(i int) OrderView {
	o := &st.world.Orders[i]
	v := OrderView{
		OrderID:      o.ID,
		CustomerID:   o.CustomerID,
		RestaurantID: o.RestaurantID,
		Dropoff:      o.Dropoff,
		Price:        o.Price,
		Status:       o.Status,
		PlacedAt:     o.PlacedAt,
		ReadyAt:      o.ReadyAt,
		PromisedBy:   o.PromisedBy,
		DispatchedAt: optionalTime(o.DispatchedAt),
		PickedUpAt:   optionalTime(o.PickedUpAt),
		DeliveredAt:  optionalTime(o.DeliveredAt),
	}
	if o.Courier != model.NoIndex {
		id := st.world.Couriers[o.Courier].ID
		v.CourierID = &id
	}
	return v
}

func (st *state) courierView(i int) CourierView {
	c := &st.world.Couriers[i]
	v := CourierView{
		CourierID:      c.ID,
		Status:         c.Status,
		Location:       c.Location,
		DeliveredCount: c.DeliveredCount,
	}
	if c.Order != model.NoIndex {
		id := st.world.Orders[c.Order].ID
		v.OrderID = &id
	}
	return v
}
