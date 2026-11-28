package model

import (
	"errors"
	"fmt"
	"slices"
	"sort"
)

// Bounds of a traffic table's seconds per block.
const (
	MinSecondsPerBlock = 5
	MaxSecondsPerBlock = 120
)

// denseLimit bounds the times for which the rate is looked up in a flat table.
const denseLimit = 1 << 18

// Rate is one entry of a traffic table: how many seconds a block takes from a
// time on.
type Rate struct {
	From            int64 `json:"from"`
	SecondsPerBlock int64 `json:"seconds_per_block"`
}

// Traffic says how long travel takes by time of day. The zero value is a day on
// which a block takes SecondsBlock throughout. It is immutable.
type Traffic struct {
	table   []Rate
	dense   []uint8 // the rate by time, for times below its length
	fastest int64   // smallest rate of the table
}

// NewTraffic checks a table and builds the traffic it describes. A nil table
// means there is none.
func NewTraffic(table []Rate) (Traffic, error) {
	if table == nil {
		return Traffic{}, nil
	}
	if len(table) == 0 {
		return Traffic{}, errors.New("traffic needs at least one entry")
	}
	if table[0].From != 0 {
		return Traffic{}, errors.New("the first traffic entry must be from 0")
	}
	t := Traffic{table: slices.Clone(table), fastest: MaxSecondsPerBlock}
	for i, r := range t.table {
		if r.SecondsPerBlock < MinSecondsPerBlock || r.SecondsPerBlock > MaxSecondsPerBlock {
			return Traffic{}, fmt.Errorf("seconds_per_block must be from %d to %d", MinSecondsPerBlock, MaxSecondsPerBlock)
		}
		if i > 0 && r.From <= t.table[i-1].From || r.From > MaxTime {
			return Traffic{}, errors.New("traffic times must rise from entry to entry")
		}
		t.fastest = min(t.fastest, r.SecondsPerBlock)
	}
	// Short tables are searched quickly; long ones get a flat table, so that a
	// lookup costs the same however finely the day is divided.
	if last := t.table[len(t.table)-1].From; len(t.table) > 8 && last <= denseLimit {
		t.dense = make([]uint8, last)
		for i := 0; i+1 < len(t.table); i++ {
			for at := t.table[i].From; at < t.table[i+1].From; at++ {
				t.dense[at] = uint8(t.table[i].SecondsPerBlock)
			}
		}
	}
	return t, nil
}

// Table returns the entries, nil when there is no table. It must not be modified.
func (t *Traffic) Table() []Rate { return t.table }

// Rate is the seconds a block takes for a courier leaving at time at: that of the
// last entry whose from is at most at.
func (t *Traffic) Rate(at int64) int64 {
	n := len(t.table)
	if n == 0 {
		return SecondsBlock
	}
	if last := &t.table[n-1]; at >= last.From {
		return last.SecondsPerBlock
	}
	if at >= 0 && at < int64(len(t.dense)) {
		return int64(t.dense[at])
	}
	i := sort.Search(n, func(i int) bool { return t.table[i].From > at })
	return t.table[max(i-1, 0)].SecondsPerBlock
}

// Fastest is the smallest rate of the day.
func (t *Traffic) Fastest() int64 {
	if len(t.table) == 0 {
		return SecondsBlock
	}
	return t.fastest
}

// Travel is the travel time in seconds from one location to another for a courier
// leaving at time at. The whole trip takes the rate in force when it starts.
func (t *Traffic) Travel(a, b Location, at int64) int64 { return t.Rate(at) * Blocks(a, b) }
