// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers

import (
	"context"
	"time"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/collections"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"

	cabptv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
)

// updateInProgressAnnotation is the CAPI annotation CABPT's webhook recognizes
// to allow TalosConfig.Spec mutation for in-place updates. Value is empty
// (presence is what matters); CABPT clears it after applying.
//
// Mirrors sigs.k8s.io/cluster-api/api/core/v1beta2.UpdateInProgressAnnotation
// — CACPPT still imports CAPI v1beta1, so we hardcode the stable key.
const updateInProgressAnnotation = "in-place-updates.internal.cluster.x-k8s.io/update-in-progress"

// MachinesNeedingRollout return machines that must be replaced (delete+create).
// Only infrastructure template identity drift forces a roll — that is what
// pool.generation renames in Terraform. Bootstrap config and Kubernetes
// version drift are handled in-place instead.
func (c *ControlPlane) MachinesNeedingRollout() collections.Machines {
	if c.TCP.Spec.RolloutStrategy != nil && c.TCP.Spec.RolloutStrategy.Type == controlplanev1.OnDeleteStrategyType {
		return collections.New()
	}

	machines := c.Machines.Filter(collections.Not(collections.HasDeletionTimestamp))

	return machines.Filter(
		collections.Not(MatchesTemplateClonedFrom(c.infraObjects, c.TCP)),
	)
}

// MachinesNeedingInPlaceUpdate return machines whose infrastructure template
// still matches TCP but bootstrap config and/or Kubernetes version drifted,
// or whose TalosConfig still has the UpdateInProgress annotation (CABPT apply
// in flight). These are updated by rewriting TalosConfig / Machine.Spec.Version
// and letting CABPT re-render + apply the config over the Talos API.
//
// Kubernetes version is *not* a field of TalosConfig.Spec — CABPT reads it from
// Machine.Spec.Version at config generate time. A version-only bump must still
// set UpdateInProgress so CABPT re-renders with the new version and applies it
// (kubelet / control-plane component images). Patching Machine.Spec.Version
// alone is not a real upgrade.
func (c *ControlPlane) MachinesNeedingInPlaceUpdate() collections.Machines {
	machines := c.Machines.Filter(collections.Not(collections.HasDeletionTimestamp))

	// Only candidates whose infra template is still the current one — otherwise
	// they belong in MachinesNeedingRollout.
	machines = machines.Filter(MatchesTemplateClonedFrom(c.infraObjects, c.TCP))

	return machines.AnyFilter(
		collections.Not(collections.MatchesKubernetesVersion(c.TCP.Spec.Version)),
		collections.Not(MatchesControlPlaneConfig(c.talosConfigs, c.TCP)),
		hasUpdateInProgressAnnotation(c.talosConfigs),
	)
}

// hasUpdateInProgressAnnotation is true while CABPT has not finished applying
// an in-place update for the machine's TalosConfig.
func hasUpdateInProgressAnnotation(talosConfigs map[string]*cabptv1.TalosConfig) collections.Func {
	return func(machine *clusterv1.Machine) bool {
		if machine == nil {
			return false
		}

		tc, ok := talosConfigs[machine.Name]
		if !ok || tc == nil {
			return false
		}

		_, set := tc.Annotations[updateInProgressAnnotation]

		return set
	}
}

// reconcileInPlaceUpdates drives bootstrap-config / k8s-version convergence
// without replacing Machines. Returns a requeue result while work remains.
//
// Applies are started one Machine at a time: while any candidate still has
// UpdateInProgress (CABPT apply in flight), no new Spec rewrite is issued.
// Combined with CABPT's max-concurrent-in-place-applies=1 this keeps control
// plane nodes from applying/rebooting in parallel.
func (r *TalosControlPlaneReconciler) reconcileInPlaceUpdates(
	ctx context.Context,
	_ *clusterv1.Cluster,
	tcp *controlplanev1.TalosControlPlane,
	controlPlane *ControlPlane,
	machines collections.Machines,
) (ctrl.Result, error) {
	logger := controlPlane.Logger()

	if machines.Len() == 0 {
		return ctrl.Result{}, nil
	}

	// Wait for any in-flight CABPT apply before starting the next machine.
	pending := machines.Filter(hasUpdateInProgressAnnotation(controlPlane.talosConfigs))
	if pending.Len() > 0 {
		logger.Info("waiting for in-place apply to finish before next control plane machine",
			"pending", pending.Names())

		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	// Stable order: oldest Machine first.
	ordered := machines.SortedByCreationTimestamp()

	var candidate *clusterv1.Machine

	for _, machine := range ordered {
		if machine == nil {
			continue
		}

		versionDrift := machine.Spec.Version == nil || *machine.Spec.Version != tcp.Spec.Version
		configDrift := !MatchesControlPlaneConfig(controlPlane.talosConfigs, tcp)(machine)

		if versionDrift || configDrift {
			candidate = machine

			break
		}
	}

	if candidate == nil {
		// Only annotation remnants / no actionable drift.
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	logger.Info("applying in-place control plane update to one machine",
		"machine", candidate.Name, "remaining", machines.Len())

	if err := r.inPlaceUpdateMachine(ctx, tcp, controlPlane, candidate); err != nil {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, errors.Wrapf(err, "machine %s", candidate.Name)
	}

	// CABPT applies asynchronously relative to our Spec write; requeue until
	// this machine finishes and the next can start.
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

func (r *TalosControlPlaneReconciler) inPlaceUpdateMachine(
	ctx context.Context,
	tcp *controlplanev1.TalosControlPlane,
	controlPlane *ControlPlane,
	machine *clusterv1.Machine,
) error {
	talosConfig, found := controlPlane.talosConfigs[machine.Name]
	if !found {
		return errors.Errorf("no TalosConfig found for machine %s", machine.Name)
	}

	versionDrift := machine.Spec.Version == nil || *machine.Spec.Version != tcp.Spec.Version
	configDrift := !MatchesControlPlaneConfig(controlPlane.talosConfigs, tcp)(machine)
	_, applyPending := talosConfig.Annotations[updateInProgressAnnotation]

	// CABPT still applying a previous request — leave annotation alone and requeue.
	if applyPending && !versionDrift && !configDrift {
		return nil
	}

	if !versionDrift && !configDrift {
		return nil
	}

	// 1) Align Machine.Spec.Version with TCP first so CABPT's re-render embeds
	// the desired Kubernetes version into machine config.
	if versionDrift {
		helper, err := patch.NewHelper(machine, r.Client)
		if err != nil {
			return err
		}

		version := tcp.Spec.Version
		machine.Spec.Version = &version

		if err := helper.Patch(ctx, machine); err != nil {
			return errors.Wrap(err, "failed to patch machine version")
		}
	}

	// 2) Request CABPT re-render + apply. Always set UpdateInProgress when
	// version and/or config drifted — version is not part of TalosConfig.Spec,
	// so a version-only bump still needs a fresh apply against the node.
	helper, err := patch.NewHelper(talosConfig, r.Client)
	if err != nil {
		return err
	}

	if configDrift {
		talosConfig.Spec = tcp.Spec.ControlPlaneConfig.ControlPlaneConfig
	}

	if talosConfig.Annotations == nil {
		talosConfig.Annotations = map[string]string{}
	}

	talosConfig.Annotations[updateInProgressAnnotation] = ""

	if err := helper.Patch(ctx, talosConfig); err != nil {
		if apierrors.IsConflict(err) {
			return err
		}

		return errors.Wrap(err, "failed to patch TalosConfig for in-place update")
	}

	return nil
}
