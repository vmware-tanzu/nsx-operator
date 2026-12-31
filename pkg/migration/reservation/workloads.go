// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmlegacy "github.com/vmware-tanzu/vm-operator/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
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
		if !pod.DeletionTimestamp.IsZero() {
			issue(&pod)
			continue
		}
		ips := workloadIPs(owned[pod.UID])
		covered := hasObservedIPv4(ips, pod.Status.PodIP)
		for _, address := range pod.Status.PodIPs {
			covered = covered && hasObservedIPv4(ips, address.IP)
		}
		if !covered || len(owned[pod.UID]) == 0 {
			issue(&pod)
		}
	}
	var vms vmapi.VirtualMachineList
	if err := reader.List(ctx, &vms, scope); err != nil {
		return fmt.Errorf("listing VirtualMachines in %s: %w", namespace, err)
	}
	for _, vm := range vms.Items {
		if !vm.DeletionTimestamp.IsZero() || vm.Annotations["migration.vmoperator.vmware.com/in-transition"] == "true" {
			issue(&vm)
			continue
		}
		nics := owned[vm.UID]
		if !vmInterfacesCovered(&vm, nics) {
			issue(&vm)
		}
	}
	return nil
}

func vmInterfacesCovered(vm *vmapi.VirtualMachine, nics []netop.NetworkInterface) bool {
	byNetwork := map[string]int{}
	networkByInterface := map[string]string{}
	networkByMAC := map[string]string{}
	ipsByNetwork := map[string]map[netip.Addr]bool{}
	for i := range nics {
		name := nics[i].Spec.NetworkName
		byNetwork[name]++
		if label := nics[i].Labels[vmapi.GroupName+"/vm-interface-name"]; label != "" {
			if previous, exists := networkByInterface[label]; exists && previous != name {
				return false
			}
			networkByInterface[label] = name
		}
		if mac := strings.ToLower(nics[i].Status.MacAddress); mac != "" {
			if previous, exists := networkByMAC[mac]; exists && previous != name {
				return false
			}
			networkByMAC[mac] = name
		}
		if ipsByNetwork[name] == nil {
			ipsByNetwork[name] = map[netip.Addr]bool{}
		}
		addInterfaceIPs(ipsByNetwork[name], &nics[i])
	}
	network := vm.Spec.Network
	if network == nil {
		network = &vmapi.VirtualMachineNetworkSpec{}
	}
	implicit := 0
	interfaces := network.Interfaces
	if network.Disabled {
		interfaces = nil
	}
	for _, iface := range interfaces {
		ref := iface.Network
		if ref != nil && ref.Kind != "" && ref.Kind != "Network" {
			continue
		}
		if ref == nil || ref.Name == "" {
			implicit++
			continue
		}
		if actual, exists := networkByInterface[iface.Name]; exists && actual != ref.Name {
			return false
		}
		networkByInterface[iface.Name] = ref.Name
		if byNetwork[ref.Name] == 0 {
			return false
		}
		byNetwork[ref.Name]--
	}
	if _, noDefault := vm.Annotations[vmlegacy.NoDefaultNicAnnotation]; len(network.Interfaces) == 0 && !network.Disabled && !noDefault {
		implicit = 1
	}
	for _, remaining := range byNetwork {
		implicit -= remaining
	}
	if implicit > 0 {
		return false
	}
	if vm.Status.Network == nil {
		return true
	}
	ips := workloadIPs(nics)
	if !hasObservedIPv4(ips, vm.Status.Network.PrimaryIP4) {
		return false
	}
	for _, iface := range vm.Status.Network.Interfaces {
		if iface.IP == nil {
			continue
		}
		observed := ips
		name := networkByInterface[iface.Name]
		if macNetwork := networkByMAC[strings.ToLower(iface.IP.MACAddr)]; macNetwork != "" {
			if name != "" && name != macNetwork {
				return false
			}
			name = macNetwork
		}
		if name != "" || len(ipsByNetwork) > 1 {
			// With multiple possible networks, an unidentified guest interface
			// cannot prove which Subnet must hold its IPv4 addresses.
			observed = ipsByNetwork[name]
		}
		for _, address := range iface.IP.Addresses {
			if !hasObservedIPv4(observed, address.Address) {
				return false
			}
		}
	}
	return true
}

func workloadIPs(nics []netop.NetworkInterface) map[netip.Addr]bool {
	ips := map[netip.Addr]bool{}
	for i := range nics {
		addInterfaceIPs(ips, &nics[i])
	}
	return ips
}

func addInterfaceIPs(ips map[netip.Addr]bool, nic *netop.NetworkInterface) {
	for _, config := range nic.Status.IPConfigs {
		if ip, err := netip.ParseAddr(config.IP); err == nil && ip.Is4() {
			ips[ip] = true
		}
	}
}

func hasObservedIPv4(observed map[netip.Addr]bool, address string) bool {
	if prefix, err := netip.ParsePrefix(address); err == nil {
		address = prefix.Addr().String()
	}
	ip, err := netip.ParseAddr(address)
	return address == "" || err == nil && (!ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || observed[ip])
}
