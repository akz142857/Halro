package app

import (
	"context"
	"sync"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/routegate"
)

const maxConcurrentActiveProbes = 8

func (r *Runtime) runActiveDeploymentProbes(ctx context.Context) {
	timer := time.NewTimer(r.healthProbeInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			r.probeDeployments(ctx)
			timer.Reset(r.healthProbeInterval())
		}
	}
}

func (r *Runtime) healthProbeInterval() time.Duration {
	settings := r.runtimeSettings.Load()
	if settings == nil || settings.HealthProbeIntervalSeconds <= 0 {
		return r.config.Gateway.HealthProbeInterval.Value()
	}
	return time.Duration(settings.HealthProbeIntervalSeconds) * time.Second
}

func (r *Runtime) probeDeployments(ctx context.Context) {
	deployments, err := r.store.ListDeployments(ctx)
	if err != nil {
		r.logger.Warn("active deployment probe skipped", "error", err)
		return
	}
	timeout := probeTimeout(r.config)
	// This loop holds the only authoritative list of deployments the registry
	// ever sees, so it is where a probe result outliving its deployment is
	// caught. Collected before the probes run and applied after, so a record
	// written during this pass is not pruned by a list read before it.
	live := make([]string, 0, len(deployments))
	targets := make([]domain.Deployment, 0, len(deployments))
	for _, deployment := range deployments {
		if !deployment.Enabled || deployment.DeletedAt != nil {
			continue
		}
		live = append(live, deployment.ID)
		targets = append(targets, deployment)
	}
	defer func() { r.routes.RetainDeployments(live) }()
	sem := make(chan struct{}, maxConcurrentActiveProbes)
	var wg sync.WaitGroup
dispatch:
	for _, deployment := range targets {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		wg.Add(1)
		go func(deployment domain.Deployment) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			instance, instanceErr := r.store.GetProvider(ctx, deployment.ProviderID)
			if instanceErr != nil || !instance.Enabled || instance.DeletedAt != nil {
				if ctx.Err() != nil {
					return
				}
				r.recordDeploymentProbe(deployment.ID, errProviderUnavailable)
				return
			}
			adapter, ok := adapterForDeployment(r.providers, instance, deployment)
			if !ok {
				r.recordDeploymentProbe(deployment.ID, errProviderUnavailable)
				return
			}
			prober, ok := provider.As[provider.Prober](adapter)
			if !ok {
				// Lack of an active probe endpoint must not disable an otherwise
				// routable custom adapter; passive circuit health still applies.
				return
			}
			err := deploymentRouteRefusal(r.effectiveModelCatalog(), instance, deployment)
			if err == nil {
				probeCtx, cancel := context.WithTimeout(ctx, timeout)
				err = prober.Probe(probeCtx, deployment.ProviderModel)
				cancel()
			}
			if err != nil && ctx.Err() != nil {
				// Shutdown or caller cancellation interrupted the probe; do not
				// misattribute local shutdown as an upstream failure.
				return
			}
			failure := r.recordDeploymentProbe(deployment.ID, err)
			if err != nil {
				r.logger.Warn("active deployment probe failed", append(
					[]any{"deployment_id", deployment.ID, "provider_id", deployment.ProviderID},
					probeFailureAttributes(failure)...)...)
			}
		}(deployment)
	}
	wg.Wait()
}

// errProviderUnavailable is the reason for the two cases that never reach a
// provider: the deployment's instance is gone or disabled, and no adapter is
// bound to it. Both remove the deployment from routing, so both owe the console
// a reason rather than an unexplained "unhealthy".
//
// ErrorBadRequest with no upstream status is what persistedProbeClass reads as
// a local refusal, which is precisely what this is: Halro declined to probe
// before any request left the process, and the console already has that
// sentence.
var errProviderUnavailable = &provider.Error{Class: provider.ErrorBadRequest, Message: "provider is not available for probing"}

// recordDeploymentProbe stores the verdict and, when it failed, the classified
// reason. The class is the same one a manual connection test persists, so the
// console has one wording table for both.
//
// It returns that classification rather than keeping it, so the caller can log
// the failure without describing the error a second time — and so the stored
// class and the logged one can never disagree about the same probe.
func (r *Runtime) recordDeploymentProbe(deploymentID string, err error) probeFailure {
	now := r.clockNow().UTC()
	probe := routegate.DeploymentProbe{Healthy: err == nil, ObservedAt: now}
	if err == nil {
		r.routes.ObserveProbe(deploymentID, probe, now)
		return probeFailure{}
	}
	failure := describeProbeFailure(err)
	probe.ErrorClass = persistedProbeClass(failure)
	r.routes.ObserveProbe(deploymentID, probe, now)
	return failure
}
