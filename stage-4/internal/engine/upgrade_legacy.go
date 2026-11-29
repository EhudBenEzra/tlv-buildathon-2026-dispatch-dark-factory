package engine

import "dispatch/internal/model"

// Parts of a state document that stages 1 to 3 wrote alike. They are copied here
// so that a later change of the model cannot change what is read.

// legacyStop is a stop before an order could have two pickups.
type legacyStop struct {
	Order  int  `json:"o"`
	Pickup bool `json:"p"`
}

// legacyEntry is a ledger entry before an order could have two restaurants.
type legacyEntry struct {
	OrderID      string `json:"order_id"`
	CourierID    string `json:"courier_id"`
	RestaurantID string `json:"restaurant_id"`
	Price        int64  `json:"price"`
	Restaurant   int64  `json:"restaurant"`
	Courier      int64  `json:"courier"`
	Platform     int64  `json:"platform"`
}

// legacyPlan is the policy's plan of stages 2 and 3.
type legacyPlan struct {
	Queues [][]legacyStop `json:"queues"`
	Stats  model.Stats    `json:"stats"`
}

func currentStops(stops []legacyStop) []model.Stop {
	var out []model.Stop
	for _, s := range stops {
		out = append(out, model.Stop{Order: s.Order, Pickup: s.Pickup})
	}
	return out
}
