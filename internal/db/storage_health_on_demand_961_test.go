package db

import (
	"testing"
	"time"
)

// A Destination's on-demand health check setting (#961) defaults to off,
// round-trips through create, update, get and list, and survives an update
// that does not mention it.
func TestStorageDestinationHealthCheckOnDemandRoundTrip(t *testing.T) {
	d := setupTestDB(t)
	periodic, err := d.CreateStorageDestination(StorageDestination{Name: "always-on", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	onDemand, err := d.CreateStorageDestination(StorageDestination{Name: "rtc-nas", Type: "local", Config: "{}", HealthCheckOnDemand: true})
	if err != nil {
		t.Fatal(err)
	}

	if got, _ := d.GetStorageDestination(periodic); got.HealthCheckOnDemand {
		t.Fatal("a new Destination defaults to on-demand health checks, want periodic")
	}
	if got, _ := d.GetStorageDestination(onDemand); !got.HealthCheckOnDemand {
		t.Fatal("HealthCheckOnDemand not stored on create")
	}

	got, _ := d.GetStorageDestination(periodic)
	got.HealthCheckOnDemand = true
	if err := d.UpdateStorageDestination(got); err != nil {
		t.Fatal(err)
	}
	dests, err := d.ListStorageDestinations()
	if err != nil {
		t.Fatal(err)
	}
	for _, dest := range dests {
		if !dest.HealthCheckOnDemand {
			t.Errorf("List: %q HealthCheckOnDemand = false, want true", dest.Name)
		}
	}
}

// Turning on-demand checks on clears the failure and open breaker the
// periodic check left, in the same statement as the switch, so no periodic
// write can land between them (#961, Greptile round 2). Updates that leave
// the setting alone, or turn it off, keep the health state.
func TestTurningOnDemandOnClearsHealthAtomically(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{Name: "rtc-nas", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	fail := func() {
		t.Helper()
		if err := d.UpdateStorageDestinationHealth(id, "failed", "no route to host"); err != nil {
			t.Fatal(err)
		}
		if err := d.OpenBreaker(id, 3); err != nil {
			t.Fatal(err)
		}
	}
	fail()

	dest, _ := d.GetStorageDestination(id)
	dest.Name = "renamed"
	if err := d.UpdateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.GetStorageDestination(id); got.LastHealthCheckStatus != "failed" || got.BreakerState != "open" {
		t.Fatalf("an unrelated update cleared health: %+v", got)
	}

	dest.HealthCheckOnDemand = true
	if err := d.UpdateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetStorageDestination(id)
	if got.LastHealthCheckAt != nil || got.LastHealthCheckStatus != "" || got.LastHealthCheckError != "" ||
		got.ConsecutiveFailures != 0 || got.BreakerState != "closed" || got.BreakerOpenedAt != nil {
		t.Fatalf("turning on-demand on kept stale health: %+v", got)
	}

	fail()
	if err := d.UpdateStorageDestination(got); err != nil { // already on-demand
		t.Fatal(err)
	}
	if got, _ := d.GetStorageDestination(id); got.LastHealthCheckStatus != "failed" || got.BreakerState != "open" {
		t.Fatalf("an update that kept on-demand on cleared health again: %+v", got)
	}
}

// WithStorageHealthLock holds off an on-demand switch until a periodic
// health result is written, so the two never interleave.
func TestStorageHealthLockSerialisesOnDemandSwitch(t *testing.T) {
	d := setupTestDB(t)
	id, err := d.CreateStorageDestination(StorageDestination{Name: "rtc-nas", Type: "local", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	switched := make(chan struct{})
	d.WithStorageHealthLock(func() {
		go func() {
			dest, _ := d.GetStorageDestination(id)
			dest.HealthCheckOnDemand = true
			_ = d.UpdateStorageDestination(dest)
			close(switched)
		}()
		select {
		case <-switched:
			t.Error("UpdateStorageDestination ran while the health lock was held")
		case <-time.After(200 * time.Millisecond):
		}
		if err := d.UpdateStorageDestinationHealth(id, "failed", "late periodic result"); err != nil {
			t.Error(err)
		}
	})
	<-switched
	if got, _ := d.GetStorageDestination(id); !got.HealthCheckOnDemand || got.LastHealthCheckStatus != "" {
		t.Fatalf("switch after the periodic write: on-demand=%v status=%q", got.HealthCheckOnDemand, got.LastHealthCheckStatus)
	}
}
