package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Docker's HEALTHCHECK defaults, used when the container leaves a field 0.
const (
	dockerHealthInterval = 30 * time.Second
	dockerHealthRetries  = 3
)

// healthcheckWait is how long a new container with a HEALTHCHECK gets to
// report healthy: its start period plus enough intervals for every retry and
// a margin, at least updateHealthTimeout and at most updateHealthMax.
func healthcheckWait(hc *container.HealthConfig) time.Duration {
	if hc == nil {
		hc = &container.HealthConfig{}
	}
	interval, retries := hc.Interval, hc.Retries
	if interval <= 0 {
		interval = dockerHealthInterval
	}
	if retries <= 0 {
		retries = dockerHealthRetries
	}
	need := hc.StartPeriod + interval*time.Duration(retries+1) + 30*time.Second
	return min(max(need, updateHealthTimeout), updateHealthMax)
}

func hasHealthcheck(hc *container.HealthConfig) bool {
	return hc != nil && len(hc.Test) > 0 && hc.Test[0] != "NONE"
}

// verifyUpdatedContainer decides whether the new container works. Any exit
// or restart (its RestartCount moving from baseline, the count before it was
// started) fails it. With a HEALTHCHECK it must report healthy within
// healthcheckWait; without one it must keep running for observe. abort ends
// the check early as a failure.
func verifyUpdatedContainer(abort context.Context, cli dockerClient, id string, baseline int, observe time.Duration) error {
	if observe <= 0 {
		observe = updateObserveDefault
	}
	ictx, cancel := context.WithTimeout(context.WithoutCancel(abort), updateStepTimeout)
	first, err := cli.ContainerInspect(ictx, id, client.ContainerInspectOptions{})
	cancel()
	if err != nil {
		return fmt.Errorf("inspecting the new container: %w", err)
	}
	var cfg *container.HealthConfig
	if first.Container.Config != nil {
		cfg = first.Container.Config.Healthcheck
	}
	withCheck := hasHealthcheck(cfg) || (first.Container.State != nil && first.Container.State.Health != nil)
	limit := observe + updateHealthTimeout
	if withCheck {
		limit = healthcheckWait(cfg)
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(healthPollInterval)
	defer ticker.Stop()

	var runningSince time.Time
	for {
		select {
		case <-abort.Done():
			return errUpdateShuttingDown
		case <-deadline.C:
			if withCheck {
				return fmt.Errorf("no healthy HEALTHCHECK within %s", limit.Round(time.Second))
			}
			return fmt.Errorf("it did not keep running for %s", observe.Round(time.Second))
		case <-ticker.C:
		}
		ictx, cancel := context.WithTimeout(context.WithoutCancel(abort), updateStepTimeout)
		res, err := cli.ContainerInspect(ictx, id, client.ContainerInspectOptions{})
		cancel()
		if err != nil {
			continue
		}
		state := res.Container.State
		if state == nil {
			continue
		}
		if res.Container.RestartCount != baseline {
			return fmt.Errorf("it restarted %d time(s)", res.Container.RestartCount-baseline)
		}
		if state.Restarting || !state.Running {
			if state.Status == "created" {
				continue // not started yet
			}
			return fmt.Errorf("it is %s (exit code %d)", state.Status, state.ExitCode)
		}
		if state.Health != nil && state.Health.Status != container.NoHealthcheck {
			switch state.Health.Status {
			case container.Healthy:
				return nil
			case container.Unhealthy:
				return errors.New("its HEALTHCHECK reports unhealthy")
			}
			continue
		}
		if withCheck {
			continue
		}
		if runningSince.IsZero() {
			runningSince = time.Now()
		}
		if time.Since(runningSince) >= observe {
			return nil
		}
	}
}

// errUpdateShuttingDown ends a health check or start cut short by the
// daemon shutting down; the update is then rolled back.
var errUpdateShuttingDown = errors.New("the Vault daemon is shutting down")
