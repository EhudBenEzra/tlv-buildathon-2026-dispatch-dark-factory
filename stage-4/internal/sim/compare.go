package sim

import (
	"fmt"
	"io"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"dispatch/internal/model"
)

func page(after string) url.Values {
	q := url.Values{"limit": {"200"}}
	if after != "" {
		q.Set("after", after)
	}
	return q
}

// Row compares two policies over the seeds of one scenario.
type Row struct {
	Scenario     Scenario
	Base, Ours   Result // sums over the seeds; MaxCall is the maximum
	WorstSeedGap float64
	Seeds        int
}

// Gap is the share of the distance between the baseline and delivering every
// order on time that the other result closes.
func Gap(base, ours Result) float64 {
	if base.Offered == base.Value {
		return 0
	}
	return float64(ours.Value-base.Value) / float64(base.Offered-base.Value)
}

func (r *Result) add(x Result) {
	r.Value += x.Value
	r.Offered += x.Offered
	r.Orders += x.Orders
	r.Accepted += x.Accepted
	r.Delivered += x.Delivered
	r.OnTime += x.OnTime
	r.Lost += x.Lost
	r.Shared += x.Shared
	r.Late += x.Late
	r.Cancelled += x.Cancelled
	r.Offline += x.Offline
	r.Returned += x.Returned
	r.Undone += x.Undone
	r.Requests += x.Requests
	r.MaxCall = max(r.MaxCall, x.MaxCall)
	r.TotalCall += x.TotalCall
}

// Compare plays every scenario with each seed under the baseline and under the
// policy built by ours.
func Compare(scenarios []Scenario, seeds []uint64, ours func() model.Policy) ([]Row, error) {
	type job struct{ s, k int }
	type pair struct {
		base, ours Result
		err        error
	}
	results := make([][]pair, len(scenarios))
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				day := scenarios[j.s].Generate(seeds[j.k])
				var p pair
				if p.base, p.err = Run(day, Baseline{}); p.err == nil {
					p.ours, p.err = Run(day, ours())
				}
				results[j.s][j.k] = p
			}
		}()
	}
	for s := range scenarios {
		results[s] = make([]pair, len(seeds))
		for k := range seeds {
			jobs <- job{s, k}
		}
	}
	close(jobs)
	wg.Wait()

	rows := make([]Row, len(scenarios))
	for s, list := range results {
		row := Row{Scenario: scenarios[s], Seeds: len(seeds), WorstSeedGap: 1}
		for k, p := range list {
			if p.err != nil {
				return nil, fmt.Errorf("%s seed %d: %w", scenarios[s].Name, seeds[k], p.err)
			}
			row.Base.add(p.base)
			row.Ours.add(p.ours)
			row.WorstSeedGap = min(row.WorstSeedGap, Gap(p.base, p.ours))
		}
		rows[s] = row
	}
	return rows, nil
}

// capacities describes the courier capacities of a scenario.
func (s Scenario) capacities() string {
	switch len(s.Seats) {
	case 0:
		return "1"
	case 1:
		return strconv.Itoa(s.Seats[0])
	default:
		return fmt.Sprintf("%d-%d", slices.Min(s.Seats), slices.Max(s.Seats))
	}
}

// Print writes the comparison as a Markdown table.
func Print(w io.Writer, rows []Row) {
	fmt.Fprintln(w, "| scenario | couriers / orders | capacity | seeds | starting policy value (% of offered) | planner value (% of offered) | gap closed | worst seed | accepted base→ours | on time base→ours | lost base→ours | shared deliveries base→ours | mean / max call |")
	fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	var gaps float64
	for _, r := range rows {
		b, o := r.Base, r.Ours
		share := func(x Result) string {
			return fmt.Sprintf("%d (%.1f%%)", x.Value/int64(r.Seeds), 100*float64(x.Value)/float64(x.Offered))
		}
		gaps += Gap(b, o)
		fmt.Fprintf(w, "| %s | %d / %d | %s | %d | %s | %s | %+.1f%% | %+.1f%% | %d→%d | %d→%d | %d→%d | %d→%d | %s / %s |\n",
			r.Scenario.Name, r.Scenario.Couriers, r.Scenario.Orders, r.Scenario.capacities(), r.Seeds, share(b), share(o),
			100*Gap(b, o), 100*r.WorstSeedGap, b.Accepted/r.Seeds, o.Accepted/r.Seeds, b.OnTime/r.Seeds, o.OnTime/r.Seeds,
			b.Lost/r.Seeds, o.Lost/r.Seeds, b.Shared/r.Seeds, o.Shared/r.Seeds,
			(o.TotalCall / time.Duration(max(o.Requests, 1))).Round(time.Microsecond), o.MaxCall.Round(100*time.Microsecond))
	}
	fmt.Fprintf(w, "\nMean gap closed over scenarios: %+.2f%%\n", 100*gaps/float64(len(rows)))
}

// PrintBrief writes one line per scenario: the share of the baseline's distance
// to delivering everything on time that was closed, over all seeds and on the
// worst of them, and the value gained over the baseline.
func PrintBrief(w io.Writer, rows []Row) {
	var gaps, gains float64
	for _, r := range rows {
		gain := float64(r.Ours.Value-r.Base.Value) / float64(max(r.Ours.Offered, 1))
		gaps += Gap(r.Base, r.Ours)
		gains += gain
		fmt.Fprintf(w, "%-26s gap %+7.1f%%  worst %+7.1f%%  gain %+6.2f%% of offered  cancelled %d/%d\n",
			r.Scenario.Name, 100*Gap(r.Base, r.Ours), 100*r.WorstSeedGap, 100*gain,
			r.Base.Cancelled/r.Seeds, r.Ours.Cancelled/r.Seeds)
	}
	n := float64(max(len(rows), 1))
	fmt.Fprintf(w, "mean gap %+.2f%%  mean gain %+.3f%% of offered\n", 100*gaps/n, 100*gains/n)
}
