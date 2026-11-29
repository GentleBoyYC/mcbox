package infra

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
)

const (
	// ProtocolTCP and ProtocolUDP are the two values PortStatus.Protocol may
	// hold.
	ProtocolTCP = "tcp"
	ProtocolUDP = "udp"

	// minPortNumber and maxPortNumber are the bounds of a valid TCP/UDP port.
	minPortNumber = 1
	maxPortNumber = 65535

	// defaultPortScanAttempts caps how far CheckMinecraftPort and CheckGeyserPort
	// search above the requested port before giving up.
	defaultPortScanAttempts = 100

	// windowsWSAEADDRINUSE is the Winsock "address already in use" code. Windows
	// bind errors are not translated into syscall.EADDRINUSE (which resolves to
	// WSAEACCES and does not match a bind conflict), and syscall does not export
	// WSAEADDRINUSE at all, so the numeric value is matched explicitly. This
	// keeps the file build-tag free.
	windowsWSAEADDRINUSE = 10048
)

// errPortsExhausted reports that every port of a scanned range is occupied.
var errPortsExhausted = errors.New("all candidate ports are already in use")

// inUseErrorMarkers are the message fragments operating systems use for a bind
// conflict. Matching them is the last resort of isAddrInUse for platforms whose
// errno is not recognised; it is never the only check.
var inUseErrorMarkers = []string{
	"address already in use",
	"only one usage of each socket address",
}

// PortStatus describes an availability probe result.
type PortStatus struct {
	Port     int
	Protocol string // "tcp" or "udp"
	InUse    bool
}

// IsTCPPortInUse reports whether the given TCP port is already bound on the
// host.
//
// The port counts as in use when any of the local addresses a server could bind
// (wildcard, 0.0.0.0, 127.0.0.1 and ::1) is already taken. Probing more than one
// address is what makes the answer correct on every platform: on Linux a
// listener on 0.0.0.0 also blocks 127.0.0.1, while on Windows a listener on
// 127.0.0.1 does not block a wildcard bind, so a single probe would miss it.
//
// A non-nil error means the probe itself failed (for example because no local
// address could be bound at all); in that case the boolean result is false and
// must not be treated as "free".
func IsTCPPortInUse(port int) (bool, error) {
	return portInUse(port, ProtocolTCP)
}

// IsUDPPortInUse reports whether the given UDP port is already bound on the
// host.
//
// It follows the same multi-address strategy as IsTCPPortInUse. UDP has no
// TIME_WAIT, so closing the probe socket releases the port immediately and the
// answer is reliable.
func IsUDPPortInUse(port int) (bool, error) {
	return portInUse(port, ProtocolUDP)
}

// FindAvailablePort starts at start and scans upward (up to maxScan attempts)
// returning the first port that is free for BOTH TCP and UDP.
//
// Requiring both protocols frees the caller from tracking which protocol a
// port is meant for: a recommendation is then safe for the Java port, the
// Bedrock port and anything else that might later share the number.
//
// The scan never leaves the valid port range; when maxScan would run past 65535
// the range is shortened. If every candidate is occupied the error wraps
// errPortsExhausted and names the scanned range.
func FindAvailablePort(start int, maxScan int) (int, error) {
	if err := validatePort(start); err != nil {
		return 0, fmt.Errorf("finding an available port: %w", err)
	}
	if maxScan < 1 {
		return 0, fmt.Errorf("finding an available port from %d: maxScan must be at least 1, got %d", start, maxScan)
	}

	end := start + maxScan - 1
	if end > maxPortNumber {
		end = maxPortNumber
	}

	var lastProbeErr error
	for port := start; port <= end; port++ {
		free, err := portFree(port)
		if err != nil {
			// Keep scanning: one port whose probe failed must not hide a free
			// port further up. The error is retained for the final report.
			lastProbeErr = err
			continue
		}
		if free {
			return port, nil
		}
	}

	if lastProbeErr != nil {
		return 0, fmt.Errorf("no free port found in range %d-%d: %w (last probe error: %v)", start, end, errPortsExhausted, lastProbeErr)
	}
	return 0, fmt.Errorf("no free port found in range %d-%d: %w", start, end, errPortsExhausted)
}

// PortCheckResult is the outcome of a pre-flight port inspection.
type PortCheckResult struct {
	Requested      int
	RequestedInUse bool
	Recommended    int
	ScanExhausted  bool
}

// CheckMinecraftPort checks the requested port; if it is occupied it scans
// upward and returns a recommendation (e.g. 25565 -> 25566).
//
// Both protocols are inspected, so the verdict is safe for a server that serves
// Java on TCP and Bedrock on UDP under the same number. Recommended equals
// Requested when the port is free; otherwise it is the first port above
// Requested that is free for both protocols.
//
// When no port could be recommended, ScanExhausted is true, Recommended is 0 and
// the returned error explains why. The error is also non-nil for an invalid
// requested port.
func CheckMinecraftPort(requested int) (PortCheckResult, error) {
	return checkRequestedPort(requested)
}

// CheckGeyserPort is the same for the Bedrock UDP port (default 19132). It
// shares CheckMinecraftPort's implementation, so a recommendation is free for
// TCP as well and can be reused if Geyser is later disabled.
func CheckGeyserPort(requested int) (PortCheckResult, error) {
	return checkRequestedPort(requested)
}

// checkRequestedPort implements the shared pre-flight logic of
// CheckMinecraftPort and CheckGeyserPort.
func checkRequestedPort(requested int) (PortCheckResult, error) {
	if err := validatePort(requested); err != nil {
		return PortCheckResult{}, fmt.Errorf("checking port %d: %w", requested, err)
	}

	inUse, err := portInUseAnyProtocol(requested)
	if err != nil {
		return PortCheckResult{}, fmt.Errorf("checking whether port %d is already in use: %w", requested, err)
	}

	result := PortCheckResult{
		Requested:      requested,
		RequestedInUse: inUse,
		Recommended:    requested,
	}
	if !inUse {
		return result, nil
	}

	if requested >= maxPortNumber {
		result.Recommended = 0
		result.ScanExhausted = true
		return result, fmt.Errorf("port %d is in use and there is no higher port to recommend: %w", requested, errPortsExhausted)
	}

	recommended, scanErr := FindAvailablePort(requested+1, defaultPortScanAttempts)
	if scanErr != nil {
		result.Recommended = 0
		result.ScanExhausted = true
		return result, fmt.Errorf("port %d is in use and no alternative above it is available: %w", requested, scanErr)
	}
	result.Recommended = recommended
	return result, nil
}

// portInUseAnyProtocol reports whether the port is bound for TCP or for UDP.
func portInUseAnyProtocol(port int) (bool, error) {
	tcpInUse, err := IsTCPPortInUse(port)
	if err != nil {
		return false, err
	}
	if tcpInUse {
		return true, nil
	}
	udpInUse, err := IsUDPPortInUse(port)
	if err != nil {
		return false, err
	}
	return udpInUse, nil
}

// portFree reports whether the port can be bound for both TCP and UDP.
func portFree(port int) (bool, error) {
	inUse, err := portInUseAnyProtocol(port)
	if err != nil {
		return false, err
	}
	return !inUse, nil
}

// portInUse probes the given protocol on port using every local address a
// server might bind.
func portInUse(port int, protocol string) (bool, error) {
	if err := validatePort(port); err != nil {
		return false, fmt.Errorf("checking %s port availability: %w", protocol, err)
	}

	var (
		addrs []string
		probe func(addr string) (bool, error)
	)
	switch protocol {
	case ProtocolTCP:
		addrs, probe = tcpProbeAddrs(port), probeTCPAddr
	case ProtocolUDP:
		addrs, probe = udpProbeAddrs(port), probeUDPAddr
	default:
		return false, fmt.Errorf("checking port availability: unsupported protocol %q (want %q or %q)", protocol, ProtocolTCP, ProtocolUDP)
	}

	inUse, probed, err := probeAddresses(addrs, probe)
	if inUse {
		return true, nil
	}
	if !probed {
		if err == nil {
			err = errors.New("no local address could be bound")
		}
		return false, fmt.Errorf("checking whether %s port %d is in use: %w", protocol, port, err)
	}
	return false, nil
}

// probeAddresses binds each address in turn and reports whether any of them is
// already taken. probed tells whether at least one address could be bound and
// released, which distinguishes "port is free" from "nothing could be tested".
func probeAddresses(addrs []string, probe func(addr string) (bool, error)) (inUse bool, probed bool, firstErr error) {
	for _, addr := range addrs {
		addrInUse, err := probe(addr)
		if addrInUse {
			return true, true, nil
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		probed = true
	}
	return false, probed, firstErr
}

// tcpProbeAddrs returns the TCP addresses that together cover every way a
// listener can occupy port locally.
func tcpProbeAddrs(port int) []string {
	return []string{
		fmt.Sprintf(":%d", port),          // wildcard, dual stack
		fmt.Sprintf("0.0.0.0:%d", port),   // IPv4 wildcard
		fmt.Sprintf("127.0.0.1:%d", port), // IPv4 loopback
		fmt.Sprintf("[::1]:%d", port),     // IPv6 loopback
	}
}

// udpProbeAddrs returns the UDP counterpart of tcpProbeAddrs.
func udpProbeAddrs(port int) []string {
	return []string{
		fmt.Sprintf(":%d", port),
		fmt.Sprintf("0.0.0.0:%d", port),
		fmt.Sprintf("127.0.0.1:%d", port),
		fmt.Sprintf("[::1]:%d", port),
	}
}

// probeTCPAddr reports whether a TCP listener can be bound to addr. A successful
// bind means the address is free, so the listener is closed again immediately.
func probeTCPAddr(addr string) (bool, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		if isAddrInUse(err) {
			return true, nil
		}
		return false, fmt.Errorf("binding TCP address %s: %w", addr, err)
	}
	if closeErr := listener.Close(); closeErr != nil {
		return false, fmt.Errorf("closing TCP probe listener on %s: %w", addr, closeErr)
	}
	return false, nil
}

// probeUDPAddr reports whether a UDP socket can be bound to addr.
func probeUDPAddr(addr string) (bool, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return false, fmt.Errorf("resolving UDP address %s: %w", addr, err)
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		if isAddrInUse(err) {
			return true, nil
		}
		return false, fmt.Errorf("binding UDP address %s: %w", addr, err)
	}
	if closeErr := conn.Close(); closeErr != nil {
		return false, fmt.Errorf("closing UDP probe socket on %s: %w", addr, closeErr)
	}
	return false, nil
}

// isAddrInUse reports whether a bind error means the address is already taken.
// Errors that mean something else (permission denied, IPv6 unavailable) are
// deliberately not classified as "in use" so that they surface as real errors.
func isAddrInUse(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if uint64(errno) == windowsWSAEADDRINUSE {
			return true
		}
	}
	message := strings.ToLower(err.Error())
	for _, marker := range inUseErrorMarkers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// validatePort rejects ports that cannot be bound.
func validatePort(port int) error {
	if port < minPortNumber || port > maxPortNumber {
		return fmt.Errorf("port %d is out of range: valid ports are %d-%d", port, minPortNumber, maxPortNumber)
	}
	return nil
}
