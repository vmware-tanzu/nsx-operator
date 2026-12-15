// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"net/netip"
	"sort"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SourceNetwork preserves the original Network alias and its VDN identity.
type SourceNetwork struct {
	Network       types.NamespacedName
	NetworkUID    types.UID
	VDN           string
	VDNUID        types.UID
	VDNGeneration int64
}

type SourceInterface struct {
	Interface   types.NamespacedName
	UID         types.UID
	PortGroupID string
	SourceNetwork
	IPs []string
}

type SourceAllocation struct {
	Allocation types.NamespacedName
	UID        types.UID
	SourceNetwork
	IP string
}

type SourceVIP struct {
	Service types.NamespacedName
	UID     types.UID
	IP      string
}

// SourceInventory is separate from staging references: an absent reservation
// must never cause its source address to disappear from the expected set.
// Issues must be empty before callers use the inventory as a cutover gate.
type SourceInventory struct {
	Interfaces  []SourceInterface
	Allocations []SourceAllocation
	VIPs        []SourceVIP
	Issues      []Blocker

	namespaceUIDs map[string]types.UID
}

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=networkinterfaces;ipaddressallocations,verbs=list
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=services,verbs=list

// DiscoverNamespaces reads live Net Operator interfaces, legacy allocations and
// Service VIPs across the requested namespace batch. Use a direct API reader and
// retain workload admission protection through discovery, verification and cutover.
// This inventory covers tenant Pods and VMs. Infrastructure Execute must also
// verify CPVM interface coverage against the WCP inventory.
func DiscoverNamespaces(ctx context.Context, reader client.Reader, namespaces []string) (SourceInventory, error) {
	var result SourceInventory
	if reader == nil || len(namespaces) == 0 {
		return result, fmt.Errorf("reader and namespace batch are required")
	}
	result.namespaceUIDs = make(map[string]types.UID, len(namespaces))
	networks := sourceNetworkCache{}
	seen := map[string]bool{}
	for _, ns := range namespaces {
		if len(validation.IsDNS1123Label(ns)) != 0 || seen[ns] {
			return SourceInventory{}, fmt.Errorf("invalid or duplicate namespace %q", ns)
		}
		seen[ns] = true
	}
	issue := func(ref types.NamespacedName, reason string) {
		result.Issues = append(result.Issues, Blocker{ref, reason})
	}
	for _, ns := range namespaces {
		var namespace corev1.Namespace
		if err := reader.Get(ctx, types.NamespacedName{Name: ns}, &namespace); err != nil {
			return SourceInventory{}, fmt.Errorf("reading namespace %s: %w", ns, err)
		}
		result.namespaceUIDs[ns] = namespace.UID
		if !namespace.DeletionTimestamp.IsZero() {
			issue(types.NamespacedName{Name: ns}, "NamespaceDeleting")
		}
		var interfaces netop.NetworkInterfaceList
		if err := reader.List(ctx, &interfaces, client.InNamespace(ns)); err != nil {
			return SourceInventory{}, fmt.Errorf("listing interfaces in %s: %w", ns, err)
		}
		if err := checkWorkloadCoverage(ctx, reader, ns, interfaces.Items, &result); err != nil {
			return SourceInventory{}, err
		}
		for _, ni := range interfaces.Items {
			ref := types.NamespacedName{Namespace: ns, Name: ni.Name}
			if ni.UID == "" || !ni.DeletionTimestamp.IsZero() {
				issue(ref, "InterfaceIdentityUnresolved")
				continue
			}
			if ni.Spec.NetworkName == "" {
				issue(ref, "InterfaceNetworkUnresolved")
				continue
			}
			networkRef := types.NamespacedName{Namespace: ns, Name: ni.Spec.NetworkName}
			network, err := networks.resolve(ctx, reader, networkRef)
			if err != nil {
				return SourceInventory{}, err
			}
			if network.reason != "" {
				issue(ref, network.reason)
				continue
			}
			ips := make([]string, 0, len(ni.Status.IPConfigs))
			ipv4Mode := ni.Status.IPAssignmentMode
			if ipv4Mode == "" {
				ipv4Mode = network.ipv4Mode
			}
			switch ipv4Mode {
			case "", netop.NetworkInterfaceIPAssignmentModeStaticPool,
				netop.NetworkInterfaceIPAssignmentModeDHCP, netop.NetworkInterfaceIPAssignmentModeNone:
			default:
				issue(ref, "InterfaceAssignmentModeUnsupported")
				continue
			}
			for _, cfg := range ni.Status.IPConfigs {
				if cfg.IPFamily == corev1.IPv6Protocol {
					continue
				}
				if cfg.IPFamily != corev1.IPv4Protocol || !validIPs([]string{cfg.IP}) {
					issue(ref, "InterfaceAddressInvalid")
					continue
				}
				ips = append(ips, cfg.IP)
			}
			if len(ips) == 0 && (ipv4Mode == netop.NetworkInterfaceIPAssignmentModeNone || ni.Spec.IPFamilyPolicy == netop.NetworkInterfaceIPFamilyPolicyIPv6Only) {
				continue
			}
			// DHCP assignment can happen outside the NetworkInterface controller.
			// Preserve reported leases and require verification if no IPv4 is visible.
			if !validIPs(ips) {
				issue(ref, "InterfaceAddressesUnresolved")
			}
			isReady := false
			for _, c := range ni.Status.Conditions {
				if c.Type == netop.NetworkInterfaceReady {
					isReady = c.Status == corev1.ConditionTrue
				}
			}
			if !isReady {
				issue(ref, "SourceInterfaceNotReady")
			}
			sort.Strings(ips)
			result.Interfaces = append(result.Interfaces, SourceInterface{Interface: ref, UID: ni.UID, PortGroupID: ni.Status.NetworkID, SourceNetwork: network.source, IPs: ips})
		}
		var allocations netop.IPAddressAllocationList
		if err := reader.List(ctx, &allocations, client.InNamespace(ns)); err != nil {
			return SourceInventory{}, fmt.Errorf("listing legacy IP allocations in %s: %w", ns, err)
		}
		for _, allocation := range allocations.Items {
			ref := client.ObjectKeyFromObject(&allocation)
			if allocation.UID == "" || !allocation.DeletionTimestamp.IsZero() {
				issue(ref, "SourceAllocationIdentityUnresolved")
				continue
			}
			pool := allocation.Spec.PoolRef
			if pool.APIGroup == nil || *pool.APIGroup != netop.GroupName || pool.Kind != "Network" || pool.Name == "" {
				issue(ref, "SourceAllocationNetworkUnresolved")
				continue
			}
			network, err := networks.resolve(ctx, reader, types.NamespacedName{Namespace: ns, Name: pool.Name})
			if err != nil {
				return SourceInventory{}, err
			}
			if network.reason != "" {
				issue(ref, network.reason)
				continue
			}
			ip := allocation.Status.IPAddress
			if addr, err := netip.ParseAddr(ip); err == nil && addr.Is6() {
				continue
			}
			if !validIPs([]string{ip}) || (allocation.Spec.RequestedIP != "" && allocation.Spec.RequestedIP != ip) {
				issue(ref, "SourceAllocationAddressUnresolved")
				continue
			}
			isReady := false
			for _, condition := range allocation.Status.Conditions {
				if condition.Type == netop.IPAddressAllocationReady {
					isReady = condition.Status == corev1.ConditionTrue
				}
			}
			if !isReady {
				issue(ref, "SourceAllocationNotReady")
			}
			result.Allocations = append(result.Allocations, SourceAllocation{Allocation: ref, UID: allocation.UID, SourceNetwork: network.source, IP: ip})
		}
		var services corev1.ServiceList
		if err := reader.List(ctx, &services, client.InNamespace(ns)); err != nil {
			return SourceInventory{}, fmt.Errorf("listing Services in %s: %w", ns, err)
		}
		for _, svc := range services.Items {
			if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
				continue
			}
			ref := types.NamespacedName{Namespace: ns, Name: svc.Name}
			if svc.UID == "" || !svc.DeletionTimestamp.IsZero() {
				issue(ref, "ServiceIdentityUnresolved")
				continue
			}
			if len(svc.Status.LoadBalancer.Ingress) == 0 {
				issue(ref, "ServiceVIPUnresolved")
			}
			ips := []string{}
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ip, err := netip.ParseAddr(ingress.IP); err == nil && ip.Is6() {
					continue
				}
				if !validIPs([]string{ingress.IP}) {
					issue(ref, "ServiceVIPUnresolved")
					continue
				}
				ips = append(ips, ingress.IP)
			}
			if len(ips) > 0 && !validIPs(ips) {
				issue(ref, "ServiceVIPDuplicate")
			}
			for _, ip := range ips {
				result.VIPs = append(result.VIPs, SourceVIP{Service: ref, UID: svc.UID, IP: ip})
			}
		}
	}
	sort.Slice(result.Interfaces, func(i, j int) bool {
		return result.Interfaces[i].Interface.String() < result.Interfaces[j].Interface.String()
	})
	sort.Slice(result.Allocations, func(i, j int) bool {
		return result.Allocations[i].Allocation.String() < result.Allocations[j].Allocation.String()
	})
	sort.Slice(result.VIPs, func(i, j int) bool {
		a, b := result.VIPs[i], result.VIPs[j]
		if a.Service == b.Service {
			return a.IP < b.IP
		}
		return a.Service.String() < b.Service.String()
	})
	sort.Slice(result.Issues, func(i, j int) bool {
		a, b := result.Issues[i], result.Issues[j]
		if a.Resource == b.Resource {
			return a.Reason < b.Reason
		}
		return a.Resource.String() < b.Resource.String()
	})
	return result, nil
}

type resolvedNetwork struct {
	source   SourceNetwork
	ipv4Mode netop.NetworkInterfaceIPAssignmentMode
	reason   string
}

// Each discovery pass resolves a shared Network once, including on a fresh check before cutover.
type sourceNetworkCache map[types.NamespacedName]resolvedNetwork

func (c sourceNetworkCache) resolve(ctx context.Context, reader client.Reader, ref types.NamespacedName) (resolvedNetwork, error) {
	if cached, ok := c[ref]; ok {
		return cached, nil
	}
	var network netop.Network
	err := reader.Get(ctx, ref, &network)
	if err != nil && !apierrors.IsNotFound(err) {
		return resolvedNetwork{}, fmt.Errorf("reading source Network %s: %w", ref, err)
	}
	p := network.Spec.ProviderRef
	if apierrors.IsNotFound(err) || network.Spec.Type != netop.NetworkTypeVDS || p.APIGroup != netop.GroupName || p.Kind != "VSphereDistributedNetwork" || p.Name == "" || p.Namespace != "" || (p.APIVersion != "" && p.APIVersion != "v1alpha1" && p.APIVersion != netop.SchemeGroupVersion.String()) || network.UID == "" || !network.DeletionTimestamp.IsZero() {
		c[ref] = resolvedNetwork{reason: "SourceNetworkUnresolved"}
		return c[ref], nil
	}
	var vdn netop.VSphereDistributedNetwork
	err = reader.Get(ctx, types.NamespacedName{Name: p.Name}, &vdn)
	if err != nil && !apierrors.IsNotFound(err) {
		return resolvedNetwork{}, fmt.Errorf("reading source VDN %s: %w", p.Name, err)
	}
	if apierrors.IsNotFound(err) || vdn.UID == "" || !vdn.DeletionTimestamp.IsZero() {
		c[ref] = resolvedNetwork{reason: "SourceVDNUnresolved"}
		return c[ref], nil
	}
	c[ref] = resolvedNetwork{source: SourceNetwork{Network: ref, NetworkUID: network.UID, VDN: vdn.Name, VDNUID: vdn.UID, VDNGeneration: vdn.Generation},
		ipv4Mode: netop.NetworkInterfaceIPAssignmentMode(vdn.Spec.IPAssignmentMode)}
	return c[ref], nil
}
