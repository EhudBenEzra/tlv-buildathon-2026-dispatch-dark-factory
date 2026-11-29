package model

// World is the part of the service state that a dispatch policy reads, together
// with the policy's own persistent plan.
type World struct {
	Restaurants []Restaurant // sorted by id
	Couriers    []Courier    // sorted by id, so a lower index is a lower courier_id
	Orders      []Order      // creation order, which is also (placed_at, id) order
	Pending     []int        // indices of accepted, undispatched orders, ascending
	Traffic     Traffic      // how long travel takes by time of day
	Plan        Plan
}

// Plan is the persistent state of a dispatch policy. It is journalled and exported
// with the rest of the state so that a restarted or imported service decides
// exactly as the original one would have.
type Plan struct {
	// Queues holds, per courier, the stops the policy intends it to make, in
	// order: those of its route interleaved with those of orders it means to
	// dispatch to it later. A plan is only an intention. Dispatches and routes
	// change nothing until the policy returns them.
	Queues [][]Stop `json:"queues"`
	Stats  Stats    `json:"stats"`
}

// SampleCap bounds the demand history.
const SampleCap = 512

// Sample describes one offered order, accepted or refused.
type Sample struct {
	At    int64 `json:"at"`
	Price int64 `json:"price"`
	Work  int64 `json:"work"` // courier seconds the order would take on its own
}

// Stats is the demand history a policy keeps.
type Stats struct {
	Samples  []Sample `json:"samples"`  // ring buffer of at most SampleCap entries
	Total    int64    `json:"total"`    // number of samples ever added
	Deadhead int64    `json:"deadhead"` // moving average of unproductive seconds per job
	Pressure int64    `json:"pressure"` // policy-defined load signal, in millionths
	Sharing  int64    `json:"sharing"`  // courier time an order adds relative to its own, in millionths
	// Lag is a moving average of the seconds a courier waits at a stop for its
	// report to get through, in 1/1024 s.
	Lag int64 `json:"lag,omitempty"`
	// Cancels counts the orders customers have cancelled.
	Cancels int64 `json:"cancels,omitempty"`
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

// Route replaces a courier's route.
type Route struct {
	Courier int
	Stops   []Stop
}

// Decision is what a policy does at one dispatch opportunity. The routes apply
// after the dispatches, each of which adds the order's two stops to the end of
// its courier's route.
type Decision struct {
	Dispatches []Assignment
	Routes     []Route
}

// Trigger says which kind of request gives the policy the chance to dispatch.
type Trigger int

// Triggers.
const (
	OnPlace Trigger = iota
	OnReport
	OnTick
	OnCancel
)

// Change is something that happened to the world which a policy's plan has to
// follow before the policy is next asked to dispatch.
type Change struct {
	Cancelled int // the order that was cancelled, NoIndex if none was
	// Courier went offline, or took back its last report, and NoIndex otherwise.
	Courier  int
	Returned []int // orders the courier held that went back to placed
	// TakenBack is the stop whose report the courier took back: it is on its way
	// there again. It is nil when the courier went offline.
	TakenBack *Stop
}

// Policy decides which orders are accepted, which courier carries which order and
// in which sequence. Implementations must be deterministic functions of the World
// and the arguments.
type Policy interface {
	// Admit decides on a new order stored at w.Orders[idx] and not yet pending.
	// A policy that returns false may record demand statistics but must leave the
	// queues untouched.
	Admit(w *World, now int64, idx int) bool
	// Revise adjusts the plan to a change, already applied to the world.
	Revise(w *World, now int64, change Change)
	// Dispatch returns what to do at time now, the highest accepted at. reporter
	// is the courier whose report is being answered, and may have its whole route
	// reordered; it is NoIndex for other requests. Any other courier with a route
	// is on its way and keeps its next stop. Only a courier on shift at now and
	// not offline may be given an order.
	Dispatch(w *World, now int64, trigger Trigger, reporter int) Decision
}
