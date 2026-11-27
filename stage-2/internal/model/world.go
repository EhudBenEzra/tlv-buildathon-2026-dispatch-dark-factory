package model

// World is the part of the service state that a dispatch policy reads, together
// with the policy's own persistent plan.
type World struct {
	Restaurants []Restaurant // sorted by id
	Couriers    []Courier    // sorted by id, so a lower index is a lower courier_id
	Orders      []Order      // creation order, which is also (placed_at, id) order
	Pending     []int        // indices of accepted, undispatched orders, ascending
	Plan        Plan
}

// Plan is the persistent state of a dispatch policy. It is journalled and exported
// with the rest of the state so that a restarted or imported service decides
// exactly as the original one would have.
type Plan struct {
	// Queues holds, per courier, the order indices the policy intends to give that
	// courier next. A queue is only an intention: nothing is dispatched by it.
	Queues [][]int `json:"queues"`
	Stats  Stats   `json:"stats"`
}

// SampleCap bounds the demand history.
const SampleCap = 512

// Sample describes one offered order, accepted or refused.
type Sample struct {
	At    int64 `json:"at"`
	Price int64 `json:"price"`
	Work  int64 `json:"work"` // estimated courier seconds the order needs
}

// Stats is the demand history a policy keeps.
type Stats struct {
	Samples  []Sample `json:"samples"`  // ring buffer of at most SampleCap entries
	Total    int64    `json:"total"`    // number of samples ever added
	Deadhead int64    `json:"deadhead"` // moving average of unproductive seconds per job
	Pressure int64    `json:"pressure"` // policy-defined load signal, in millionths
}

// Add appends a sample, overwriting the oldest one once the ring is full.
func (s *Stats) Add(x Sample) {
	if len(s.Samples) < SampleCap {
		s.Samples = append(s.Samples, x)
	} else {
		s.Samples[s.Total%SampleCap] = x
	}
	s.Total++
}

// Last returns the most recently added sample. It must only be called when Total > 0.
func (s *Stats) Last() Sample {
	return s.Samples[(s.Total-1)%SampleCap]
}

// Assignment gives one order to one courier.
type Assignment struct {
	Courier int
	Order   int
}

// Trigger says which kind of request gives the policy the chance to dispatch.
type Trigger int

// Triggers.
const (
	OnPlace Trigger = iota
	OnReport
	OnTick
)

// Policy decides which orders are accepted and which courier carries which order
// when. Implementations must be deterministic functions of the World and the
// arguments.
type Policy interface {
	// Admit decides on a new order stored at w.Orders[idx] and not yet pending.
	// A policy that returns false may record demand statistics but must leave the
	// queues untouched.
	Admit(w *World, now int64, idx int) bool
	// Dispatch returns the assignments to issue at time now.
	Dispatch(w *World, now int64, trigger Trigger) []Assignment
}
