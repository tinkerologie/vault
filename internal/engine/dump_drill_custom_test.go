package engine

import (
	"context"
	"strings"
	"testing"
)

// A custom drill image (#855) replaces the recorded one: it must already be
// on the server and be an image of the dump's engine, and the drill runs it
// with the same isolation as any other.
func TestDrillDatabaseDumpCustomImage(t *testing.T) {
	t.Run("used and reported", func(t *testing.T) {
		d := newDrillDocker(t)
		d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
		d.addImage("sha256:"+strings.Repeat("c", 64), []string{"postgres:17-alpine"}, nil, "")
		d.exec = healthyExec
		req := drillRequest(t, DatabasePostgres, "CREATE ROLE app;\n")
		req.CustomImage = "postgres:17-alpine"
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed || !res.CustomImage || res.UsedTagFallback {
			t.Fatalf("result = %+v", res)
		}
		if !strings.HasPrefix(res.ImageRef, "postgres:17-alpine") {
			t.Errorf("image ref = %q", res.ImageRef)
		}
		if len(d.creates) != 1 || d.creates[0].Config.Image != "sha256:"+strings.Repeat("c", 64) {
			t.Fatalf("creates = %+v", d.creates)
		}
		hc := d.creates[0].HostConfig
		if hc.NetworkMode != "none" || hc.Privileged || hc.CapDrop[0] != "ALL" || d.creates[0].Config.Labels[DrillLabel] != "true" {
			t.Errorf("isolation lost: %+v", hc)
		}
		if len(d.removedIDs) != 1 {
			t.Errorf("container not removed: %v", d.removedIDs)
		}
	})
	t.Run("matched by a local tag when named by ID", func(t *testing.T) {
		d := newDrillDocker(t)
		id := "sha256:" + strings.Repeat("d", 64)
		d.addImage(id, nil, nil, "")
		img := d.images[id]
		img.RepoTags = []string{"mariadb:11"}
		d.images[id] = img
		d.exec = healthyExec
		req := drillRequest(t, DatabaseMySQL, "CREATE DATABASE app;\n")
		req.CustomImage = id
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillPassed || !res.CustomImage {
			t.Fatalf("result = %+v", res)
		}
	})
	// Redis and Valkey read each other's dumps, so either image may drill
	// either; the server runs the selected image's own binary.
	for _, tc := range []struct {
		kind         DatabaseKind
		image        string
		server, gone string
	}{
		{DatabaseValkey, "redis:7", "redis-server", "valkey-server"},
		{DatabaseRedis, "valkey/valkey:8", "valkey-server", "redis-server"},
	} {
		t.Run(string(tc.kind)+" dump on "+tc.image, func(t *testing.T) {
			d := newDrillDocker(t)
			d.addImage("sha256:"+strings.Repeat("e", 64), []string{tc.image}, []string{"/data"}, "")
			d.exec = healthyExec
			req := drillRequest(t, tc.kind, "dump-bytes")
			req.CustomImage = tc.image
			res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
			if res.Status != DumpDrillPassed {
				t.Fatalf("result = %+v", res)
			}
			cmd := strings.Join(d.creates[0].Config.Cmd, " ")
			if !strings.HasPrefix(cmd, tc.server+" ") || strings.Contains(cmd, tc.gone) {
				t.Errorf("server command = %q, want %s", cmd, tc.server)
			}
		})
	}
	t.Run("missing is never pulled", func(t *testing.T) {
		d := newDrillDocker(t)
		d.addImage(pgImageID, []string{"postgres:16"}, nil, "")
		req := drillRequest(t, DatabasePostgres, "x")
		req.CustomImage = "postgres:18"
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillImageMissing || !res.CustomImage || !strings.Contains(res.Error, "postgres:18") || len(d.creates) != 0 {
			t.Fatalf("result = %+v creates=%d", res, len(d.creates))
		}
	})
	t.Run("another engine's image is refused", func(t *testing.T) {
		d := newDrillDocker(t)
		d.addImage("sha256:web", []string{"nginx:latest"}, nil, "")
		req := drillRequest(t, DatabasePostgres, "x")
		req.CustomImage = "nginx:latest"
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillImageMissing || !strings.Contains(res.Error, "does not look like a PostgreSQL image") || len(d.creates) != 0 {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("docker unavailable", func(t *testing.T) {
		d := newDrillDocker(t)
		d.inspectErr = context.Canceled
		req := drillRequest(t, DatabasePostgres, "x")
		req.CustomImage = "postgres:17"
		res := (&ContainerHandler{cli: d}).DrillDatabaseDump(context.Background(), req)
		if res.Status != DumpDrillSkipped {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestValidDrillImageRef(t *testing.T) {
	for _, ok := range []string{"postgres:16", "ghcr.io/acme/pg-custom:1.2", "sha256:" + strings.Repeat("a", 64), "postgres@sha256:" + strings.Repeat("b", 64), "localhost:5000/db"} {
		if err := ValidateDrillImageRef(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", " postgres", "postgres:16\n", "a b", strings.Repeat("a", 300), "-rm", "postgres;rm"} {
		if err := ValidateDrillImageRef(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
