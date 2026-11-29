package api_test

import (
	"os"
	"strings"
	"testing"
)

// A document carrying another version label than the one it was exported with was
// not produced by any service, even when its content would read as that version.
func TestRelabelledDocumentsAreRefused(t *testing.T) {
	stage1, err := os.ReadFile("testdata/stage1-export.json")
	if err != nil {
		t.Fatal(err)
	}
	stage2, err := os.ReadFile("testdata/stage2-export.json")
	if err != nil {
		t.Fatal(err)
	}
	stage3, err := os.ReadFile("testdata/stage3-export.json")
	if err != nil {
		t.Fatal(err)
	}
	empty := newService(t)
	reset := newService(t)
	reset.reset(world)
	busy := newService(t)
	busy.progress()
	export := func(s *service) string {
		r := s.get("/_test/export", "")
		expect(t, r, 200, "")
		return r.raw
	}
	own := []string{export(empty), export(reset), export(busy)}

	target := newService(t)
	target.progress()
	before := target.snapshotReads()
	relabel := func(document, from, to string) string {
		out := strings.Replace(document, `"version":`+from, `"version":`+to, 1)
		if out == document {
			t.Fatalf("no version %s in %.80s", from, document)
		}
		return out
	}
	bad := []string{relabel(string(stage1), "2", "3"), relabel(string(stage1), "2", "4"), relabel(string(stage1), "2", "5"),
		relabel(string(stage1), "2", "1"), relabel(string(stage2), "3", "2"), relabel(string(stage2), "3", "4"),
		relabel(string(stage2), "3", "5"), relabel(string(stage3), "4", "2"), relabel(string(stage3), "4", "3"),
		relabel(string(stage3), "4", "5")}
	for _, document := range own {
		bad = append(bad, relabel(document, "5", "4"), relabel(document, "5", "3"), relabel(document, "5", "2"),
			relabel(document, "5", "6"))
	}
	for _, document := range bad {
		expect(t, target.do("POST", "/_test/import", "", "", document), 422, "validation_failed")
	}
	if after := target.snapshotReads(); after != before {
		t.Fatal("a refused import changed the state")
	}
	// The genuine documents of all four services import.
	for _, document := range append(own, string(stage1), string(stage2), string(stage3)) {
		if r := target.do("POST", "/_test/import", "", "", document); r.status != 204 {
			t.Fatalf("%d %s", r.status, r.raw)
		}
	}
}
