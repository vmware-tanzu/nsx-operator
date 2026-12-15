// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"net"
	"net/netip"
	"strings"

	"github.com/apparentlymart/go-cidr/cidr"
)

// matchesReservationIPs accepts the CRD's host, range and CIDR encodings.
// expected contains validated, individual IPv4 addresses from the live inventory.
func matchesReservationIPs(observed, expected []string) bool {
	if len(expected) == 0 {
		return false
	}
	remaining := make(map[netip.Addr]struct{}, len(expected))
	for _, value := range expected {
		ip, err := netip.ParseAddr(value)
		if err != nil {
			return false
		}
		remaining[ip] = struct{}{}
	}
	for _, value := range observed {
		first, last := reservationBounds(value)
		if !first.Is4() || !last.Is4() || last.Less(first) {
			return false
		}
		// Stop at the first extra or repeated address, even for a large range.
		for ip := first; ; ip = ip.Next() {
			if _, found := remaining[ip]; !found {
				return false
			}
			delete(remaining, ip)
			if ip == last {
				break
			}
		}
	}
	return len(remaining) == 0
}

func reservationBounds(value string) (netip.Addr, netip.Addr) {
	if first, last, isRange := strings.Cut(value, "-"); isRange {
		start, _ := netip.ParseAddr(first)
		end, _ := netip.ParseAddr(last)
		return start, end
	}
	if addr, err := netip.ParseAddr(value); err == nil {
		return addr, addr
	}
	if _, network, err := net.ParseCIDR(value); err == nil {
		if _, width := network.Mask.Size(); width != net.IPv4len*8 {
			return netip.Addr{}, netip.Addr{}
		}
		first, last := cidr.AddressRange(network)
		start, _ := netip.AddrFromSlice(first)
		end, _ := netip.AddrFromSlice(last)
		return start, end
	}
	return netip.Addr{}, netip.Addr{}
}
