package sim

import (
	"fmt"
	"slices"

	"dispatch/internal/engine"
)

// A day may be played against the services of several stages in turn, moving from
// one to the next in the middle of it. The apps use only what the service they
// are talking to knows: nothing is scheduled and no report is late before stage
// 3, and nothing is cancelled, taken back or ordered from two restaurants, and no
// courier goes offline, before stage 4.

// Move is the passage of a day to another service.
type Move struct {
	Service Service
	Stage   int // the stage whose service it is
	// From is when the day moves: at the first tick from then on at which couriers
	// are on their way to pickups and to drop-offs and orders wait for dispatch,
	// or an hour later if there is no such tick.
	From int64
	// Enter, if set, does the moving, before any app talks to the new service.
	Enter func(Probe) error
	// TakeBack has every courier app take back its last report as soon as the day
	// has moved, where that report was of a stop and not the courier's first: the
	// documents of earlier services do not hold where a courier set out from for
	// its first one.
	TakeBack bool
}

// CourierState is what a courier app knows.
type CourierState struct {
	ID, Token string
	Route     []engine.StopView
	Reported  int64 // the at of its last report, 0 before its first
}

// Probe is what the apps know at some moment of a day.
type Probe struct {
	Now, Highest int64
	Couriers     []CourierState
	// ETA is when the apps expect each order under way to arrive.
	ETA map[string]int64
}

// Course is how a day is to be played.
type Course struct {
	Stage int // of the service the day begins with
	Moves []Move
	// Ticked, if set, is called after every tick with the stage in force.
	Ticked func(stage int, at int64) error
	// Verify is as for RunChecked.
	Verify int
}

// RunCourse plays a day along a course.
func RunCourse(day Day, service Service, course Course) (Result, error) {
	return play(day, service, course)
}

func (w *world) probe() Probe {
	p := Probe{Now: w.now, Highest: w.highest, ETA: map[string]int64{}}
	for _, c := range w.couriers {
		p.Couriers = append(p.Couriers, CourierState{c.id, c.token, slices.Clone(c.route), c.reported})
		for id, at := range w.estimate(c) {
			p.ETA[id] = at
		}
	}
	return p
}

// midway reports whether couriers are under way to pickups and to drop-offs and
// some orders wait for dispatch.
func (w *world) midway() bool {
	var pickup, dropoff bool
	for _, c := range w.couriers {
		if len(c.route) > 0 {
			if c.route[0].Action == engine.ActionDropoff {
				dropoff = true
			} else {
				pickup = true
			}
		}
	}
	return pickup && dropoff && len(w.waiting) > 0
}

// move passes the day on to the next service if it is time.
func (w *world) move(at int64) error {
	if len(w.moves) == 0 || at < w.moves[0].From || at < w.moves[0].From+3600 && !w.midway() {
		return nil
	}
	next := w.moves[0]
	w.moves = w.moves[1:]
	if next.Enter != nil {
		if err := next.Enter(w.probe()); err != nil {
			return fmt.Errorf("at %d: moving to stage %d: %w", at, next.Stage, err)
		}
	}
	w.engine, w.stage = next.Service, next.Stage
	if !next.TakeBack {
		return nil
	}
	for ci, c := range w.couriers {
		if c.last == nil || c.reports < 2 {
			continue
		}
		c.taking = c.last
		if err := w.takeBack(ci, w.highest); err != nil {
			return fmt.Errorf("taking back a report made before the move: %w", err)
		}
		w.result.UndoneAcross++
	}
	return nil
}
