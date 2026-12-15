package netinfo

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

var (
	tailscaleIPv4Prefix = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6Prefix = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// MeshStatus summarizes local Tailscale network availability on the host.
type MeshStatus struct {
	Detected          bool     `json:"detected"`
	IPv4              []string `json:"ipv4"`
	IPv6              []string `json:"ipv6"`
	InterfaceName     string   `json:"interfaceName,omitempty"`
	TailscaleOnlyMode bool     `json:"tailscaleOnlyMode"`
	ListenAddr        string   `json:"listenAddr"`
	SuggestedBindFlag string   `json:"suggestedBindFlag,omitempty"`
}

// Detect inspects active network interfaces for Tailscale CGNAT/ULA addresses.
func Detect(listenAddr string, tailscaleOnly bool) MeshStatus {
	status := MeshStatus{
		IPv4:              []string{},
		IPv6:              []string{},
		TailscaleOnlyMode: tailscaleOnly,
		ListenAddr:        listenAddr,
	}

	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		port = "8480"
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return status
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := extractAddr(addr)
			if !ip.IsValid() {
				continue
			}
			if tailscaleIPv4Prefix.Contains(ip) {
				status.Detected = true
				if status.InterfaceName == "" {
					status.InterfaceName = iface.Name
				}
				status.IPv4 = append(status.IPv4, ip.String())
			} else if tailscaleIPv6Prefix.Contains(ip) {
				status.Detected = true
				if status.InterfaceName == "" {
					status.InterfaceName = iface.Name
				}
				status.IPv6 = append(status.IPv6, ip.String())
			}
		}
	}

	if len(status.IPv4) > 0 {
		status.SuggestedBindFlag = fmt.Sprintf("-addr %s:%s", status.IPv4[0], port)
	}
	return status
}

// IsLocalOrTailscale returns true if remoteAddr originates from localhost/loopback or Tailscale space.
func IsLocalOrTailscale(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	// Strip IPv6 zone identifier if present (e.g. fe80::1%utun4)
	if idx := strings.IndexByte(host, '%'); idx != -1 {
		host = host[:idx]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || tailscaleIPv4Prefix.Contains(addr) || tailscaleIPv6Prefix.Contains(addr)
}

func extractAddr(a net.Addr) netip.Addr {
	switch v := a.(type) {
	case *net.IPNet:
		ip, ok := netip.AddrFromSlice(v.IP)
		if ok {
			return ip.Unmap()
		}
	case *net.IPAddr:
		ip, ok := netip.AddrFromSlice(v.IP)
		if ok {
			return ip.Unmap()
		}
	}
	return netip.Addr{}
}
