package journal

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func open(t *testing.T, dir string) (*Journal, []string) {
	t.Helper()
	var frames []string
	j, err := Open(dir, func(p []byte) error {
		frames = append(frames, string(p))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return j, frames
}

func TestAppendAndReplay(t *testing.T) {
	dir := t.TempDir()
	j, frames := open(t, dir)
	if !j.Empty() || len(frames) != 0 {
		t.Fatal("new journal is not empty")
	}
	if err := j.Replace([]byte("snapshot")); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	want := []string{"snapshot"}
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			frame := fmt.Sprintf("frame %d", i)
			seq := j.Append([]byte(frame))
			want = append(want, frame)
			mu.Unlock()
			j.Wait(seq)
		}()
	}
	wg.Wait()
	// No Close: whatever Wait confirmed must already be in the file.
	_, got := open(t, dir)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed %d frames, want %d", len(got), len(want))
	}
}

func TestTornTailIsDiscarded(t *testing.T) {
	dir := t.TempDir()
	j, _ := open(t, dir)
	if err := j.Replace([]byte("snapshot")); err != nil {
		t.Fatal(err)
	}
	j.Wait(j.Append([]byte("kept")))
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Strip the preallocated zeros to get at the end of the log.
	whole := data[:len(appendFrame(appendFrame(nil, []byte("snapshot")), []byte("kept")))]
	next := appendFrame(nil, []byte("torn frame"))
	// A later frame that survived although an earlier one of the same write did
	// not, must not come back once the gap is overwritten.
	ghost := appendFrame(appendFrame(nil, []byte("lost!")), []byte("ghost"))
	ghost[headerSize]++
	broken := append([]byte(nil), next...)
	broken[len(broken)-1]++
	for _, tail := range [][]byte{next[:3], next[:8], next[:len(next)-1], broken, make([]byte, 64), ghost} {
		if err := os.WriteFile(path, append(append([]byte(nil), whole...), tail...), 0o600); err != nil {
			t.Fatal(err)
		}
		j, got := open(t, dir)
		if !reflect.DeepEqual(got, []string{"snapshot", "kept"}) {
			t.Fatal(got)
		}
		j.Wait(j.Append([]byte("after")))
		j.Close()
		j, got = open(t, dir)
		j.Close()
		if !reflect.DeepEqual(got, []string{"snapshot", "kept", "after"}) {
			t.Fatal(got)
		}
	}
}

func TestReplaceDropsHistoryAndStaleTemporary(t *testing.T) {
	dir := t.TempDir()
	j, _ := open(t, dir)
	for _, s := range []string{"one", "two"} {
		if err := j.Replace([]byte(s)); err != nil {
			t.Fatal(err)
		}
		j.Append([]byte(s + " record"))
	}
	j.Close()
	// A crash in the middle of a later replacement leaves only a temporary file.
	if err := os.WriteFile(filepath.Join(dir, tempName), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, got := open(t, dir)
	defer j.Close()
	if !reflect.DeepEqual(got, []string{"two", "two record"}) {
		t.Fatal(got)
	}
}

func TestDamagedSnapshotIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, func([]byte) error { return nil }); err == nil {
		t.Fatal("opened a damaged journal")
	}
}

func TestGrowsBeyondOneChunk(t *testing.T) {
	dir := t.TempDir()
	j, _ := open(t, dir)
	if err := j.Replace([]byte("snapshot")); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", chunk/3)
	for range 8 {
		j.Wait(j.Append([]byte(big)))
	}
	j.Close()
	j, got := open(t, dir)
	defer j.Close()
	if len(got) != 9 || got[8] != big {
		t.Fatalf("replayed %d frames", len(got))
	}
}
