package sim

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"dispatch/internal/engine"
	"dispatch/internal/model"
)

// asApps is an order as it stood at time t according to the apps' record.
type asApps struct {
	status                                          model.OrderStatus
	courier                                         string
	dispatched, first, second, delivered, cancelled int64 // model.NoTime if not
}

func (o *simOrder) at(t int64) asApps {
	v := asApps{status: model.Placed, dispatched: model.NoTime, first: model.NoTime, second: model.NoTime,
		delivered: model.NoTime, cancelled: model.NoTime}
	// The record is in the order things happened; a late report carries a time
	// before things recorded earlier, but never before what it depends on.
	for _, m := range o.history {
		if m.at > t {
			continue
		}
		switch m.kind {
		case markDispatched:
			v.courier, v.dispatched = m.courier, m.at
		case markReturned:
			v.courier, v.dispatched = "", model.NoTime
		case markPickedUp:
			v.first = m.at
		case markSecondPickedUp:
			v.second = m.at
		case markDelivered:
			v.delivered = m.at
		case markCancelled:
			v.cancelled = m.at
		}
	}
	switch {
	case v.delivered != model.NoTime:
		v.status = model.Delivered
	case v.first != model.NoTime && (!o.two || v.second != model.NoTime):
		v.status = model.PickedUp
	case v.courier != "":
		v.status = model.Dispatched
	case v.cancelled != model.NoTime:
		v.status = model.Cancelled
	}
	return v
}

func seen(t *int64) int64 {
	if t == nil {
		return model.NoTime
	}
	return *t
}

// checkPast reads orders and the summary as of times spread over the day, and of
// the moments at which things happened, and compares them with the apps' record.
func (w *world) checkPast(end int64) error {
	times := []int64{0, end}
	for i := int64(1); i < 40; i++ {
		times = append(times, end*i/40)
	}
	// Moments at which something happened to some order.
	for i := 0; i < len(w.ids); i += max(len(w.ids)/40, 1) {
		for _, m := range w.orders[w.ids[i]].history {
			times = append(times, m.at, max(m.at-1, 0))
		}
	}
	for k, t := range times {
		if t > end {
			continue
		}
		q := url.Values{"as_of": {strconv.FormatInt(t, 10)}}
		if k < 45 {
			if err := w.checkSummary(t, q); err != nil {
				return err
			}
		}
		for i := k % 7; i < len(w.ids); i += max(len(w.ids)/25, 1) {
			o := w.orders[w.ids[i]]
			resp := w.engine.GetOrder("ops", o.id, q, nil)
			if o.placed > t {
				if resp.Status != 404 {
					return fmt.Errorf("order %s before it was placed, as of %d: %d", o.id, t, resp.Status)
				}
				continue
			}
			var v engine.OrderView
			if err := json.Unmarshal(resp.Body, &v); err != nil || resp.Status != 200 {
				return fmt.Errorf("order %s as of %d: %d %s", o.id, t, resp.Status, resp.Body)
			}
			courier := ""
			if v.CourierID != nil {
				courier = *v.CourierID
			}
			got := asApps{v.Status, courier, seen(v.DispatchedAt), seen(v.PickedUpAt), seen(v.SecondPickedUpAt),
				seen(v.DeliveredAt), seen(v.CancelledAt)}
			if want := o.at(t); got != want || v.ETA != nil {
				return fmt.Errorf("order %s as of %d: the service shows %+v, the apps recorded %+v (%+v)", o.id, t, got, want, o.history)
			}
		}
	}
	return nil
}

func (w *world) checkSummary(t int64, q url.Values) error {
	resp := w.engine.Summary("ops", q, nil)
	var s engine.SummaryView
	if err := json.Unmarshal(resp.Body, &s); err != nil || resp.Status != 200 {
		return fmt.Errorf("summary as of %d: %d %s", t, resp.Status, resp.Body)
	}
	want := engine.SummaryView{At: t}
	for _, o := range w.orders {
		if o.placed > t {
			continue
		}
		want.Accepted++
		v := o.at(t)
		switch {
		case v.cancelled != model.NoTime:
			want.Cancelled++
		case v.delivered != model.NoTime:
			want.Delivered++
			want.Value += model.DeliveredValue(o.price, o.promisedBy, v.delivered)
			restaurants := o.price * 70 / 100
			fee := w.fees[o.id]
			want.RestaurantTotal += restaurants
			want.CourierTotal += fee
			want.PlatformTotal += o.price - restaurants - fee
		case t > o.promisedBy+model.LateWindow:
			want.Value -= o.price / 2
		}
	}
	if s != want {
		return fmt.Errorf("summary as of %d: %+v, the apps recorded %+v", t, s, want)
	}
	return nil
}
