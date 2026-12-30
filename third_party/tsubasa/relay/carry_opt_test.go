// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/third_party/tsubasa/crypto"
	"github.com/sagernet/sing-box/third_party/tsubasa/link"
	"github.com/sagernet/sing-box/third_party/tsubasa/sizing"
)

type testDummyPacketIO struct{}

func (testDummyPacketIO) ReadPacket() ([]byte, error) { return nil, ErrNoPacket }
func (testDummyPacketIO) WritePacket([]byte) error    { return nil }
func (testDummyPacketIO) Close() error                { return nil }

func TestCarriedConfigStripsAlso(t *testing.T) {
	also := []netip.AddrPort{netip.MustParseAddrPort("198.51.100.10:443")}
	ports := []uint16{443, 8443}
	hop := Config{
		PSK:   make([]byte, 32),
		Also:  also,
		Ports: ports,
	}
	inner := Config{
		PSK:   make([]byte, 32),
		Also:  also,
		Ports: ports,
	}
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
	client := NewCarriedClientVia(testDummyPacketIO{}, []*net.UDPAddr{relayAddr}, hop, inner, time.Second)
	if len(client.cfg().Also) != 0 {
		t.Fatalf("inner carried client kept Also = %v, want empty", client.cfg().Also)
	}
	if len(client.cfg().Ports) != 0 {
		t.Fatalf("inner carried client kept Ports = %v, want empty", client.cfg().Ports)
	}
	if client.chain == nil || len(client.chain.cfg().Also) != 1 || client.chain.cfg().Also[0] != also[0] {
		t.Fatalf("outer hop client Also = %v, want %v", client.chain.cfg().Also, also)
	}
	if len(client.chain.cfg().Ports) != len(ports) || client.chain.cfg().Ports[0] != ports[0] || client.chain.cfg().Ports[1] != ports[1] {
		t.Fatalf("outer hop client Ports = %v, want %v", client.chain.cfg().Ports, ports)
	}
	client.mu.Lock()
	plan := client.planOfLocked(carriedFar)
	client.mu.Unlock()
	if plan != nil {
		t.Fatalf("inner carried client built non-nil dialPlan %+v from Also", plan)
	}
}

type captureRunWire struct {
	mu      sync.Mutex
	packets [][]byte
	runs    []int
}

func (w *captureRunWire) Read([]byte) (int, error)       { return 0, net.ErrClosed }
func (w *captureRunWire) Write(p []byte) (int, error)    {
	w.mu.Lock()
	w.packets = append(w.packets, bytes.Clone(p))
	w.runs = append(w.runs, 1)
	w.mu.Unlock()
	return len(p), nil
}
func (w *captureRunWire) Close() error                    { return nil }
func (w *captureRunWire) SetReadDeadline(time.Time) error { return nil }
func (w *captureRunWire) writeRun(ws [][]byte) error {
	w.mu.Lock()
	w.runs = append(w.runs, len(ws))
	for _, p := range ws {
		w.packets = append(w.packets, bytes.Clone(p[wrapRoom:]))
	}
	w.mu.Unlock()
	return nil
}

func TestClientSendDatagramsBatching(t *testing.T) {
	psk := crypto.DerivePSK("send-datagrams-batch-test")
	init, err := crypto.NewInitiator(psk)
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	init.Announce(crypto.Capabilities)
	hello, err := init.Hello()
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}
	resp := crypto.NewResponder(psk)
	resp.Announce(crypto.Capabilities)
	reply, srvSess, err := resp.Accept(hello)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	cliSess, err := init.Finish(reply)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	pendingLink, err := link.New(cliSess, sizing.Window{}, 1452, sizing.PadUp)
	if err != nil {
		t.Fatalf("pending link.New: %v", err)
	}
	wire := &captureRunWire{}
	client := NewPacketClient(testDummyPacketIO{}, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: 443}}, Config{PSK: psk}, time.Second)
	client.active.Store(&activeSession{link: pendingLink, tun: wire})

	// 0 packets
	if !client.sendDatagrams(42, 7, nil) {
		t.Fatal("sendDatagrams(nil) = false, want true")
	}

	// While post-quantum upgrade is pending, sendDatagrams returns false (ErrNotReady).
	if client.sendDatagrams(42, 7, [][]byte{[]byte("pending"), []byte("pending2")}) {
		t.Fatal("sendDatagrams while PQPending = true, want false")
	}

	shared := bytes.Repeat([]byte{0x33}, 32)
	transcript := []byte("batch-upgrade-transcript")
	if err := cliSess.Upgrade(shared, transcript); err != nil {
		t.Fatalf("cliSess.Upgrade: %v", err)
	}
	if err := srvSess.Upgrade(shared, transcript); err != nil {
		t.Fatalf("srvSess.Upgrade: %v", err)
	}

	cliLink, err := link.New(cliSess, sizing.Window{}, 1452, sizing.PadUp)
	if err != nil {
		t.Fatalf("cli link.New: %v", err)
	}
	srvLink, err := link.New(srvSess, sizing.Window{}, 1452, sizing.PadUp)
	if err != nil {
		t.Fatalf("srv link.New: %v", err)
	}
	client.active.Store(&activeSession{link: cliLink, tun: wire})

	// 1, 5, and 80 packets (80 crosses sealingFor's 64-slot flush boundary).
	for _, count := range []int{1, 5, 80} {
		wire.mu.Lock()
		wire.packets = nil
		wire.runs = nil
		wire.mu.Unlock()

		ps := make([][]byte, count)
		want := make(map[string]bool, count)
		for i := range count {
			payload := fmt.Appendf(nil, "batch-%d-pkt-%d", count, i)
			ps[i] = payload
			want[string(payload)] = false
		}
		if !client.sendDatagrams(42, 7, ps) {
			t.Fatalf("sendDatagrams(%d) = false, want true", count)
		}

		wire.mu.Lock()
		pkts := append([][]byte(nil), wire.packets...)
		runs := append([]int(nil), wire.runs...)
		wire.mu.Unlock()

		if len(pkts) != count {
			t.Fatalf("count=%d got %d wire packets (runs=%v), want %d", count, len(pkts), runs, count)
		}
		if count == 80 && len(runs) != 2 {
			t.Fatalf("count=80 expected 2 batched runs across 64-slot flush, got runs=%v", runs)
		}
		for _, raw := range pkts {
			evs, err := srvLink.Decode(raw)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if len(evs) != 1 || evs[0].Type != link.EventData {
				t.Fatalf("unexpected events: %+v", evs)
			}
			tok, strm, body, ok := parseDatagramPacket(evs[0].Data)
			if !ok || tok != 42 || strm != 7 {
				t.Fatalf("unexpected datagram header ok=%v tok=%d strm=%d", ok, tok, strm)
			}
			if _, exists := want[string(body)]; !exists {
				t.Fatalf("unexpected payload %q", body)
			}
			want[string(body)] = true
		}
		for k, seen := range want {
			if !seen {
				t.Fatalf("missing payload %q for count=%d", k, count)
			}
		}
	}
}
