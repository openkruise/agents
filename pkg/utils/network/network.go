/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package network provides shared address helpers for listen addresses,
// interface resolution, and CIDR/FQDN classification.
package network

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// ListenAddress returns a TCP listen address for host and port.
// An empty host yields ":port", which listens on all local addresses.
func ListenAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// ResolveNetworkInterfaceAddress returns a single global-unicast address on the
// named interface, preferring IPv4 over IPv6. Multiple addresses in the preferred
// available family are rejected. An empty name returns an empty address.
func ResolveNetworkInterfaceAddress(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return "", fmt.Errorf("find network interface %q: %w", name, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", fmt.Errorf("list addresses for network interface %q: %w", name, err)
	}
	return chooseInterfaceAddress(name, iface.Flags, addrs)
}

// chooseInterfaceAddress selects a global-unicast address from an up interface.
// IPv4 is preferred regardless of address order; IPv6 is used only when no IPv4
// address qualifies. It rejects down interfaces, no qualifying addresses, and
// multiple qualifying addresses in the preferred available family.
func chooseInterfaceAddress(name string, flags net.Flags, addrs []net.Addr) (string, error) {
	if flags&net.FlagUp == 0 {
		return "", fmt.Errorf("network interface %q is down", name)
	}
	var selected net.IP
	count := 0
	for _, addr := range addrs {
		var ip net.IP
		switch value := addr.(type) {
		case *net.IPNet:
			ip = value.IP
		case *net.IPAddr:
			ip = value.IP
		default:
			continue
		}
		// Skip non-global-unicast addresses and, once IPv4 is selected, any IPv6 address.
		if !ip.IsGlobalUnicast() || (selected.To4() != nil && ip.To4() == nil) {
			continue
		}
		if selected.To4() == nil && ip.To4() != nil {
			count = 0
		}
		selected = ip
		count++
	}
	if count > 1 {
		family := "IPv6"
		if selected.To4() != nil {
			family = "IPv4"
		}
		return "", fmt.Errorf("network interface %q has multiple global-unicast %s addresses", name, family)
	}
	if selected == nil {
		return "", fmt.Errorf("network interface %q has no global-unicast IPv4 or IPv6 address", name)
	}
	return selected.String(), nil
}

// IsCIDROrIP returns true if the entry is a valid CIDR or bare IP address.
func IsCIDROrIP(entry string) bool {
	if _, _, err := net.ParseCIDR(entry); err == nil {
		return true
	}
	return net.ParseIP(entry) != nil
}

// fqdnRegex matches FQDNs. Wildcards are not supported: the traffic-extension
// resolves FQDNs to IPs at runtime, and wildcards cannot resolve to a concrete IP.
var fqdnRegex = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,}$`)

// IsFQDN returns true if the entry is a valid FQDN. Wildcard domains are not supported.
func IsFQDN(entry string) bool {
	return fqdnRegex.MatchString(entry)
}

// IsWildcardFQDN reports whether entry has a leading wildcard and a valid domain suffix.
func IsWildcardFQDN(entry string) bool {
	domain, wildcard := strings.CutPrefix(entry, "*.")
	return wildcard && IsFQDN(domain)
}

// SplitAllowOut separates allowOut entries into CIDR/IP entries and domain entries.
func SplitAllowOut(allowOut []string) (cidrs, domains []string) {
	for _, entry := range allowOut {
		if IsCIDROrIP(entry) {
			cidrs = append(cidrs, NormalizeToCIDR(entry))
		} else {
			domains = append(domains, entry)
		}
	}
	return cidrs, domains
}

// NormalizeToCIDR converts a bare IP to CIDR notation (/32 for IPv4, /128 for IPv6).
// Uses string notation (presence of ':') rather than To4() to correctly handle
// IPv4-mapped IPv6 addresses (e.g., "::ffff:1.2.3.4").
func NormalizeToCIDR(entry string) string {
	if _, _, err := net.ParseCIDR(entry); err == nil {
		return entry
	}
	if ip := net.ParseIP(entry); ip != nil {
		if !strings.Contains(entry, ":") {
			return entry + "/32"
		}
		return entry + "/128"
	}
	return entry
}
