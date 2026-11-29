package infra

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
)

// occupyTCPPort binds a TCP port on the loopback interface and returns it
// together with a closer. Tests use ephemeral ports so they never depend on a
// particular port being free on the machine.
func occupyTCPPort(t *testing.T) (port int, closeListener func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a temporary TCP listener: %v", err)
	}
	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		closeListenerErr := listener.Close()
		t.Fatalf("TCP listener address is not a *net.TCPAddr: %T (close error: %v)", listener.Addr(), closeListenerErr)
	}
	return tcpAddr.Port, func() {
		if closeErr := listener.Close(); closeErr != nil {
			t.Errorf("closing the occupied TCP listener: %v", closeErr)
		}
	}
}

// occupyUDPPort binds a UDP port on the loopback interface and returns it
// together with a closer.
func occupyUDPPort(t *testing.T) (port int, closeConn func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("binding a temporary UDP socket: %v", err)
	}
	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		closeConnErr := conn.Close()
		t.Fatalf("UDP socket address is not a *net.UDPAddr: %T (close error: %v)", conn.LocalAddr(), closeConnErr)
	}
	return udpAddr.Port, func() {
		if closeErr := conn.Close(); closeErr != nil {
			t.Errorf("closing the occupied UDP socket: %v", closeErr)
		}
	}
}

func TestIsTCPPortInUse(t *testing.T) {
	port, closeListener := occupyTCPPort(t)

	inUse, err := IsTCPPortInUse(port)
	if err != nil {
		t.Fatalf("IsTCPPortInUse(%d) while the port was occupied: %v", port, err)
	}
	if !inUse {
		t.Errorf("IsTCPPortInUse(%d) = false while a listener holds the port, want true", port)
	}

	closeListener()

	inUse, err = IsTCPPortInUse(port)
	if err != nil {
		t.Fatalf("IsTCPPortInUse(%d) after closing the listener: %v", port, err)
	}
	if inUse {
		t.Errorf("IsTCPPortInUse(%d) = true after the listener was closed, want false", port)
	}
}

func TestIsUDPPortInUse(t *testing.T) {
	port, closeConn := occupyUDPPort(t)

	inUse, err := IsUDPPortInUse(port)
	if err != nil {
		t.Fatalf("IsUDPPortInUse(%d) while the port was occupied: %v", port, err)
	}
	if !inUse {
		t.Errorf("IsUDPPortInUse(%d) = false while a socket holds the port, want true", port)
	}

	closeConn()

	inUse, err = IsUDPPortInUse(port)
	if err != nil {
		t.Fatalf("IsUDPPortInUse(%d) after closing the socket: %v", port, err)
	}
	if inUse {
		t.Errorf("IsUDPPortInUse(%d) = true after the socket was closed, want false", port)
	}
}

func TestIsPortInUseRejectsInvalidPorts(t *testing.T) {
	for _, port := range []int{0, -1, 65536, 70000} {
		if _, err := IsTCPPortInUse(port); err == nil {
			t.Errorf("IsTCPPortInUse(%d) returned no error, want an out-of-range error", port)
		}
		if _, err := IsUDPPortInUse(port); err == nil {
			t.Errorf("IsUDPPortInUse(%d) returned no error, want an out-of-range error", port)
		}
	}
}

func TestFindAvailablePort(t *testing.T) {
	occupied, closeListener := occupyTCPPort(t)

	found, err := FindAvailablePort(occupied, 50)
	if err != nil {
		t.Fatalf("FindAvailablePort(%d, 50): %v", occupied, err)
	}
	if found == occupied {
		t.Errorf("FindAvailablePort(%d, 50) returned the occupied port %d", occupied, found)
	}
	if found < occupied {
		t.Errorf("FindAvailablePort(%d, 50) scanned downwards and returned %d", occupied, found)
	}
	if found > 65535 {
		t.Fatalf("FindAvailablePort(%d, 50) returned an invalid port %d", occupied, found)
	}

	// The returned port must really be bindable for both protocols.
	tcpListener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(found)))
	if err != nil {
		t.Errorf("the recommended TCP port %d is not actually free: %v", found, err)
	} else if closeErr := tcpListener.Close(); closeErr != nil {
		t.Errorf("closing the verification TCP listener on port %d: %v", found, closeErr)
	}
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{Port: found})
	if err != nil {
		t.Errorf("the recommended UDP port %d is not actually free: %v", found, err)
	} else if closeErr := udpConn.Close(); closeErr != nil {
		t.Errorf("closing the verification UDP socket on port %d: %v", found, closeErr)
	}

	closeListener()
}

func TestFindAvailablePortClampsToValidRange(t *testing.T) {
	// Scanning from near the top must not overflow past 65535.
	found, err := FindAvailablePort(65535, 100)
	if err != nil {
		t.Logf("no free port near the top of the range; the clamp still behaved correctly: %v", err)
		return
	}
	if found != 65535 {
		t.Errorf("FindAvailablePort(65535, 100) = %d, want 65535", found)
	}
}

func TestFindAvailablePortErrors(t *testing.T) {
	if _, err := FindAvailablePort(0, 10); err == nil {
		t.Error("FindAvailablePort(0, 10) returned no error, want an out-of-range error")
	}
	if _, err := FindAvailablePort(70000, 10); err == nil {
		t.Error("FindAvailablePort(70000, 10) returned no error, want an out-of-range error")
	}
	if _, err := FindAvailablePort(25565, 0); err == nil {
		t.Error("FindAvailablePort(25565, 0) returned no error, want a maxScan error")
	}
	if _, err := FindAvailablePort(25565, -5); err == nil {
		t.Error("FindAvailablePort(25565, -5) returned no error, want a maxScan error")
	}

	// Exhausted range: nothing above 65535 exists.
	if _, err := FindAvailablePort(65535, 1); err != nil {
		t.Logf("port 65535 is occupied on this machine, which is a valid exhausted-range case: %v", err)
	} else {
		t.Log("port 65535 happened to be free; the exhausted-range path is covered by the invalid-argument cases above")
	}
}

func TestFindAvailablePortExhaustedRange(t *testing.T) {
	// A range of size 1 whose only candidate is occupied must report exhaustion.
	// Keeping the range this small avoids any assumption about which neighbouring
	// ports are free on the machine, and keeping the listener open for the whole
	// call avoids a race with other processes.
	port, closeListener := occupyTCPPort(t)
	defer closeListener()

	_, err := FindAvailablePort(port, 1)
	if err == nil {
		t.Fatalf("FindAvailablePort(%d, 1) succeeded although the only candidate is occupied", port)
	}
	if !errors.Is(err, errPortsExhausted) {
		t.Errorf("FindAvailablePort(%d, 1) error does not wrap errPortsExhausted: %v", port, err)
	}
	if !strings.Contains(err.Error(), "no free port found in range") {
		t.Errorf("error %q does not describe the scanned range", err.Error())
	}
}

func TestCheckMinecraftPortFree(t *testing.T) {
	// Find a port that is free for both protocols, then check it. This never
	// assumes 25565 is available on the test machine.
	requested, err := FindAvailablePort(40000, 200)
	if err != nil {
		t.Fatalf("finding a free port to test with: %v", err)
	}

	result, err := CheckMinecraftPort(requested)
	if err != nil {
		t.Fatalf("CheckMinecraftPort(%d) on a free port: %v", requested, err)
	}
	if result.Requested != requested {
		t.Errorf("Requested = %d, want %d", result.Requested, requested)
	}
	if result.RequestedInUse {
		t.Errorf("RequestedInUse = true for the free port %d", requested)
	}
	if result.Recommended != requested {
		t.Errorf("Recommended = %d for the free port %d, want the requested port itself", result.Recommended, requested)
	}
	if result.ScanExhausted {
		t.Errorf("ScanExhausted = true for the free port %d", requested)
	}
}

func TestCheckMinecraftPortInUse(t *testing.T) {
	port, closeListener := occupyTCPPort(t)
	defer closeListener()

	result, err := CheckMinecraftPort(port)
	if err != nil {
		t.Fatalf("CheckMinecraftPort(%d) on an occupied port: %v", port, err)
	}
	if result.Requested != port {
		t.Errorf("Requested = %d, want %d", result.Requested, port)
	}
	if !result.RequestedInUse {
		t.Errorf("RequestedInUse = false although port %d is bound", port)
	}
	if result.Recommended == port {
		t.Errorf("Recommended = %d, want a different port than the occupied one", result.Recommended)
	}
	if result.Recommended <= port {
		t.Errorf("Recommended = %d, want a port above the requested %d", result.Recommended, port)
	}
	if result.ScanExhausted {
		t.Errorf("ScanExhausted = true, want a recommendation for port %d", port)
	}
}

func TestCheckGeyserPort(t *testing.T) {
	port, closeConn := occupyUDPPort(t)
	defer closeConn()

	result, err := CheckGeyserPort(port)
	if err != nil {
		t.Fatalf("CheckGeyserPort(%d) on an occupied UDP port: %v", port, err)
	}
	if !result.RequestedInUse {
		t.Errorf("RequestedInUse = false although UDP port %d is bound", port)
	}
	if result.Recommended <= port {
		t.Errorf("Recommended = %d, want a port above the requested %d", result.Recommended, port)
	}

	// A free port must be recommended unchanged.
	free, err := FindAvailablePort(40000, 200)
	if err != nil {
		t.Fatalf("finding a free port to test with: %v", err)
	}
	freeResult, err := CheckGeyserPort(free)
	if err != nil {
		t.Fatalf("CheckGeyserPort(%d) on a free port: %v", free, err)
	}
	if freeResult.RequestedInUse {
		t.Errorf("RequestedInUse = true for the free port %d", free)
	}
	if freeResult.Recommended != free {
		t.Errorf("Recommended = %d for the free port %d, want the requested port itself", freeResult.Recommended, free)
	}
}

func TestCheckMinecraftPortInvalid(t *testing.T) {
	if _, err := CheckMinecraftPort(0); err == nil {
		t.Error("CheckMinecraftPort(0) returned no error, want an out-of-range error")
	}
	if _, err := CheckMinecraftPort(70000); err == nil {
		t.Error("CheckMinecraftPort(70000) returned no error, want an out-of-range error")
	}
	if _, err := CheckGeyserPort(0); err == nil {
		t.Error("CheckGeyserPort(0) returned no error, want an out-of-range error")
	}
}
