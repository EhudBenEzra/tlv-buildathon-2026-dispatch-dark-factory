package engine

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"

	"dispatch/internal/journal"
	"dispatch/internal/model"
)

// Engine is the service. All methods are safe for concurrent use.
//
// Durability: a method returns a response only after every state change that the
// response reflects is on stable storage. That holds for reads and refusals too,
// because they observe changes that other requests may still be writing.
type Engine struct {
	mu      sync.RWMutex
	st      *state
	policy  model.Policy
	journal *journal.Journal // nil for an engine that lives in memory only
	shadow  [][]model.Stop   // plans as last journalled
	// version counts the changes of the state. It rises under the write lock.
	version atomic.Uint64
	exports exportCache
}

// Open recovers the service from dir, creating an empty one on first start.
func Open(dir string, policy model.Policy) (*Engine, error) {
	var rep replayer
	j, err := journal.Open(dir, rep.frame)
	if err != nil {
		return nil, err
	}
	snap := rep.snap
	if j.Empty() {
		snap = emptySnapshot()
		frame, err := encodeFrame(frameSnapshot, snap)
		if err == nil {
			err = j.Replace(frame)
		}
		if err != nil {
			j.Close()
			return nil, fmt.Errorf("initialise journal: %w", err)
		}
	}
	st, err := buildState(snap)
	if err != nil {
		j.Close()
		return nil, fmt.Errorf("recovered state is invalid: %w", err)
	}
	e := &Engine{policy: policy, journal: j}
	e.install(st)
	return e, nil
}

// NewVolatile builds an engine without persistence, for simulations and tests.
func NewVolatile(policy model.Policy) *Engine {
	st, err := buildState(emptySnapshot())
	if err != nil {
		panic(err)
	}
	e := &Engine{policy: policy}
	e.install(st)
	return e
}

// Close flushes and closes the journal.
func (e *Engine) Close() error {
	if e.journal == nil {
		return nil
	}
	return e.journal.Close()
}

// install makes st the current state. The write lock must be held, or the engine
// not yet shared.
func (e *Engine) install(st *state) {
	e.st = st
	e.version.Add(1)
	e.shadow = make([][]model.Stop, len(st.world.Plan.Queues))
	for i, q := range st.world.Plan.Queues {
		e.shadow[i] = slices.Clone(q)
	}
}

// seq returns the journal position a response built now depends on. The lock must
// be held.
func (e *Engine) seq() uint64 {
	if e.journal == nil {
		return 0
	}
	return e.journal.Last()
}

func (e *Engine) wait(seq uint64) {
	if e.journal != nil {
		e.journal.Wait(seq)
	}
}

// persist journals the effects of a request. The write lock must be held.
func (e *Engine) persist(ch *changes, reply *idemRecord) {
	e.version.Add(1)
	st := e.st
	w := &st.world
	var rec record
	var dirty []int
	for i, q := range w.Plan.Queues {
		if !slices.Equal(q, e.shadow[i]) {
			e.shadow[i] = append(e.shadow[i][:0], q...)
			dirty = append(dirty, i)
		}
	}
	if e.journal == nil {
		return
	}
	rec.At = st.at
	rec.Reply = reply
	for _, i := range ch.orders {
		rec.Orders = append(rec.Orders, orderChange{i, w.Orders[i]})
	}
	for _, i := range ch.couriers {
		rec.Couriers = append(rec.Couriers, courierChange{i, w.Couriers[i]})
	}
	rec.Struck = ch.struck
	rec.Ledger = st.ledger[ch.ledger:]
	for _, i := range dirty {
		rec.Queues = append(rec.Queues, queueChange{i, e.shadow[i]})
	}
	if w.Plan.Stats.Total != ch.samples {
		s := w.Plan.Stats.Last()
		rec.Sample = &s
	}
	rec.Deadhead = w.Plan.Stats.Deadhead
	rec.Pressure = w.Plan.Stats.Pressure
	rec.Sharing = w.Plan.Stats.Sharing
	rec.Lag = w.Plan.Stats.Lag
	rec.Cancels = w.Plan.Stats.Cancels
	frame, err := encodeFrame(frameRecord, &rec)
	if err != nil {
		// The state has changed and cannot be recorded; recover from disk.
		log.Fatalf("engine: encode record: %v", err)
	}
	e.journal.Append(frame)
}
