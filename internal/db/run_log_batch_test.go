package db

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// appendLines writes n lines "<prefix> 1".."<prefix> n" to a run and returns
// their ids in insertion order.
func appendLines(t *testing.T, d *DB, runID int64, prefix string, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		id, err := d.AppendRunLog(context.Background(), RunLogEntry{RunID: runID, Level: "info", Message: fmt.Sprintf("%s %d", prefix, i)})
		if err != nil {
			t.Fatalf("append: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

func entryIDs(entries []RunLogEntry) []int64 {
	out := make([]int64, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return out
}

func TestTailRunLogEntriesForRuns(t *testing.T) {
	d := openRunLogTestDB(t)
	a := seedRun(t, d, "a")
	b := seedRun(t, d, "b")
	empty := seedRun(t, d, "empty")
	// Interleave so each run's lines are not contiguous ids.
	aIDs := appendLines(t, d, a, "a", 2)
	bIDs := appendLines(t, d, b, "b", 4)
	aIDs = append(aIDs, appendLines(t, d, a, "a-late", 2)...)

	got, remaining, err := d.TailRunLogEntriesForRuns(context.Background(), []int64{a, b, empty, 999999}, 3, 1000)
	if err != nil {
		t.Fatalf("TailRunLogEntriesForRuns: %v", err)
	}
	if _, ok := got[999999]; ok {
		t.Error("unknown run 999999 is in the result; want it dropped")
	}
	if len(remaining) != 0 {
		t.Errorf("remaining = %v, want none under the line cap", remaining)
	}
	if e, ok := got[empty]; !ok || len(e) != 0 {
		t.Errorf("run with no lines = %v (present %v), want present and empty", e, ok)
	}
	// Each run's newest 3 lines, oldest-first.
	if want := aIDs[1:]; !reflect.DeepEqual(entryIDs(got[a]), want) {
		t.Errorf("run a ids = %v, want %v", entryIDs(got[a]), want)
	}
	if want := bIDs[1:]; !reflect.DeepEqual(entryIDs(got[b]), want) {
		t.Errorf("run b ids = %v, want %v", entryIDs(got[b]), want)
	}
	if last := got[a][len(got[a])-1]; last.Message != "a-late 2" || last.RunID != a {
		t.Errorf("run a last line = %+v, want a-late 2 of run %d", last, a)
	}
	// Same rows, field for field, as the single-run tail.
	single, err := d.TailRunLogEntries(context.Background(), b, 3)
	if err != nil {
		t.Fatalf("TailRunLogEntries: %v", err)
	}
	if !reflect.DeepEqual(got[b], single) {
		t.Errorf("batch tail of run b = %+v, want the single-run tail %+v", got[b], single)
	}
	if len(got) != 3 {
		t.Errorf("got %d runs, want 3", len(got))
	}
}

func TestTailRunLogEntriesForRunsClampsLimitAndEmptyInput(t *testing.T) {
	d := openRunLogTestDB(t)
	run := seedRun(t, d, "clamp")
	ids := appendLines(t, d, run, "line", 3)

	got, _, err := d.TailRunLogEntriesForRuns(context.Background(), []int64{run}, 0, 1000)
	if err != nil {
		t.Fatalf("limit 0: %v", err)
	}
	if want := ids[2:]; !reflect.DeepEqual(entryIDs(got[run]), want) {
		t.Errorf("limit 0 clamps to 1: ids = %v, want %v", entryIDs(got[run]), want)
	}

	got, _, err = d.TailRunLogEntriesForRuns(context.Background(), nil, 10, 1000)
	if err != nil || len(got) != 0 {
		t.Errorf("no ids = %v, %v; want empty map, nil", got, err)
	}
}

func TestTailRunLogEntriesForRunsHonoursContext(t *testing.T) {
	d := openRunLogTestDB(t)
	run := seedRun(t, d, "ctx")
	appendLines(t, d, run, "line", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := d.TailRunLogEntriesForRuns(ctx, []int64{run}, 10, 1000); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: err = %v, want context.Canceled", err)
	}
}

// The batch stops adding whole runs once their lines would pass maxLines and
// names the runs left out, so the caller can ask for them next (#915).
func TestTailRunLogEntriesForRunsCapsTotalLines(t *testing.T) {
	d := openRunLogTestDB(t)
	a := seedRun(t, d, "a")
	empty := seedRun(t, d, "empty")
	b := seedRun(t, d, "b")
	c := seedRun(t, d, "c")
	for _, run := range []int64{a, b, c} {
		appendLines(t, d, run, "line", 4)
	}

	got, remaining, err := d.TailRunLogEntriesForRuns(context.Background(), []int64{c, b, empty, a, 999999}, 3, 7)
	if err != nil {
		t.Fatalf("TailRunLogEntriesForRuns: %v", err)
	}
	if len(got[a]) != 3 || len(got[b]) != 3 {
		t.Errorf("runs a and b = %d and %d lines, want 3 each", len(got[a]), len(got[b]))
	}
	if e, ok := got[empty]; !ok || len(e) != 0 {
		t.Errorf("empty run = %v (present %v), want present and empty", e, ok)
	}
	if _, ok := got[c]; ok {
		t.Errorf("run c is in the result past the cap")
	}
	if !reflect.DeepEqual(remaining, []int64{c}) {
		t.Errorf("remaining = %v, want [%d]", remaining, c)
	}

	// A cap below one run's tail still returns that run, so every request
	// makes progress.
	got, remaining, err = d.TailRunLogEntriesForRuns(context.Background(), []int64{a, b}, 3, 1)
	if err != nil {
		t.Fatalf("tiny cap: %v", err)
	}
	if len(got[a]) != 3 || !reflect.DeepEqual(remaining, []int64{b}) {
		t.Errorf("tiny cap: a = %d lines, remaining %v; want 3 and [%d]", len(got[a]), remaining, b)
	}
}
