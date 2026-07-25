// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	cabptv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/pointer"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/collections"

	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
)

func TestMachinesNeedingRolloutVsInPlace(t *testing.T) {
	const gk = "HCloudMachineTemplate.infrastructure.cluster.x-k8s.io"

	tcp := &controlplanev1.TalosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default"},
		Spec: controlplanev1.TalosControlPlaneSpec{
			Version: "v1.35.1",
			InfrastructureTemplate: corev1.ObjectReference{
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				Kind:       "HCloudMachineTemplate",
				Name:       "cp-v2-deadbeef",
			},
			ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
				ControlPlaneConfig: cabptv1.TalosConfigSpec{
					GenerateType: "controlplane",
					TalosVersion: "v1.13.7",
				},
			},
		},
	}

	// Machine with old infra template → rollout
	mRoll := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m-roll", Namespace: "default"},
		Spec: clusterv1.MachineSpec{
			Version: pointer.String("v1.35.1"),
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: &corev1.ObjectReference{Name: "m-roll"},
			},
		},
	}
	infraOld := &unstructured.Unstructured{Object: map[string]any{}}
	infraOld.SetName("hm-old")
	infraOld.SetAnnotations(map[string]string{
		clusterv1.TemplateClonedFromNameAnnotation:      "cp-v1-aaaaaaaa",
		clusterv1.TemplateClonedFromGroupKindAnnotation: gk,
	})

	// Machine with current infra but stale config → in-place
	mInPlace := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m-ip", Namespace: "default"},
		Spec: clusterv1.MachineSpec{
			Version: pointer.String("v1.35.1"),
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: &corev1.ObjectReference{Name: "m-ip"},
			},
		},
	}
	infraNew := &unstructured.Unstructured{Object: map[string]any{}}
	infraNew.SetName("hm-new")
	infraNew.SetAnnotations(map[string]string{
		clusterv1.TemplateClonedFromNameAnnotation:      "cp-v2-deadbeef",
		clusterv1.TemplateClonedFromGroupKindAnnotation: gk,
	})

	staleConfig := &cabptv1.TalosConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "m-ip"},
		Spec: cabptv1.TalosConfigSpec{
			GenerateType: "controlplane",
			TalosVersion: "v1.12.0", // drifted
		},
	}
	matchConfig := &cabptv1.TalosConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "m-roll"},
		Spec:       tcp.Spec.ControlPlaneConfig.ControlPlaneConfig,
	}

	cp := &ControlPlane{
		TCP:      tcp,
		Machines: collections.FromMachines(mRoll, mInPlace),
		infraObjects: map[string]*unstructured.Unstructured{
			"m-roll": infraOld,
			"m-ip":   infraNew,
		},
		talosConfigs: map[string]*cabptv1.TalosConfig{
			"m-roll": matchConfig,
			"m-ip":   staleConfig,
		},
	}

	roll := cp.MachinesNeedingRollout()
	assert.True(t, roll.Has(mRoll), "infra drift should roll")
	assert.False(t, roll.Has(mInPlace), "config-only drift should not roll")

	ip := cp.MachinesNeedingInPlaceUpdate()
	assert.True(t, ip.Has(mInPlace), "config drift should be in-place")
	assert.False(t, ip.Has(mRoll), "infra-drift machine is not an in-place candidate")
}

func TestMachinesNeedingInPlaceUpdateVersionOnly(t *testing.T) {
	const gk = "HCloudMachineTemplate.infrastructure.cluster.x-k8s.io"

	tcp := &controlplanev1.TalosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default"},
		Spec: controlplanev1.TalosControlPlaneSpec{
			Version: "v1.35.1",
			InfrastructureTemplate: corev1.ObjectReference{
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				Kind:       "HCloudMachineTemplate",
				Name:       "cp-v1-deadbeef",
			},
			ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
				ControlPlaneConfig: cabptv1.TalosConfigSpec{
					GenerateType: "controlplane",
					TalosVersion: "v1.13.7",
				},
			},
		},
	}

	// Infra matches, config matches, only k8s version on Machine is stale.
	m := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m-ver", Namespace: "default"},
		Spec: clusterv1.MachineSpec{
			Version: pointer.String("v1.35.0"),
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: &corev1.ObjectReference{Name: "m-ver"},
			},
		},
	}
	infra := &unstructured.Unstructured{Object: map[string]any{}}
	infra.SetName("hm")
	infra.SetAnnotations(map[string]string{
		clusterv1.TemplateClonedFromNameAnnotation:      "cp-v1-deadbeef",
		clusterv1.TemplateClonedFromGroupKindAnnotation: gk,
	})
	cfg := &cabptv1.TalosConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "m-ver"},
		Spec:       tcp.Spec.ControlPlaneConfig.ControlPlaneConfig,
	}

	cp := &ControlPlane{
		TCP:      tcp,
		Machines: collections.FromMachines(m),
		infraObjects: map[string]*unstructured.Unstructured{
			"m-ver": infra,
		},
		talosConfigs: map[string]*cabptv1.TalosConfig{
			"m-ver": cfg,
		},
	}

	assert.Empty(t, cp.MachinesNeedingRollout(), "version-only must not roll")
	ip := cp.MachinesNeedingInPlaceUpdate()
	assert.True(t, ip.Has(m), "version-only drift must be in-place")

	// After Machine.version is aligned, still need in-place while UpdateInProgress is set.
	m.Spec.Version = pointer.String("v1.35.1")
	cfg.Annotations = map[string]string{updateInProgressAnnotation: ""}
	ip = cp.MachinesNeedingInPlaceUpdate()
	assert.True(t, ip.Has(m), "pending apply annotation keeps machine in-place")

	// Apply finished: annotation cleared, version+config match → done.
	delete(cfg.Annotations, updateInProgressAnnotation)
	ip = cp.MachinesNeedingInPlaceUpdate()
	assert.False(t, ip.Has(m), "converged machine leaves in-place set")
}
