// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups=vmoperator.vmware.com,resources=virtualmachines,verbs=list

// checkWorkloadCoverage compares the live workload objects to their interface
// CRs. A missing CR must not make the cutover inventory look smaller.
func checkWorkloadCoverage(ctx context.Context, reader client.Reader, namespace string, interfaces []netop.NetworkInterface, inventory *SourceInventory) error {
	owned := map[types.UID][]netop.NetworkInterface{}
	for _, nic := range interfaces {
		if !nic.DeletionTimestamp.IsZero() || nic.UID == "" {
			continue
		}
		for _, owner := range nic.OwnerReferences {
			group, _, _ := strings.Cut(owner.APIVersion, "/")
			if owner.UID != "" && ((owner.Kind == "Pod" && owner.APIVersion == "v1") ||
				(owner.Kind == "VirtualMachine" && group == vmapi.GroupName)) {
				owned[owner.UID] = append(owned[owner.UID], nic)
			}
		}
	}
	scope := client.InNamespace(namespace)
	issue := func(obj client.Object) {
		inventory.Issues = append(inventory.Issues, Blocker{client.ObjectKeyFromObject(obj), "WorkloadInterfaceCoverageUnresolved"})
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, scope); err != nil {
		return fmt.Errorf("listing Pods in %s: %w", namespace, err)
	}
	for _, pod := range pods.Items {
		if pod.Spec.HostNetwork || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		ips := workloadIPs(owned[pod.UID])
		covered := hasObservedIPv4(ips, pod.Status.PodIP)
		for _, address := range pod.Status.PodIPs {
			covered = covered && hasObservedIPv4(ips, address.IP)
		}
		if !covered || (pod.Status.Phase == corev1.PodRunning && len(owned[pod.UID]) == 0) {
			issue(&pod)
		}
	}
	var vms vmapi.VirtualMachineList
	if err := reader.List(ctx, &vms, scope); err != nil {
		return fmt.Errorf("listing VirtualMachines in %s: %w", namespace, err)
	}
	for _, vm := range vms.Items {
		nics := owned[vm.UID]
		if !vmInterfacesCovered(&vm, nics) {
			issue(&vm)
		}
	}
	return nil
}

func vmInterfacesCovered(vm *vmapi.VirtualMachine, nics []netop.NetworkInterface) bool {
	byNetwork := map[string]int{}
	for _, nic := range nics {
		byNetwork[nic.Spec.NetworkName]++
	}
	implicit := 0
	for _, iface := range vm.Spec.NetworkInterfaces {
		if iface.NetworkType != "" && iface.NetworkType != string(netop.NetworkTypeVDS) {
			continue
		}
		if iface.NetworkName == "" {
			implicit++
			continue
		}
		if byNetwork[iface.NetworkName] == 0 {
			return false
		}
		byNetwork[iface.NetworkName]--
	}
	if _, noDefault := vm.Annotations[vmapi.NoDefaultNicAnnotation]; len(vm.Spec.NetworkInterfaces) == 0 && !noDefault {
		implicit = 1
	}
	for _, remaining := range byNetwork {
		implicit -= remaining
	}
	if implicit > 0 {
		return false
	}
	ips := workloadIPs(nics)
	if !hasObservedIPv4(ips, vm.Status.VmIp) {
		return false
	}
	for _, iface := range vm.Status.NetworkInterfaces {
		for _, address := range iface.IpAddresses {
			if !hasObservedIPv4(ips, address) {
				return false
			}
		}
	}
	return true
}

func workloadIPs(nics []netop.NetworkInterface) map[netip.Addr]bool {
	ips := map[netip.Addr]bool{}
	for _, nic := range nics {
		for _, config := range nic.Status.IPConfigs {
			if ip, err := netip.ParseAddr(config.IP); err == nil && ip.Is4() {
				ips[ip] = true
			}
		}
	}
	return ips
}

func hasObservedIPv4(observed map[netip.Addr]bool, address string) bool {
	if prefix, err := netip.ParsePrefix(address); err == nil {
		address = prefix.Addr().String()
	}
	ip, err := netip.ParseAddr(address)
	return address == "" || err == nil && (!ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || observed[ip])
}
