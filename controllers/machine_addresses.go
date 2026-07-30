// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Metal3 BareMetalHost annotation set by CAPM3 on Metal3Machine, and AY host
// inventory labels on BareMetalHost (see worker_cluster metal3 baremetal-host.tf).
const (
	metal3BMHAnnotation = "metal3.io/BareMetalHost"
	bmhLabelPublicIP    = "public-ip"
	bmhLabelPrivateIP   = "private-ip"
	metal3MachineKind   = "Metal3Machine"
)

// filterMachineIPAddresses returns InternalIP/ExternalIP entries with a non-empty address.
func filterMachineIPAddresses(addrs clusterv1.MachineAddresses) clusterv1.MachineAddresses {
	var out clusterv1.MachineAddresses

	for _, addr := range addrs {
		if addr.Address == "" {
			continue
		}

		if addr.Type == clusterv1.MachineInternalIP || addr.Type == clusterv1.MachineExternalIP {
			out = append(out, addr)
		}
	}

	return out
}

// preferredMachineEndpoint picks the address matching prefer first, then the
// other of InternalIP/ExternalIP. prefer defaults to InternalIP when empty or
// unknown (keeps historical bootstrap behaviour).
func preferredMachineEndpoint(addrs clusterv1.MachineAddresses, prefer clusterv1.MachineAddressType) (string, bool) {
	primary, secondary := endpointAddressOrder(prefer)

	for _, addr := range addrs {
		if addr.Type == primary && addr.Address != "" {
			return addr.Address, true
		}
	}

	for _, addr := range addrs {
		if addr.Type == secondary && addr.Address != "" {
			return addr.Address, true
		}
	}

	return "", false
}

// endpointAddressOrder returns (preferred, fallback) Machine address types.
func endpointAddressOrder(prefer clusterv1.MachineAddressType) (primary, secondary clusterv1.MachineAddressType) {
	if prefer == clusterv1.MachineExternalIP {
		return clusterv1.MachineExternalIP, clusterv1.MachineInternalIP
	}

	return clusterv1.MachineInternalIP, clusterv1.MachineExternalIP
}

// allMachineEndpointIPs returns Internal/External IP strings ordered with the
// preferred address type first (talosclient tries endpoints in list order).
func allMachineEndpointIPs(addrs clusterv1.MachineAddresses, prefer clusterv1.MachineAddressType) []string {
	primary, secondary := endpointAddressOrder(prefer)
	filtered := filterMachineIPAddresses(addrs)
	out := make([]string, 0, len(filtered))

	for _, want := range []clusterv1.MachineAddressType{primary, secondary} {
		for _, addr := range filtered {
			if addr.Type == want {
				out = append(out, addr.Address)
			}
		}
	}

	return out
}

// machineIPAddresses resolves Internal/External IPs for a Machine.
//
// Order:
//  1. Machine.status.addresses (normal CAPI / CAPM3 path)
//  2. Metal3 BareMetalHost labels public-ip / private-ip (AY metal3 inventory)
//
// CAPM3 often leaves Machine.status.addresses empty until the Node exists, but
// External machineManagement needs Talos API reachability before etcd bootstrap.
// When BMH labels supply addresses, they are best-effort seeded onto Machine.status
// so subsequent reconcilers and CAPI conditions see them.
func (r *TalosControlPlaneReconciler) machineIPAddresses(ctx context.Context, machine *clusterv1.Machine) (clusterv1.MachineAddresses, error) {
	if addrs := filterMachineIPAddresses(machine.Status.Addresses); len(addrs) > 0 {
		return addrs, nil
	}

	bmhAddrs, err := r.addressesFromMetal3BMH(ctx, machine)
	if err != nil {
		return nil, err
	}

	if len(bmhAddrs) == 0 {
		return nil, fmt.Errorf("no addresses were found for node %q", machine.Name)
	}

	if err := r.seedMachineAddresses(ctx, machine, bmhAddrs); err != nil {
		// Non-fatal: still use the resolved addresses for this reconcile.
		r.Log.Info("failed to seed Machine.status.addresses from BareMetalHost labels",
			"machine", machine.Name, "error", err.Error())
	} else {
		machine.Status.Addresses = append(machine.Status.Addresses, bmhAddrs...)
	}

	return bmhAddrs, nil
}

// addressesFromMetal3BMH loads BMH labels via Metal3Machine → metal3.io/BareMetalHost.
// Returns nil, nil when the Machine is not Metal3 or association is incomplete.
func (r *TalosControlPlaneReconciler) addressesFromMetal3BMH(ctx context.Context, machine *clusterv1.Machine) (clusterv1.MachineAddresses, error) {
	ref := machine.Spec.InfrastructureRef
	if ref.Name == "" || ref.Kind != metal3MachineKind {
		return nil, nil
	}

	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group == "" {
		gv = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1"}
	}

	m3m := &unstructured.Unstructured{}
	m3m.SetGroupVersionKind(gv.WithKind(metal3MachineKind))

	ns := ref.Namespace
	if ns == "" {
		ns = machine.Namespace
	}

	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, m3m); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, errors.Wrapf(err, "get Metal3Machine %s/%s", ns, ref.Name)
	}

	bmhRef, ok := m3m.GetAnnotations()[metal3BMHAnnotation]
	if !ok || bmhRef == "" {
		return nil, nil
	}

	bmhNS, bmhName := splitNamespacedName(bmhRef, machine.Namespace)
	if bmhName == "" {
		return nil, nil
	}

	bmh := &unstructured.Unstructured{}
	bmh.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "metal3.io",
		Version: "v1alpha1",
		Kind:    "BareMetalHost",
	})

	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: bmhNS, Name: bmhName}, bmh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, errors.Wrapf(err, "get BareMetalHost %s/%s", bmhNS, bmhName)
	}

	labels := bmh.GetLabels()
	if labels == nil {
		return nil, nil
	}

	var addrs clusterv1.MachineAddresses

	if priv := strings.TrimSpace(labels[bmhLabelPrivateIP]); priv != "" {
		addrs = append(addrs, clusterv1.MachineAddress{
			Type:    clusterv1.MachineInternalIP,
			Address: priv,
		})
	}

	if pub := strings.TrimSpace(labels[bmhLabelPublicIP]); pub != "" {
		addrs = append(addrs, clusterv1.MachineAddress{
			Type:    clusterv1.MachineExternalIP,
			Address: pub,
		})
	}

	return addrs, nil
}

// seedMachineAddresses appends IP addresses onto Machine.status when none are present yet.
func (r *TalosControlPlaneReconciler) seedMachineAddresses(ctx context.Context, machine *clusterv1.Machine, addrs clusterv1.MachineAddresses) error {
	if len(filterMachineIPAddresses(machine.Status.Addresses)) > 0 {
		return nil
	}

	base := machine.DeepCopy()
	machine.Status.Addresses = append(machine.Status.Addresses, addrs...)

	return r.Status().Patch(ctx, machine, client.MergeFrom(base))
}

// splitNamespacedName parses "namespace/name" or bare "name" (using defaultNS).
func splitNamespacedName(ref, defaultNS string) (namespace, name string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return defaultNS, ""
	}

	if ns, n, ok := strings.Cut(ref, "/"); ok {
		return ns, n
	}

	return defaultNS, ref
}
