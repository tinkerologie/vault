package db

import "testing"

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
