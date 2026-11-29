package engine

import (
	"encoding/json"
	"errors"
	"slices"

	"dispatch/internal/model"
)

// Journal frame kinds, the first byte of every frame.
const (
	frameSnapshot = 'S'
	frameRecord   = 'R'
)

// record is the effect of one request: the new value of everything it changed.
// Replaying records on top of a snapshot needs no business logic, so a restart
// cannot decide anything differently from the original execution.
type record struct {
	At       int64           `json:"at"`
	Orders   []orderChange   `json:"orders,omitempty"`
	Couriers []courierChange `json:"couriers,omitempty"`
	// Struck names the orders whose ledger entries were removed; Ledger holds
	// the entries added.
	Struck   []string            `json:"struck,omitempty"`
	Ledger   []model.LedgerEntry `json:"ledger,omitempty"`
	Queues   []queueChange       `json:"queues,omitempty"`
	Sample   *model.Sample       `json:"sample,omitempty"`
	Deadhead int64               `json:"deadhead,omitempty"`
	Pressure int64               `json:"pressure,omitempty"`
	Sharing  int64               `json:"sharing,omitempty"`
	Lag      int64               `json:"lag,omitempty"`
	Cancels  int64               `json:"cancels,omitempty"`
	Reply    *idemRecord         `json:"reply"`
}

type orderChange struct {
	Index int         `json:"i"`
	Order model.Order `json:"o"`
}

type courierChange struct {
	Index   int           `json:"i"`
	Courier model.Courier `json:"c"`
}

type queueChange struct {
	Courier int          `json:"c"`
	Queue   []model.Stop `json:"q"`
}

func encodeFrame(kind byte, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append([]byte{kind}, data...), nil
}

// replayer rebuilds a snapshot from the frames of a journal.
type replayer struct{ snap *snapshot }

func (r *replayer) frame(payload []byte) error {
	switch {
	case payload[0] == frameSnapshot && r.snap == nil:
		r.snap = &snapshot{}
		return json.Unmarshal(payload[1:], r.snap)
	case payload[0] == frameRecord && r.snap != nil:
		var rec record
		if err := json.Unmarshal(payload[1:], &rec); err != nil {
			return err
		}
		return r.apply(&rec)
	default:
		return errors.New("unexpected frame")
	}
}

func (r *replayer) apply(rec *record) error {
	s := r.snap
	s.At = rec.At
	for _, c := range rec.Orders {
		switch {
		case c.Index == len(s.Orders):
			s.Orders = append(s.Orders, c.Order)
		case c.Index >= 0 && c.Index < len(s.Orders):
			s.Orders[c.Index] = c.Order
		default:
			return errors.New("order change out of range")
		}
	}
	for _, c := range rec.Couriers {
		if c.Index < 0 || c.Index >= len(s.Couriers) {
			return errors.New("courier change out of range")
		}
		s.Couriers[c.Index] = c.Courier
	}
	for _, id := range rec.Struck {
		at := slices.IndexFunc(s.Ledger, func(e model.LedgerEntry) bool { return e.OrderID == id })
		if at < 0 {
			return errors.New("a struck ledger entry is missing")
		}
		s.Ledger = slices.Delete(s.Ledger, at, at+1)
	}
	s.Ledger = append(s.Ledger, rec.Ledger...)
	for _, c := range rec.Queues {
		if c.Courier < 0 || c.Courier >= len(s.Couriers) {
			return errors.New("queue change out of range")
		}
		for len(s.Plan.Queues) < len(s.Couriers) {
			s.Plan.Queues = append(s.Plan.Queues, nil)
		}
		s.Plan.Queues[c.Courier] = c.Queue
	}
	if rec.Sample != nil {
		s.Plan.Stats.Add(*rec.Sample)
	}
	s.Plan.Stats.Deadhead = rec.Deadhead
	s.Plan.Stats.Pressure = rec.Pressure
	s.Plan.Stats.Sharing = rec.Sharing
	s.Plan.Stats.Lag = rec.Lag
	s.Plan.Stats.Cancels = rec.Cancels
	if rec.Reply != nil {
		s.Replies = append(s.Replies, rec.Reply)
	}
	return nil
}

// changes collects what a request modifies so that it can be journalled.
type changes struct {
	orders   []int
	couriers []int
	ledger   int      // entries that were in the ledger before the request and still are
	struck   []string // orders whose entries were removed from it
	samples  int64
}

func (c *changes) order(i int) {
	if !slices.Contains(c.orders, i) {
		c.orders = append(c.orders, i)
	}
}

func (c *changes) courier(i int) {
	if !slices.Contains(c.couriers, i) {
		c.couriers = append(c.couriers, i)
	}
}
