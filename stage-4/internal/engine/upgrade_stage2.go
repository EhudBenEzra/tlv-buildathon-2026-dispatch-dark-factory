package engine

import "dispatch/internal/model"

// The state document of the stage 2 service, exactly as that service writes it.
// There was no traffic table, no courier had a shift, no order was scheduled, and
// every report carried the highest accepted at.

type stage2Snapshot struct {
	Restaurants []model.Restaurant `json:"restaurants"`
	Couriers    []stage2Courier    `json:"couriers"`
	Customers   []model.Customer   `json:"customers"`
	OpsToken    string             `json:"ops_token"`
	Orders      []stage2Order      `json:"orders"`
	Ledger      []legacyEntry      `json:"ledger"`
	At          int64              `json:"at"`
	Replies     []*idemRecord      `json:"replies"`
	Plan        legacyPlan         `json:"plan"`
}

type stage2Courier struct {
	ID             string         `json:"id"`
	Token          string         `json:"token"`
	Capacity       int            `json:"capacity"`
	Location       model.Location `json:"location"`
	DeliveredCount int            `json:"delivered_count"`
	Held           []int          `json:"held"`
	Route          []legacyStop   `json:"route"`
	LeftAt         int64          `json:"left_at"`
}

type stage2Order struct {
	ID           string            `json:"id"`
	CustomerID   string            `json:"customer_id"`
	RestaurantID string            `json:"restaurant_id"`
	Pickup       model.Location    `json:"pickup"`
	Dropoff      model.Location    `json:"dropoff"`
	Price        int64             `json:"price"`
	Status       model.OrderStatus `json:"status"`
	PlacedAt     int64             `json:"placed_at"`
	ReadyAt      int64             `json:"ready_at"`
	PromisedBy   int64             `json:"promised_by"`
	Courier      int               `json:"courier"`
	DispatchedAt int64             `json:"dispatched_at"`
	PickedUpAt   int64             `json:"picked_up_at"`
	DeliveredAt  int64             `json:"delivered_at"`
	Pay          int64             `json:"pay"`
}

// upgrade converts a stage 2 state to a stage 3 one, as the stage 3 service did.
// Routes, the times couriers set out and the
// policy's plan carry over, and so do stored responses, byte for byte, so that
// repeats receive them as they were. Each courier's last report is the latest
// pickup or delivery on record for it, because every accepted report left one.
func (old *stage2Snapshot) upgrade() *stage3Snapshot {
	snap := &stage3Snapshot{
		Restaurants: old.Restaurants,
		Customers:   old.Customers,
		OpsToken:    old.OpsToken,
		Ledger:      old.Ledger,
		At:          old.At,
		Replies:     old.Replies,
		Plan:        old.Plan,
	}
	for _, c := range old.Couriers {
		snap.Couriers = append(snap.Couriers, stage3Courier{
			ID:             c.ID,
			Token:          c.Token,
			Capacity:       c.Capacity,
			Location:       c.Location,
			DeliveredCount: c.DeliveredCount,
			Held:           c.Held,
			Route:          c.Route,
			LeftAt:         c.LeftAt,
		})
	}
	for _, o := range old.Orders {
		snap.Orders = append(snap.Orders, stage3Order{
			ID:           o.ID,
			CustomerID:   o.CustomerID,
			RestaurantID: o.RestaurantID,
			Pickup:       o.Pickup,
			Dropoff:      o.Dropoff,
			Price:        o.Price,
			Status:       o.Status,
			PlacedAt:     o.PlacedAt,
			ReadyAt:      o.ReadyAt,
			PromisedBy:   o.PromisedBy,
			Courier:      o.Courier,
			DispatchedAt: o.DispatchedAt,
			PickedUpAt:   o.PickedUpAt,
			DeliveredAt:  o.DeliveredAt,
			Pay:          o.Pay,
		})
		// A courier index outside the couriers is for buildState to refuse.
		if o.Courier >= 0 && o.Courier < len(snap.Couriers) {
			c := &snap.Couriers[o.Courier]
			c.ReportedAt = max(c.ReportedAt, o.PickedUpAt, o.DeliveredAt)
		}
	}
	return snap
}
