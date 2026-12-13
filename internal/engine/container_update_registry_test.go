package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func calls801(d *updateDaemon801, prefix string) int {
	n := 0
	for _, c := range d.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// An unchanged image is found up to date by the registry HEAD alone: no
// pull, which Docker Hub would count against its rate limit (#801).
func TestContainerUpdateChecksTheDigestBeforePulling(t *testing.T) {
	d := appDaemon801(t)
	d.registry[appRef801] = d.images[oldImageID]
	p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if p != nil || out.Status != UpdateUpToDate {
		t.Fatalf("outcome = %+v", out)
	}
	if calls801(d, "head") != 1 || calls801(d, "pull") != 0 {
		t.Fatalf("calls = %v", d.calls)
	}
}

func TestContainerUpdatePullsOnlyANewDigest(t *testing.T) {
	d := appDaemon801(t)
	p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if p == nil || out.RemoteDigest != shaB801 || calls801(d, "pull") != 1 {
		t.Fatalf("outcome = %+v, calls %v", out, d.calls)
	}
}

// A digest whose update was rolled back is not tried again.
func TestContainerUpdateDoesNotRetryAFailedDigest(t *testing.T) {
	d := appDaemon801(t)
	target := updateTarget801()
	target.FailedDigest = shaB801
	p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
	if p != nil || out.Status != UpdateSkipped || !out.Warning || !strings.Contains(out.Reason, "rolled back on an earlier run") {
		t.Fatalf("outcome = %+v", out)
	}
	if calls801(d, "pull") != 0 {
		t.Fatal("pulled a failed digest")
	}
	// A different digest is tried.
	target.FailedDigest = shaC801
	if p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target); p == nil {
		t.Fatal("a new digest was not tried")
	}
}

// After a 429 the updater stops asking that registry for the rest of the run.
func TestContainerUpdateBacksOffAfterARateLimit(t *testing.T) {
	d := appDaemon801(t)
	d.regErr = ErrRegistryRateLimited
	u := (&ContainerHandler{cli: d}).NewUpdater(d)
	_, out := u.Prepare(context.Background(), updateTarget801())
	if out.Status != UpdateSkipped || !out.RateLimited || !out.Warning {
		t.Fatalf("outcome = %+v", out)
	}
	_, out = u.Prepare(context.Background(), updateTarget801())
	if !out.RateLimited || !strings.Contains(out.Reason, "earlier in this Backup Run") || calls801(d, "head") != 1 {
		t.Fatalf("second outcome = %+v, calls %v", out, d.calls)
	}
	// A new run asks again.
	d.regErr = nil
	if p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801()); p == nil {
		t.Fatal("the next run did not check again")
	}
}

func TestContainerUpdatePullRateLimitBacksOff(t *testing.T) {
	d := appDaemon801(t)
	d.pullErr = errors.New("toomanyrequests: You have reached your pull rate limit")
	u := (&ContainerHandler{cli: d}).NewUpdater(d)
	if _, out := u.Prepare(context.Background(), updateTarget801()); !out.RateLimited {
		t.Fatalf("outcome = %+v", out)
	}
	if _, out := u.Prepare(context.Background(), updateTarget801()); !out.RateLimited || calls801(d, "head") != 1 {
		t.Fatalf("second outcome = %+v", out)
	}
}

func TestContainerUpdateFlagsPrivateImagesAndRegistryErrors(t *testing.T) {
	d := appDaemon801(t)
	d.regErr = ErrRegistryUnauthorized
	_, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if !out.Private || !out.Warning || !strings.Contains(out.Reason, "private image") {
		t.Fatalf("outcome = %+v", out)
	}
	d.regErr = errors.New("dial tcp: no route to host")
	_, out = (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if out.Private || out.RateLimited || !out.Warning || !strings.Contains(out.Reason, "no route to host") {
		t.Fatalf("outcome = %+v", out)
	}
	if slices.ContainsFunc(d.calls, func(c string) bool { return strings.HasPrefix(c, "pull") }) {
		t.Fatal("pulled after a failed check")
	}
}

// A container renamed aside by an interrupted update is reported, not
// silently skipped.
func TestContainerUpdateReportsAContainerLeftRenamed(t *testing.T) {
	d := appDaemon801(t)
	d.find(appID801).inspect.Name = "/" + rollbackName("app", appID801)
	_, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if !out.Warning || !strings.Contains(out.Reason, "interrupted update") {
		t.Fatalf("outcome = %+v", out)
	}
}
