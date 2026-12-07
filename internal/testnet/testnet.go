// Package testnet holds network helpers shared by tests.
package testnet

import (
	"math/rand/v2"
	"net"
	"strconv"
	"testing"
)

// FreeUDPPort returns a free UDP port on 127.0.0.1 below the ephemeral ranges
// (32768 and up on Linux, 49152 and up elsewhere), so outgoing sockets do not
// take it. A TCP listener on the same number reserves it until the test ends:
// the UDP listener under test can still bind it, while other callers of this
// helper, in any package or test process, skip it. A test that binds the port
// must not run in parallel with tests that start processes: a child forked
// while the probe or listener is open keeps the port bound until it execs.
func FreeUDPPort(t testing.TB) int {
	t.Helper()
	for range 100 {
		port := 20000 + rand.IntN(12000) //nolint:gosec // G404: a test port needs no secure randomness
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		reservation, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = reservation.Close() })
		if conn, err := net.ListenPacket("udp", addr); err == nil {
			_ = conn.Close()
			return port
		}
	}
	t.Fatal("no free UDP port below the ephemeral range")
	return 0
}
