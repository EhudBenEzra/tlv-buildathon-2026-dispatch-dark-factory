package sim

import (
	"math/rand/v2"

	"dispatch/internal/model"
)

// trafficProfile builds the traffic table of a day of the given length:
//
//	""         no table
//	"rush"     slow lunch and evening hours
//	"heavy"    slow all day, crawling at the peaks
//	"quick"    faster than usual, very fast at night
//	"ramp"     steadily slower as the day goes on
//	"minutely" a new random rate every minute
//	"secondly" a new rate every second of the day, the longest table of use
func trafficProfile(name string, day int64, seed uint64) []model.Rate {
	at := func(share float64) int64 { return int64(share * float64(day)) }
	switch name {
	case "":
		return nil
	case "rush":
		return []model.Rate{{From: 0, SecondsPerBlock: 20}, {From: at(0.25), SecondsPerBlock: 32},
			{From: at(0.4), SecondsPerBlock: 18}, {From: at(0.65), SecondsPerBlock: 36},
			{From: at(0.85), SecondsPerBlock: 20}}
	case "heavy":
		return []model.Rate{{From: 0, SecondsPerBlock: 30}, {From: at(0.25), SecondsPerBlock: 55},
			{From: at(0.45), SecondsPerBlock: 35}, {From: at(0.7), SecondsPerBlock: 60},
			{From: at(0.9), SecondsPerBlock: 28}}
	case "quick":
		return []model.Rate{{From: 0, SecondsPerBlock: 8}, {From: at(0.2), SecondsPerBlock: 14},
			{From: at(0.8), SecondsPerBlock: 6}}
	case "ramp":
		var out []model.Rate
		for i := range 10 {
			out = append(out, model.Rate{From: at(float64(i) / 10), SecondsPerBlock: int64(12 + 4*i)})
		}
		return out
	case "minutely":
		r := rand.New(rand.NewPCG(seed, 0x1000193))
		var out []model.Rate
		for t := int64(0); t < day+7200; t += 60 {
			out = append(out, model.Rate{From: t, SecondsPerBlock: int64(10 + r.IntN(31))})
		}
		return out
	case "secondly":
		var out []model.Rate
		for t := range day + 7200 {
			out = append(out, model.Rate{From: t, SecondsPerBlock: 10 + (t/600+t%7)%25})
		}
		return out
	default:
		panic("unknown traffic profile " + name)
	}
}

// shiftOf gives courier i of n its shift in a day of the given length:
//
//	""          no shifts
//	"halves"    an early and a late half that overlap around the middle
//	"staggered" long shifts that start one after another over the morning
//	"short"     four-hour or shorter shifts spread over the whole day
//	"peaks"     a third works all day, the others only around the two peaks
//	"mixed"     some without a shift, the rest random
//	"gap"       two shifts with nobody on duty for a while between them
func shiftOf(pattern string, i, n int, day int64, r *rand.Rand) *model.Shift {
	at := func(share float64) int64 { return int64(share * float64(day)) }
	// The last shift lasts long enough for the day's last orders.
	closing := day + 7200
	span := func(from, to int64) *model.Shift { return &model.Shift{Start: from, End: max(to, from+1)} }
	switch pattern {
	case "":
		return nil
	case "halves":
		if i%2 == 0 {
			return span(0, at(0.55))
		}
		return span(at(0.45), closing)
	case "staggered":
		start := at(0.4 * float64(i) / float64(max(n-1, 1)))
		end := start + at(0.6)
		if i == n-1 {
			end = closing
		}
		return span(start, end)
	case "short":
		length := min(at(0.34), 4*3600)
		slots := 6
		start := at(float64(i%slots) / float64(slots) * 0.9)
		if i%slots == slots-1 {
			return span(start, closing)
		}
		return span(start, start+length)
	case "peaks":
		switch i % 3 {
		case 0:
			return span(0, closing)
		case 1:
			return span(at(0.18), at(0.45))
		default:
			return span(at(0.62), at(0.9))
		}
	case "mixed":
		if r.IntN(3) == 0 {
			return nil
		}
		start := at(r.Float64() * 0.6)
		return span(start, start+at(0.25+r.Float64()*0.5))
	case "gap":
		if i%2 == 0 {
			return span(at(0.03), at(0.45))
		}
		return span(at(0.55), closing)
	default:
		panic("unknown shift pattern " + pattern)
	}
}
