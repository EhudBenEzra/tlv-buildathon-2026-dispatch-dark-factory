// Command daysim plays generated days under the starting policy of the
// specification and under the planner, and prints the comparison. Every response
// is checked against the dispatch, route and payment rules.
//
//	go run ./cmd/daysim -seeds 5
//	go run ./cmd/daysim -suite disruptions -seeds 5
//	go run ./cmd/daysim -seeds 3 -only full -set Alpha=1.2,Lead=60
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"

	"dispatch/internal/model"
	"dispatch/internal/planner"
	"dispatch/internal/sim"
)

func main() {
	seeds := flag.Int("seeds", 3, "days per scenario")
	first := flag.Uint64("first", 1, "first seed")
	only := flag.String("only", "", "run only scenarios whose name contains one of these comma separated parts")
	set := flag.String("set", "", "override planner parameters, e.g. Alpha=1.2,Lead=60")
	suite := flag.String("suite", "plain", "plain, holdout, conditions, unseen, disruptions or disruptions-unseen")
	with := flag.String("with", "", "override fields of every scenario, e.g. Cancels=0,Two=0.5")
	brief := flag.Bool("brief", false, "one line per scenario")
	flag.Parse()

	params := planner.Default()
	if err := override(&params, *set); err != nil {
		log.Fatal(err)
	}
	suites := map[string]func() []sim.Scenario{
		"plain": sim.Scenarios, "holdout": sim.Holdout, "conditions": sim.Conditions, "unseen": sim.Unseen,
		"disruptions": sim.Disruptions, "disruptions-unseen": sim.DisruptionsUnseen,
	}
	pick, ok := suites[*suite]
	if !ok {
		log.Fatalf("unknown suite %q", *suite)
	}
	all := pick()
	var scenarios []sim.Scenario
	for _, s := range all {
		for _, part := range strings.Split(*only, ",") {
			if strings.Contains(s.Name, part) {
				scenarios = append(scenarios, s)
				break
			}
		}
	}
	for i := range scenarios {
		if err := override(&scenarios[i], *with); err != nil {
			log.Fatal(err)
		}
	}
	list := make([]uint64, *seeds)
	for i := range list {
		list[i] = *first + uint64(i)
	}
	rows, err := sim.Compare(scenarios, list, func() model.Policy { return planner.New(params) })
	if err != nil {
		log.Fatal(err)
	}
	if *brief {
		sim.PrintBrief(os.Stdout, rows)
		return
	}
	sim.Print(os.Stdout, rows)
}

// override sets fields of the struct p points to from name=value pairs.
func override(p any, spec string) error {
	if spec == "" {
		return nil
	}
	v := reflect.ValueOf(p).Elem()
	for _, item := range strings.Split(spec, ",") {
		name, value, _ := strings.Cut(item, "=")
		f := v.FieldByName(name)
		if !f.IsValid() {
			return fmt.Errorf("unknown field %q", name)
		}
		var err error
		switch f.Kind() {
		case reflect.String:
			f.SetString(value)
		case reflect.Float64:
			var x float64
			x, err = strconv.ParseFloat(value, 64)
			f.SetFloat(x)
		case reflect.Bool:
			var x bool
			x, err = strconv.ParseBool(value)
			f.SetBool(x)
		default:
			var x int64
			x, err = strconv.ParseInt(value, 10, 64)
			f.SetInt(x)
		}
		if err != nil {
			return fmt.Errorf("parameter %s: %w", name, err)
		}
	}
	return nil
}
