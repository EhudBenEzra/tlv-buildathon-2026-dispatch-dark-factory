package engine

import (
	"errors"

	"dispatch/internal/model"
)

// The state document of the stage 1 service, exactly as that service writes it.
// A courier there carries at most one order and has no route, and its plan queues
// whole orders.

type stage1Snapshot struct {
	Restaurants []model.Restaurant  `json:"restaurants"`
	Couriers    []stage1Courier     `json:"couriers"`
	Customers   []model.Customer    `json:"customers"`
	OpsToken    string              `json:"ops_token"`
	Orders      []stage1Order       `json:"orders"`
	Ledger      []model.LedgerEntry `json:"ledger"`
	At          int64               `json:"at"`
	Replies     []*idemRecord       `json:"replies"`
	Plan        stage1Plan          `json:"plan"`
}

type stage1Courier struct {
	ID             string              `json:"id"`
	Token          string              `json:"token"`
	Status         model.CourierStatus `json:"status"`
	Location       model.Location      `json:"location"`
	Order          int                 `json:"order"`
	DeliveredCount int                 `json:"delivered_count"`
}

type stage1Order struct {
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
}

type stage1Plan struct {
	Queues [][]int     `json:"queues"`
	Stats  model.Stats `json:"stats"`
}

// upgrade converts a stage 1 state to a stage 2 one, as the stage 2 service did.
// Every courier gets capacity 1. A courier with
// an order holds it, its route is the stops the order still needs, and it is on
// its way to the first of them since the dispatch or the pickup. Stored
// responses are carried over untouched, so repeats receive them as they were.
//
// No order carries travel pay yet: with one order at a time, the only leg that
// pays is the one from pickup to drop-off, which is still being travelled.
func (old *stage1Snapshot) upgrade() (*stage2Snapshot, error) {
	snap := &stage2Snapshot{
		Restaurants: old.Restaurants,
		Customers:   old.Customers,
		OpsToken:    old.OpsToken,
		Ledger:      old.Ledger,
		At:          old.At,
		Replies:     old.Replies,
		Plan:        model.Plan{Stats: old.Plan.Stats},
	}
	for _, o := range old.Orders {
		snap.Orders = append(snap.Orders, stage2Order{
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
		})
	}
	for _, c := range old.Couriers {
		courier := stage2Courier{
			ID:             c.ID,
			Token:          c.Token,
			Capacity:       model.MinCapacity,
			Location:       c.Location,
			DeliveredCount: c.DeliveredCount,
		}
		if c.Status != model.Idle {
			if c.Order < 0 || c.Order >= len(snap.Orders) {
				return nil, errors.New("courier with an unknown order")
			}
			o := &snap.Orders[c.Order]
			courier.Held = []int{c.Order}
			switch c.Status {
			case model.ToPickup:
				courier.Route = []model.Stop{{Order: c.Order, Pickup: true}, {Order: c.Order}}
				courier.LeftAt = o.DispatchedAt
			case model.ToDropoff:
				courier.Route = []model.Stop{{Order: c.Order}}
				courier.LeftAt = o.PickedUpAt
			default:
				return nil, errors.New("unknown courier status")
			}
		}
		snap.Couriers = append(snap.Couriers, courier)
	}
	for _, queue := range old.Plan.Queues {
		var plan []model.Stop
		for _, i := range queue {
			plan = append(plan, model.Stop{Order: i, Pickup: true}, model.Stop{Order: i})
		}
		snap.Plan.Queues = append(snap.Plan.Queues, plan)
	}
	// The plan of a busy courier starts with the stops of its route.
	for i, c := range snap.Couriers {
		if len(c.Route) > 0 && i < len(snap.Plan.Queues) {
			snap.Plan.Queues[i] = append(append([]model.Stop(nil), c.Route...), snap.Plan.Queues[i]...)
		}
	}
	return snap, nil
}
