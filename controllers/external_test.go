// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers_test

import (
	"testing"

	. "github.com/onsi/gomega"
	cabptv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestMachineManagementModes(t *testing.T) {
	g := NewWithT(t)

	managed := controlplanev1.TalosControlPlaneSpec{}
	g.Expect(managed.GetMachineManagement()).To(Equal(controlplanev1.MachineManagementManaged))
	g.Expect(managed.ExternalMachines()).To(BeFalse())

	external := controlplanev1.TalosControlPlaneSpec{MachineManagement: controlplanev1.MachineManagementExternal}
	g.Expect(external.GetMachineManagement()).To(Equal(controlplanev1.MachineManagementExternal))
	g.Expect(external.ExternalMachines()).To(BeTrue())

	g.Expect(managed.GetEndpointAddressType()).To(Equal(clusterv1.MachineInternalIP))
	extPref := controlplanev1.TalosControlPlaneSpec{EndpointAddressType: clusterv1.MachineExternalIP}
	g.Expect(extPref.GetEndpointAddressType()).To(Equal(clusterv1.MachineExternalIP))
}

func TestExternalValidateCreateWithoutInfraTemplate(t *testing.T) {
	g := NewWithT(t)

	tcp := &controlplanev1.TalosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "ext", Namespace: "default"},
		Spec: controlplanev1.TalosControlPlaneSpec{
			Version:           "v1.35.0",
			MachineManagement: controlplanev1.MachineManagementExternal,
			ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
				ControlPlaneConfig: cabptv1.TalosConfigSpec{
					GenerateType: "controlplane",
				},
			},
		},
	}
	tcp.Default(t.Context(), tcp)
	_, err := tcp.ValidateCreate(t.Context(), tcp)
	g.Expect(err).To(Succeed())
}

func TestManagedValidateCreateRequiresInfraTemplate(t *testing.T) {
	g := NewWithT(t)

	tcp := &controlplanev1.TalosControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "managed", Namespace: "default"},
		Spec: controlplanev1.TalosControlPlaneSpec{
			Version: "v1.35.0",
			ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
				ControlPlaneConfig: cabptv1.TalosConfigSpec{
					GenerateType: "controlplane",
				},
			},
		},
	}
	tcp.Default(t.Context(), tcp)
	_, err := tcp.ValidateCreate(t.Context(), tcp)
	g.Expect(err).To(HaveOccurred())
}

func TestExternalReconcileWaitsForMachines(t *testing.T) {
	g := NewWithT(t)

	clusterName := "ext-cluster"
	cluster := newCluster(&types.NamespacedName{Name: clusterName, Namespace: metav1.NamespaceDefault})
	cluster.Status.InfrastructureReady = true
	cluster.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "1.2.3.4", Port: 6443}

	tcp := &controlplanev1.TalosControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ext-tcp",
			Namespace: metav1.NamespaceDefault,
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "Cluster",
				APIVersion: clusterv1.GroupVersion.String(),
				Name:       clusterName,
				UID:        "cluster-uid",
			}},
		},
		Spec: controlplanev1.TalosControlPlaneSpec{
			Version:           "v1.35.0",
			MachineManagement: controlplanev1.MachineManagementExternal,
			ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
				ControlPlaneConfig: cabptv1.TalosConfigSpec{
					GenerateType: "controlplane",
				},
			},
		},
	}

	tcp.Default(t.Context(), tcp)
	fakeClient := newFakeClient(tcp.DeepCopy(), cluster.DeepCopy())
	r := newReconciler(fakeClient, withCluster(util.ObjectKey(cluster)))

	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: util.ObjectKey(tcp)})
	g.Expect(err).NotTo(HaveOccurred())
	// First reconcile may only add finalizer; second should wait for machines.
	if res.Requeue || res.RequeueAfter == 0 {
		res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: util.ObjectKey(tcp)})
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(res.RequeueAfter).To(BeNumerically(">", 0))

	updated := &controlplanev1.TalosControlPlane{}
	g.Expect(fakeClient.Get(t.Context(), util.ObjectKey(tcp), updated)).To(Succeed())
	g.Expect(updated.Status.Bootstrapped).To(BeFalse())
}
