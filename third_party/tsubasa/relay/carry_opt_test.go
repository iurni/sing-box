// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

type testDummyPacketIO struct{}

func (testDummyPacketIO) ReadPacket() ([]byte, error) { return nil, ErrNoPacket }
func (testDummyPacketIO) WritePacket([]byte) error    { return nil }
func (testDummyPacketIO) Close() error                { return nil }

func TestCarriedConfigStripsAlso(t *testing.T) {
	also := []netip.AddrPort{netip.MustParseAddrPort("198.51.100.10:443")}
	hop := Config{
		PSK:  make([]byte, 32),
		Also: also,
	}
	inner := Config{
		PSK:  make([]byte, 32),
		Also: also,
	}
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
	client := NewCarriedClientVia(testDummyPacketIO{}, []*net.UDPAddr{relayAddr}, hop, inner, time.Second)
	if len(client.cfg().Also) != 0 {
		t.Fatalf("inner carried client kept Also = %v, want empty", client.cfg().Also)
	}
	if client.chain == nil || len(client.chain.cfg().Also) != 1 || client.chain.cfg().Also[0] != also[0] {
		t.Fatalf("outer hop client Also = %v, want %v", client.chain.cfg().Also, also)
	}
	client.mu.Lock()
	plan := client.planOfLocked(carriedFar)
	client.mu.Unlock()
	if plan != nil {
		t.Fatalf("inner carried client built non-nil dialPlan %+v from Also", plan)
	}
}
