package engine

import "dispatch/internal/model"

// The state document of the stage 3 service, exactly as that service writes it.
// No order could be cancelled or come from two restaurants, no courier could go
// offline, and no report could be taken back.

type stage3Snapshot struct {
	Restaurants []model.Restaurant `json:"restaurants"`
	Traffic     []model.Rate       `json:"traffic,omitempty"`
	Couriers    []stage3Courier    `json:"couriers"`
	Customers   []model.Customer   `json:"customers"`
	OpsToken    string             `json:"ops_token"`
	Orders      []stage3Order      `json:"orders"`
	Ledger      []legacyEntry      `json:"ledger"`
	At          int64              `json:"at"`
	Replies     []*idemRecord      `json:"replies"`
	Plan        legacyPlan         `json:"plan"`
}

type stage3Courier struct {
	ID             string         `json:"id"`
	Token          string         `json:"token"`
	Capacity       int            `json:"capacity"`
	Location       model.Location `json:"location"`
	DeliveredCount int            `json:"delivered_count"`
	Held           []int          `json:"held"`
	Route          []legacyStop   `json:"route"`
	LeftAt         int64          `json:"left_at"`
	Shift          *model.Shift   `json:"shift,omitempty"`
	ReportedAt     int64          `json:"reported_at,omitempty"`
}

type stage3Order struct {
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
	Scheduled    bool              `json:"scheduled,omitempty"`
}

// upgrade converts a stage 3 state. Everything carries over, stored responses
// byte for byte, and what each courier's last report changed is worked out from
// them, so that it can be taken back like any later one.
func (old *stage3Snapshot) upgrade() *snapshot {
	snap := &snapshot{
		Restaurants: old.Restaurants,
		Traffic:     old.Traffic,
		Customers:   old.Customers,
		OpsToken:    old.OpsToken,
		At:          old.At,
		Replies:     old.Replies,
		Plan:        model.Plan{Stats: old.Plan.Stats},
	}
	for _, c := range old.Couriers {
		snap.Couriers = append(snap.Couriers, model.Courier{
			ID:             c.ID,
			Token:          c.Token,
			Capacity:       c.Capacity,
			Location:       c.Location,
			DeliveredCount: c.DeliveredCount,
			Held:           c.Held,
			Route:          currentStops(c.Route),
			LeftAt:         c.LeftAt,
			Shift:          c.Shift,
			ReportedAt:     c.ReportedAt,
		})
	}
	for _, o := range old.Orders {
		snap.Orders = append(snap.Orders, model.Order{
			ID:               o.ID,
			CustomerID:       o.CustomerID,
			RestaurantID:     o.RestaurantID,
			Pickup:           o.Pickup,
			Dropoff:          o.Dropoff,
			Price:            o.Price,
			Status:           o.Status,
			PlacedAt:         o.PlacedAt,
			ReadyAt:          o.ReadyAt,
			PromisedBy:       o.PromisedBy,
			Courier:          o.Courier,
			DispatchedAt:     o.DispatchedAt,
			PickedUpAt:       o.PickedUpAt,
			SecondPickedUpAt: model.NoTime,
			DeliveredAt:      o.DeliveredAt,
			Pay:              o.Pay,
			Scheduled:        o.Scheduled,
		})
	}
	for _, e := range old.Ledger {
		snap.Ledger = append(snap.Ledger, model.LedgerEntry{
			OrderID:      e.OrderID,
			CourierID:    e.CourierID,
			RestaurantID: e.RestaurantID,
			Price:        e.Price,
			Restaurant:   e.Restaurant,
			Courier:      e.Courier,
			Platform:     e.Platform,
		})
	}
	for _, q := range old.Plan.Queues {
		snap.Plan.Queues = append(snap.Plan.Queues, currentStops(q))
	}
	recoverReports(snap)
	return snap
}
