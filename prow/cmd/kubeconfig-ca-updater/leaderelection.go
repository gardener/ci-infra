// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"time"

	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// reconcileWithLeaderElection runs the periodic reconciliation on whichever replica holds the
// Lease, so replicas never race when writing the same secrets. It blocks until ctx is cancelled.
func (r *reconciler) reconcileWithLeaderElection(ctx context.Context, namespace, identity string, period time.Duration) {
	lock, err := resourcelock.New(
		resourcelock.LeasesResourceLock,
		namespace,
		controllerName,
		r.client.CoreV1(),
		r.client.CoordinationV1(),
		resourcelock.ResourceLockConfig{Identity: identity},
	)
	if err != nil {
		r.log.WithError(err).Fatal("Failed to create leader election lock.")
	}

	config := leaderelection.LeaderElectionConfig{
		Lock:            lock,
		ReleaseOnCancel: true,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		Name:            controllerName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				r.log.Info("Acquired leader lease, starting periodic reconciliation.")
				r.runReconcileLoop(ctx, period)
			},
			OnStoppedLeading: func() {
				r.log.Info("Lost leader lease, stopping periodic reconciliation.")
			},
			OnNewLeader: func(leader string) {
				if leader != identity {
					r.log.WithField("leader", leader).Debug("Another replica is the reconciliation leader.")
				}
			},
		},
	}

	// RunOrDie returns when this replica loses leadership; re-enter to compete again until shutdown.
	for ctx.Err() == nil {
		leaderelection.RunOrDie(ctx, config)
	}
}

// runReconcileLoop reconciles immediately and then once per period until ctx is cancelled.
func (r *reconciler) runReconcileLoop(ctx context.Context, period time.Duration) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		start := time.Now()
		// Bound each pass by the period so a hung cluster cannot block the loop.
		reconcileCtx, cancel := context.WithTimeout(ctx, period)
		err := r.reconcile(reconcileCtx)
		cancel()
		if err != nil {
			r.log.WithError(err).Error("Error during periodic reconciliation.")
		}
		r.log.WithField("duration", time.Since(start).String()).Info("Reconciliation complete.")

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
