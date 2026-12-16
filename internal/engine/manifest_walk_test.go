package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

// A __vol__ chunk that cannot be read may be a sub-manifest, so the walk fails
// instead of counting it as data and hiding what it references from GC.
func TestWalkManifestClosureFailsOnUnreadableNestedManifest(t *testing.T) {
	t.Parallel()
	repo := newChunkTestRepo(t)
	missing := dedup.ID{0xAA}
	top, err := repo.PutManifest("test", dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"__vol__/config": {IsDir: true, Chunks: []dedup.ID{missing}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if m, d, err := WalkManifestClosure(repo, []dedup.ID{top}); err == nil {
		t.Fatalf("closure = %x, %x, want an error", m, d)
	}
}

// A file that happens to be named like a volume key decodes as nothing and is
// still ordinary data, and a real sub-manifest is still followed.
func TestWalkManifestClosureClassifiesVolumeEntries(t *testing.T) {
	t.Parallel()
	repo := newChunkTestRepo(t)
	plain, err := repo.Put([]byte("not json, just a file"))
	if err != nil {
		t.Fatal(err)
	}
	segEmpty, err := repo.Put([]byte(`{"type":"segmented"}`))
	if err != nil {
		t.Fatal(err)
	}
	segBad, err := repo.Put([]byte(`{"type":"segmented","segments":"nope"}`))
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := repo.Put([]byte("volume data"))
	if err != nil {
		t.Fatal(err)
	}
	sub, err := repo.PutManifest("test", dedup.Manifest{Files: map[string]dedup.ManifestEntry{"a.bin": {Chunks: []dedup.ID{leaf}}}})
	if err != nil {
		t.Fatal(err)
	}
	top, err := repo.PutManifest("test", dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"__vol__x":       {Chunks: []dedup.ID{plain}},
		"__vol__seg":     {Chunks: []dedup.ID{segEmpty}},
		"__vol__segbad":  {Chunks: []dedup.ID{segBad}},
		"__vol__/config": {IsDir: true, Chunks: []dedup.ID{sub}},
		"__vol__/empty":  {Size: -1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	manifests, data, err := WalkManifestClosure(repo, []dedup.ID{top})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(manifests, sub) || !slices.Contains(data, leaf) || !slices.Contains(data, plain) ||
		!slices.Contains(data, segEmpty) || !slices.Contains(data, segBad) {
		t.Fatalf("manifests=%x data=%x", manifests, data)
	}
}

// An envelope naming real segments may be a damaged sub-manifest, whose segments
// GC would sweep if it counted as data, so it fails the walk.
func TestWalkManifestClosureFailsOnUndecodableSegments(t *testing.T) {
	t.Parallel()
	repo := newChunkTestRepo(t)
	seg, err := repo.Put([]byte("not a manifest"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(dedup.SegmentedManifest{Type: "segmented", Segments: []dedup.ID{seg}})
	if err != nil {
		t.Fatal(err)
	}
	env, err := repo.Put(body)
	if err != nil {
		t.Fatal(err)
	}
	top, err := repo.PutManifest("test", dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		"__vol__/config": {IsDir: true, Chunks: []dedup.ID{env}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if m, d, err := WalkManifestClosure(repo, []dedup.ID{top}); err == nil {
		t.Fatalf("closure = %x, %x, want an error", m, d)
	}
}

// Regression test for #867: WalkManifestClosure must include segment chunk IDs
// of both top-level and nested segmented manifests in the returned data slice
// (while keeping manifests strictly as decodable manifest IDs) so Quick/Deep
// verify checks them and RunGC preserves nested segmented manifests too.
func TestWalkManifestClosureIncludesSegmentedManifestChunks(t *testing.T) {
	t.Parallel()
	repo := newChunkTestRepo(t)
	leaf, err := repo.Put([]byte("nested-volume-data-867"))
	if err != nil {
		t.Fatal(err)
	}

	// Build a nested __vol__ sub-manifest large enough to be segmented (> 4 MiB).
	files := make(map[string]dedup.ManifestEntry, 12000)
	longPrefix := strings.Repeat("subdir/", 40)
	for i := range 12000 {
		files[fmt.Sprintf("%sfile-%06d.dat", longPrefix, i)] = dedup.ManifestEntry{
			Mode:    0o644,
			ModTime: "2026-12-14T00:00:00Z",
			Size:    22,
			Chunks:  []dedup.ID{leaf},
		}
	}
	sub, err := repo.PutManifest("security-updates", dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    "security-updates",
		Files:   files,
	})
	if err != nil {
		t.Fatal(err)
	}
	top, err := repo.PutManifest("container", dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    "container",
		Files: map[string]dedup.ManifestEntry{
			"__vol__/config": {IsDir: true, Chunks: []dedup.ID{sub}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}

	rawSub, err := repo.Get(sub)
	if err != nil {
		t.Fatal(err)
	}
	var env dedup.SegmentedManifest
	if err := json.Unmarshal(rawSub, &env); err != nil {
		t.Fatalf("unmarshal sub envelope: %v", err)
	}
	if env.Type != "segmented" || len(env.Segments) < 2 {
		t.Fatalf("expected segmented sub-manifest, got type=%q segments=%d", env.Type, len(env.Segments))
	}

	manifests, data, err := WalkManifestClosure(repo, []dedup.ID{top})
	if err != nil {
		t.Fatalf("WalkManifestClosure: %v", err)
	}
	if !slices.Contains(manifests, top) || !slices.Contains(manifests, sub) {
		t.Fatalf("manifests missing top or sub: len=%d", len(manifests))
	}
	if !slices.Contains(data, leaf) {
		t.Fatalf("data missing leaf chunk")
	}
	for i, segID := range env.Segments {
		if slices.Contains(manifests, segID) {
			t.Fatalf("segment %d/%d should not be in manifests (RunGC decodes manifests)", i+1, len(env.Segments))
		}
		if !slices.Contains(data, segID) {
			t.Fatalf("data missing manifest segment %d/%d (%x)", i+1, len(env.Segments), segID[:8])
		}
	}

	// End-to-end: GC with the walked manifests must preserve the nested
	// segmented manifest across two consecutive GC runs (with compaction).
	if _, err := dedup.RunGC(repo, manifests, dedup.GCOptions{CompactMinDeadRatio: 0.01}); err != nil {
		t.Fatalf("first RunGC: %v", err)
	}
	if _, _, err := WalkManifestClosure(repo, []dedup.ID{top}); err != nil {
		t.Fatalf("WalkManifestClosure after first GC: %v", err)
	}
	if _, err := dedup.RunGC(repo, manifests, dedup.GCOptions{CompactMinDeadRatio: 0.01}); err != nil {
		t.Fatalf("second RunGC: %v", err)
	}

	// Walking two top manifests that share the same segmented sub-manifest
	// (or duplicate segment IDs) must deduplicate segment chunks in data.
	top2, err := repo.PutManifest("container-2", dedup.Manifest{
		Version: dedup.ManifestVersion,
		Item:    "container-2",
		Files: map[string]dedup.ManifestEntry{
			"__vol__/config": {IsDir: true, Chunks: []dedup.ID{sub}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic envelope with a repeated segment ID (content-addressed dedup).
	padSeg, err := repo.Put([]byte("    "))
	if err != nil {
		t.Fatal(err)
	}
	bodySeg, err := repo.Put([]byte(`{"version":1,"item":"dup","files":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	dupEnvBytes, err := json.Marshal(dedup.SegmentedManifest{
		Type:     "segmented",
		Segments: []dedup.ID{padSeg, bodySeg, padSeg},
	})
	if err != nil {
		t.Fatal(err)
	}
	dupEnvID, err := repo.Put(dupEnvBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	_, dupData, err := WalkManifestClosure(repo, []dedup.ID{top, top2, dupEnvID})
	if err != nil {
		t.Fatalf("WalkManifestClosure shared/dup segments: %v", err)
	}
	seenCount := 0
	for _, id := range dupData {
		if id == padSeg {
			seenCount++
		}
	}
	if seenCount != 1 {
		t.Fatalf("padSeg appeared %d times in data, want 1 (deduplicated)", seenCount)
	}

	// Duplicate top IDs hit walk's seen fast-path cleanly.
	if _, _, err := WalkManifestClosure(repo, []dedup.ID{dupEnvID, dupEnvID}); err != nil {
		t.Fatalf("duplicate top IDs: %v", err)
	}

	// Missing top manifest returns a walk error.
	if _, _, err := WalkManifestClosure(repo, []dedup.ID{{0xFE}}); err == nil {
		t.Fatal("missing top manifest should fail")
	}

	// Error propagating from a nested sub-manifest walk.
	badSub, err := repo.PutManifest("bad-sub", dedup.Manifest{
		Files: map[string]dedup.ManifestEntry{
			"__vol__/deep": {IsDir: true, Chunks: []dedup.ID{{0xFD}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	badTop, err := repo.PutManifest("bad-top", dedup.Manifest{
		Files: map[string]dedup.ManifestEntry{
			"__vol__/outer": {IsDir: true, Chunks: []dedup.ID{badSub}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WalkManifestClosure(repo, []dedup.ID{badTop}); err == nil {
		t.Fatal("nested unreadable volume manifest should fail")
	}
}
