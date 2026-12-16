package dedup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// buildSegmentedManifest constructs a Manifest whose encoded JSON exceeds
// ManifestSegmentSize so PutManifest stores it as a SegmentedManifest envelope
// plus multiple segment chunks.
func buildSegmentedManifest(t *testing.T, item string, dataID ID, entries int) Manifest {
	t.Helper()
	files := make(map[string]ManifestEntry, entries)
	longPrefix := strings.Repeat("subdir/", 40)
	for i := range entries {
		key := fmt.Sprintf("%sfile-%06d.dat", longPrefix, i)
		files[key] = ManifestEntry{
			Mode:    0o644,
			ModTime: "2026-12-14T00:00:00Z",
			Size:    16,
			Chunks:  []ID{dataID},
		}
	}
	return Manifest{
		Version: ManifestVersion,
		Item:    item,
		Files:   files,
	}
}

func requireSegmentedEnvelope(t *testing.T, r *Repo, mID ID) SegmentedManifest {
	t.Helper()
	raw, err := r.Get(mID)
	if err != nil {
		t.Fatalf("Get root manifest: %v", err)
	}
	if !isSegmentedManifest(raw) {
		t.Fatalf("expected segmented manifest, got non-segmented len=%d", len(raw))
	}
	var env SegmentedManifest
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal segmented envelope: %v", err)
	}
	if len(env.Segments) < 2 {
		t.Fatalf("expected >=2 segments, got %d", len(env.Segments))
	}
	return env
}

// Regression test for #867 (compaction path): when manifest segments share a
// mixed pack with both live and unreferenced dead chunks, GC compaction must
// mark every segment reachable and copy them into the replacement pack.
func TestGCSegmentedManifestPreservedAcrossCompaction(t *testing.T) {
	r, _, cleanup := newTestRepo(t)
	defer cleanup()

	// Seed an unreferenced dead chunk in the same pack as the live manifest
	// and its segments so dead_bytes/size_bytes exceeds CompactMinDeadRatio
	// even after the fix, guaranteeing compactMixedPacks actually repacks the
	// pack holding the manifest segments.
	if _, err := r.Put(bytes.Repeat([]byte("unreferenced-dead-chunk-867!"), 40*1024)); err != nil {
		t.Fatal(err)
	}

	dataID, err := r.Put([]byte("live-payload-867-compact"))
	if err != nil {
		t.Fatal(err)
	}
	m := buildSegmentedManifest(t, "security-updates", dataID, 12000)
	mID, err := r.PutManifest("security-updates", m)
	if err != nil {
		t.Fatalf("PutManifest: %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	env := requireSegmentedEnvelope(t, r, mID)

	res1, err := RunGC(r, []ID{mID}, GCOptions{CompactMinDeadRatio: 0.01})
	if err != nil {
		t.Fatalf("first RunGC: %v", err)
	}
	if len(res1.Errors) != 0 {
		t.Fatalf("first RunGC errors = %v, want none", res1.Errors)
	}
	if res1.CompactedPacks == 0 {
		t.Fatalf("CompactedPacks = 0, want > 0 (mixed pack holding segments must be compacted)")
	}
	wantReachable := int64(2 + len(env.Segments)) // root + dataID + all segments
	if res1.Reachable != wantReachable {
		t.Fatalf("Reachable = %d, want %d (root + data + %d segments)", res1.Reachable, wantReachable, len(env.Segments))
	}

	got, err := r.GetManifest(mID)
	if err != nil {
		t.Fatalf("GetManifest after first GC: %v", err)
	}
	if len(got.Files) != len(m.Files) {
		t.Fatalf("reassembled file count = %d, want %d", len(got.Files), len(m.Files))
	}

	// Second consecutive GC must also succeed with no errors.
	res2, err := RunGC(r, []ID{mID}, GCOptions{CompactMinDeadRatio: 0.01})
	if err != nil {
		t.Fatalf("second RunGC: %v", err)
	}
	if len(res2.Errors) != 0 {
		t.Fatalf("second RunGC errors = %v, want none", res2.Errors)
	}
}

// Regression test for #867 (sweep / delete-only path): when manifest segments
// live in packs separate from the root manifest and data chunks (as happens
// when a large segmented manifest spans a PackTargetSize rollover), delete-only
// GC must NOT sweep those segment packs.
func TestGCSegmentedManifestPreservedAcrossSweep(t *testing.T) {
	r, _, cleanup := newTestRepo(t)
	defer cleanup()

	dataID, err := r.Put([]byte("live-payload-867-sweep"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush data pack: %v", err)
	}

	// Put manifest JSON split across two segments in their own pack (pack 2),
	// then flush so the SegmentedManifest root envelope lands in pack 3.
	body, err := (Manifest{
		Version: ManifestVersion,
		Item:    "security-updates",
		Files:   map[string]ManifestEntry{"a.dat": {Mode: 0o644, Size: 22, Chunks: []ID{dataID}}},
	}).EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}
	mid := len(body) / 2
	seg1, err := r.Put(body[:mid])
	if err != nil {
		t.Fatal(err)
	}
	seg2, err := r.Put(body[mid:])
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush segment-only pack: %v", err)
	}

	envBytes, err := json.Marshal(SegmentedManifest{
		Type:     segmentedManifestType,
		Segments: []ID{seg1, seg2},
	})
	if err != nil {
		t.Fatal(err)
	}
	mID, err := r.Put(envBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush root envelope pack: %v", err)
	}

	env := requireSegmentedEnvelope(t, r, mID)

	// Delete-only GC (no compaction).
	res1, err := RunGC(r, []ID{mID}, GCOptions{})
	if err != nil {
		t.Fatalf("first RunGC: %v", err)
	}
	if res1.FreedPacks != 0 {
		t.Fatalf("FreedPacks = %d, want 0 (all packs hold live manifest/segments/data)", res1.FreedPacks)
	}
	wantReachable := int64(2 + len(env.Segments))
	if res1.Reachable != wantReachable {
		t.Fatalf("Reachable = %d, want %d", res1.Reachable, wantReachable)
	}

	if _, err := r.GetManifest(mID); err != nil {
		t.Fatalf("GetManifest after sweep GC: %v", err)
	}
	if _, err := RunGC(r, []ID{mID}, GCOptions{}); err != nil {
		t.Fatalf("second RunGC: %v", err)
	}
}

func TestGetManifestWithSegmentsEdgeCases(t *testing.T) {
	t.Parallel()
	r, _, cleanup := newTestRepo(t)
	defer cleanup()

	// 1. Unknown chunk ID returns locate error (not ErrNotManifest).
	if _, _, err := r.GetManifestWithSegments(ID{0xDE, 0xAD}); err == nil || errors.Is(err, ErrNotManifest) {
		t.Fatalf("unknown chunk err = %v, want non-ErrNotManifest error", err)
	}

	// 2. Non-JSON chunk returns ErrNotManifest.
	notJSON, err := r.Put([]byte("plain file bytes"))
	if err != nil {
		t.Fatal(err)
	}

	// 3. Malformed segmented envelope returns ErrNotManifest.
	badEnv, err := r.Put([]byte(`{"type":"segmented","segments":"wrong-type"}`))
	if err != nil {
		t.Fatal(err)
	}

	// 4. Segmented envelope with no segments returns ErrNotManifest.
	emptyEnv, err := r.Put([]byte(`{"type":"segmented","segments":[]}`))
	if err != nil {
		t.Fatal(err)
	}

	// 5. Segmented envelope referencing a missing segment returns segment fetch error.
	missingSegEnvBytes, err := json.Marshal(SegmentedManifest{
		Type:     segmentedManifestType,
		Segments: []ID{{0xBA, 0xAD}},
	})
	if err != nil {
		t.Fatal(err)
	}
	missingSegEnv, err := r.Put(missingSegEnvBytes)
	if err != nil {
		t.Fatal(err)
	}

	// 6. Segmented envelope whose segments concatenate to invalid JSON returns decode error.
	badSeg, err := r.Put([]byte("{not valid manifest json"))
	if err != nil {
		t.Fatal(err)
	}
	badBodyEnvBytes, err := json.Marshal(SegmentedManifest{
		Type:     segmentedManifestType,
		Segments: []ID{badSeg},
	})
	if err != nil {
		t.Fatal(err)
	}
	badBodyEnv, err := r.Put(badBodyEnvBytes)
	if err != nil {
		t.Fatal(err)
	}

	// 7. V1 single-chunk manifest returns nil segments.
	v1ID, err := r.PutManifest("small", Manifest{
		Version: ManifestVersion,
		Item:    "small",
		Files:   map[string]ManifestEntry{"a.txt": {Size: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := r.GetManifestWithSegments(notJSON); !errors.Is(err, ErrNotManifest) {
		t.Fatalf("non-JSON err = %v, want ErrNotManifest", err)
	}
	if _, _, err := r.GetManifestWithSegments(badEnv); !errors.Is(err, ErrNotManifest) {
		t.Fatalf("bad envelope err = %v, want ErrNotManifest", err)
	}
	if _, _, err := r.GetManifestWithSegments(emptyEnv); !errors.Is(err, ErrNotManifest) {
		t.Fatalf("empty segments err = %v, want ErrNotManifest", err)
	}
	if _, _, err := r.GetManifestWithSegments(missingSegEnv); err == nil || errors.Is(err, ErrNotManifest) {
		t.Fatalf("missing segment err = %v, want segment fetch error", err)
	}
	if _, _, err := r.GetManifestWithSegments(badBodyEnv); err == nil || errors.Is(err, ErrNotManifest) {
		t.Fatalf("undecodable reassembled body err = %v, want decode error", err)
	}
	gotM, gotSegs, err := r.GetManifestWithSegments(v1ID)
	if err != nil {
		t.Fatalf("v1 GetManifestWithSegments: %v", err)
	}
	if gotM.Item != "small" || gotSegs != nil {
		t.Fatalf("v1 got item=%q segs=%v, want small/nil", gotM.Item, gotSegs)
	}
}
