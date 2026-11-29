package engine

// eta is when the order, which a courier holds, will be delivered if the courier
// makes the stops of its route in turn, as the courier apps do, and every trip
// takes exactly its travel time. It is worked out from the route as it stands at
// the highest accepted at.
//
// The courier left its location for the first stop when it set out for it: at
// the time of the dispatches of the response that sent it there. It reaches a
// stop one travel time after leaving, at the rate in force when it left, waits at
// a pickup until the order is ready, and leaves again at once. A stop it has not
// reported is made no earlier than the highest accepted at.
func (st *state) eta(order int) int64 {
	w := &st.world
	c := &w.Couriers[w.Orders[order].Courier]
	t, from := c.LeftAt, c.Location
	for _, stop := range c.Route {
		o := &w.Orders[stop.Order]
		to := o.Location(stop.Pickup)
		made := t + w.Traffic.Travel(from, to, t)
		if stop.Pickup {
			made = max(made, o.ReadyAt)
		}
		t, from = max(made, st.at), to
		if stop.Order == order && !stop.Pickup {
			break
		}
	}
	return t
}
