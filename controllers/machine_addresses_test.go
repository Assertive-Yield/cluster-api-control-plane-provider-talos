// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestFilterAndPreferMachineAddresses(t *testing.T) {
	g := NewWithT(t)

	addrs := clusterv1.MachineAddresses{
		{Type: clusterv1.MachineHostName, Address: "node-a"},
		{Type: clusterv1.MachineExternalIP, Address: "1.2.3.4"},
		{Type: clusterv1.MachineInternalIP, Address: "10.0.0.5"},
		{Type: clusterv1.MachineInternalIP, Address: ""},
	}

	ips := filterMachineIPAddresses(addrs)
	g.Expect(ips).To(HaveLen(2))

	// Default / InternalIP preference: internal first in endpoint list.
	g.Expect(allMachineEndpointIPs(ips, clusterv1.MachineInternalIP)).To(Equal([]string{"10.0.0.5", "1.2.3.4"}))
	// ExternalIP preference: public first.
	g.Expect(allMachineEndpointIPs(ips, clusterv1.MachineExternalIP)).To(Equal([]string{"1.2.3.4", "10.0.0.5"}))

	ep, ok := preferredMachineEndpoint(ips, clusterv1.MachineInternalIP)
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("10.0.0.5"))

	ep, ok = preferredMachineEndpoint(ips, clusterv1.MachineExternalIP)
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("1.2.3.4"))

	// Empty prefer → InternalIP default.
	ep, ok = preferredMachineEndpoint(ips, "")
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("10.0.0.5"))

	extOnly := filterMachineIPAddresses(clusterv1.MachineAddresses{
		{Type: clusterv1.MachineExternalIP, Address: "9.9.9.9"},
	})
	ep, ok = preferredMachineEndpoint(extOnly, clusterv1.MachineInternalIP)
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("9.9.9.9"))

	_, ok = preferredMachineEndpoint(nil, clusterv1.MachineExternalIP)
	g.Expect(ok).To(BeFalse())
}

func TestSplitNamespacedName(t *testing.T) {
	g := NewWithT(t)

	ns, name := splitNamespacedName("srv-eu-west/host-a", "default")
	g.Expect(ns).To(Equal("srv-eu-west"))
	g.Expect(name).To(Equal("host-a"))

	ns, name = splitNamespacedName("host-a", "default")
	g.Expect(ns).To(Equal("default"))
	g.Expect(name).To(Equal("host-a"))
}

func TestMachineIPAddressesFromBMHLabels(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())

	// Unstructured types need no typed registration for fake client if we pass objects.
	bmh := &unstructured.Unstructured{}
	bmh.SetGroupVersionKind(schema.GroupVersionKind{Group: "metal3.io", Version: "v1alpha1", Kind: "BareMetalHost"})
	bmh.SetNamespace("ns")
	bmh.SetName("host-1")
	bmh.SetLabels(map[string]string{
		bmhLabelPrivateIP: "10.1.2.3",
		bmhLabelPublicIP:  "203.0.113.10",
	})

	m3m := &unstructured.Unstructured{}
	m3m.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: metal3MachineKind,
	})
	m3m.SetNamespace("ns")
	m3m.SetName("machine-infra")
	m3m.SetAnnotations(map[string]string{
		metal3BMHAnnotation: "ns/host-1",
	})

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "ns"},
		Spec: clusterv1.MachineSpec{
			ClusterName: "c",
			InfrastructureRef: corev1.ObjectReference{
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				Kind:       metal3MachineKind,
				Name:       "machine-infra",
				Namespace:  "ns",
			},
		},
	}

	// Status subresource needs WithStatusSubresource for seed patch.
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(machine, m3m, bmh).
		WithStatusSubresource(machine).
		Build()

	// Fake client must know unstructured GVKs — re-get as unstructured may need scheme.
	// controller-runtime fake supports unstructured if GVK is set on objects.
	r := &TalosControlPlaneReconciler{
		Client: c,
		Log:    logr.Discard(),
	}

	addrs, err := r.machineIPAddresses(context.Background(), machine)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(addrs).To(ConsistOf(
		clusterv1.MachineAddress{Type: clusterv1.MachineInternalIP, Address: "10.1.2.3"},
		clusterv1.MachineAddress{Type: clusterv1.MachineExternalIP, Address: "203.0.113.10"},
	))

	ep, ok := preferredMachineEndpoint(addrs, clusterv1.MachineInternalIP)
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("10.1.2.3"))

	ep, ok = preferredMachineEndpoint(addrs, clusterv1.MachineExternalIP)
	g.Expect(ok).To(BeTrue())
	g.Expect(ep).To(Equal("203.0.113.10"))

	// Seed should have written status.
	updated := &clusterv1.Machine{}
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(machine), updated)).To(Succeed())
	g.Expect(filterMachineIPAddresses(updated.Status.Addresses)).To(HaveLen(2))
}

func TestMachineIPAddressesPrefersStatusOverBMH(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "ns"},
		Spec: clusterv1.MachineSpec{
			ClusterName: "c",
			InfrastructureRef: corev1.ObjectReference{
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				Kind:       metal3MachineKind,
				Name:       "missing",
			},
		},
		Status: clusterv1.MachineStatus{
			Addresses: clusterv1.MachineAddresses{
				{Type: clusterv1.MachineInternalIP, Address: "10.9.9.9"},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build()
	r := &TalosControlPlaneReconciler{Client: c, Log: logr.Discard()}

	addrs, err := r.machineIPAddresses(context.Background(), machine)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(addrs).To(Equal(clusterv1.MachineAddresses{
		{Type: clusterv1.MachineInternalIP, Address: "10.9.9.9"},
	}))
}

func TestMachineIPAddressesNonMetal3NoFallback(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "ns"},
		Spec: clusterv1.MachineSpec{
			ClusterName: "c",
			InfrastructureRef: corev1.ObjectReference{
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				Kind:       "HCloudMachine",
				Name:       "hc-1",
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build()
	r := &TalosControlPlaneReconciler{Client: c, Log: logr.Discard()}

	_, err := r.machineIPAddresses(context.Background(), machine)
	g.Expect(err).To(MatchError(ContainSubstring("no addresses were found")))
}
