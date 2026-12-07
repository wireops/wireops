package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/wireops/wireops/internal/compose"
	"github.com/wireops/wireops/internal/protocol"
)

const (
	postCheckAttempts = 3
)

// postCheckInterval is a var (not const) so tests can shrink it to keep the
// retry loop in postDeployCheck fast without changing the retry count.
var postCheckInterval = 3 * time.Second

// postCheckResult is the outcome of verifying container state after a
// `docker compose up` reported success. Status is one of "active" (all
// expected services running/healthy), "degraded" (some but not all), or
// "error" (none of the expected services came up).
//
// Skipped means no verification actually happened — the compose file could
// not be parsed, the worker could not be queried, or the context ended. Those
// cases report Status "active" because on the success path compose had
// already said the deploy worked, so "cannot verify" falls back to taking its
// word. A caller reached from a *failed* deploy has no such word to fall back
// on and must check this before believing Status (see convergeAfterTimeout).
type postCheckResult struct {
	Status       string
	Detail       string
	Skipped      bool
	ObservedAt   time.Time
	ImageDigests *protocol.ImageDigestObservation
	HealthState  string
}

// postDeployCheck queries the worker for live container status after a
// deploy and compares it against the services declared in the rendered
// compose file. It retries a few times with a short delay since containers
// (and their healthchecks) may still be starting right after `up -d`
// returns. A failure to query status at all does not fail the deploy —
// the compose command itself already succeeded — it only skips the check.
func (r *Reconciler) postDeployCheck(ctx context.Context, workerID, stackID, workDir string, composeContent []byte, observeImages bool) (check postCheckResult) {
	expected, err := compose.ExpectedServiceNames(composeContent)
	if err != nil || len(expected) == 0 {
		log.Printf("[reconciler] post-check: could not determine expected services for stack %s, skipping: %v", stackID, err)
		return postCheckResult{Status: "active", Skipped: true, Detail: "post-check skipped: could not parse expected services from compose"}
	}
	var observedStatuses []compose.ServiceStatus
	var requestedServices []string
	var imageDigests *protocol.ImageDigestObservation
	if observeImages {
		worker, err := r.app.FindRecordById("workers", workerID)
		supportsImageDigests := err == nil && workerHasCapability(worker, protocol.CapabilityImageDigestV1)
		if !supportsImageDigests {
			imageDigests = &protocol.ImageDigestObservation{State: "unavailable", Reason: "Worker does not advertise image_digest_v1."}
		} else {
			imageDigests = &protocol.ImageDigestObservation{State: "unavailable", Reason: "Worker returned no image digest observation."}
		}
		services, err := compose.ExpectedServices(composeContent)
		if err == nil && len(services) > 0 {
			if supportsImageDigests {
				for _, service := range services {
					requestedServices = append(requestedServices, service.Name)
				}
				slices.Sort(requestedServices)
			}
			defer func() {
				if !check.Skipped && !check.ObservedAt.IsZero() {
					check.HealthState = compose.EvaluateStackHealth(services, observedStatuses).State
				}
			}()
		}
		defer func() { check.ImageDigests = imageDigests }()
	}

	// Best-effort: if the compose file can't be parsed for init labels, treat
	// no service as an init container rather than failing the whole check.
	initSet, _ := compose.InitServiceNames(composeContent)

	// The rendered compose file's own top-level `name` is the actual project
	// name `docker compose up` used on the worker (see
	// sync.Renderer.GenerateRevision). Prefer it over recomputing from
	// workDir's basename, which no longer matches now that the renderer
	// forces `name` to the stack's own unique name. Fall back to the old
	// basename-derived value only for a pre-fix revision that predates the
	// `name` field being guaranteed present.
	projectName, err := compose.ExtractProjectName(composeContent)
	if err != nil {
		projectName = compose.ProjectName(workDir)
	}

	var queryErr error
	var observedAt time.Time

	for attempt := 1; attempt <= postCheckAttempts; attempt++ {
		result, dispatchErr := r.dispatcher.Dispatch(ctx, workerID, protocol.GetStatusCommand{
			CommandID:           fmt.Sprintf("post-check-%s-%d", stackID, attempt),
			StackID:             stackID,
			ProjectName:         projectName,
			ImageDigestServices: requestedServices,
		})
		if len(requestedServices) > 0 && dispatchErr == nil && result.ImageDigests != nil {
			imageDigests = result.ImageDigests
			requestedServices = nil
		}
		switch {
		case dispatchErr != nil:
			queryErr = dispatchErr
		case result.Error != "":
			queryErr = fmt.Errorf("%s", result.Error)
		default:
			var statuses []compose.ServiceStatus
			if err := json.Unmarshal([]byte(result.Output), &statuses); err != nil {
				queryErr = fmt.Errorf("failed to parse status response: %w", err)
			} else {
				queryErr = nil
				observedAt = time.Now().UTC()
				observedStatuses = statuses
				if evaluatePostCheck(expected, initSet, statuses).Status == "active" {
					return postCheckResult{Status: "active", Detail: fmt.Sprintf("post-check passed: %d/%d services running", len(expected), len(expected)), ObservedAt: observedAt}
				}
			}
		}

		if attempt < postCheckAttempts {
			select {
			case <-ctx.Done():
				return postCheckResult{Status: "active", Skipped: true, Detail: "post-check skipped: interrupted: " + ctx.Err().Error()}
			case <-time.After(postCheckInterval):
			}
		}
	}

	if observedAt.IsZero() {
		log.Printf("[reconciler] post-check: failed to query status for stack %s after %d attempts: %v", stackID, postCheckAttempts, queryErr)
		return postCheckResult{Status: "active", Skipped: true, Detail: "post-check skipped: could not query worker status: " + queryErr.Error()}
	}

	result := evaluatePostCheck(expected, initSet, observedStatuses)
	result.ObservedAt = observedAt
	return result
}

// evaluatePostCheck classifies each expected service as healthy, missing
// (no container, or present but not running), unhealthy (healthcheck
// failing), or restart-looping, and derives the overall stack status.
// Services named in initSet are run-to-completion containers: they pass as
// long as they either aren't running yet/anymore with a clean exit (0), or
// are still running — they only fail on a non-zero exit or a restart loop.
func evaluatePostCheck(expected []string, initSet map[string]bool, statuses []compose.ServiceStatus) postCheckResult {
	byService := make(map[string][]compose.ServiceStatus, len(statuses))
	for _, s := range statuses {
		byService[s.ServiceName] = append(byService[s.ServiceName], s)
	}

	var ok, missing, unhealthy, restartLooping []string
	for _, name := range expected {
		instances := byService[name]

		switch compose.ClassifyServiceInstances(instances, initSet[name], false) {
		case compose.ServiceHealthy:
			ok = append(ok, name)
		case compose.ServiceRestartLooping:
			restartLooping = append(restartLooping, name)
		case compose.ServiceUnhealthy:
			unhealthy = append(unhealthy, name)
		case compose.ServiceStarting:
			if initSet[name] {
				unhealthy = append(unhealthy, name)
			} else {
				missing = append(missing, name)
			}
		default:
			missing = append(missing, name)
		}
	}

	detail := buildPostCheckDetail(len(expected), ok, missing, unhealthy, restartLooping)

	switch {
	case len(ok) == len(expected):
		return postCheckResult{Status: "active", Detail: detail}
	case len(ok) == 0:
		return postCheckResult{Status: "error", Detail: detail}
	default:
		return postCheckResult{Status: "degraded", Detail: detail}
	}
}

func buildPostCheckDetail(total int, ok, missing, unhealthy, restartLooping []string) string {
	if len(ok) == total {
		return fmt.Sprintf("post-check passed: %d/%d services running", total, total)
	}
	parts := []string{fmt.Sprintf("post-check: %d/%d services healthy", len(ok), total)}
	if len(missing) > 0 {
		parts = append(parts, "missing/not running: "+strings.Join(missing, ", "))
	}
	if len(unhealthy) > 0 {
		parts = append(parts, "unhealthy: "+strings.Join(unhealthy, ", "))
	}
	if len(restartLooping) > 0 {
		parts = append(parts, "restart looping: "+strings.Join(restartLooping, ", "))
	}
	return strings.Join(parts, "; ")
}
