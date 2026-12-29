// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package crypto

import (
	"bytes"
	"sync"
	"testing"
)

func newTestSessionPair(t *testing.T, caps Caps) (cli, srv *Session) {
	t.Helper()
	psk := DerivePSK("opt-test-psk")
	init, err := NewInitiator(psk)
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	init.Announce(caps)
	hello, err := init.Hello()
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}
	resp := NewResponder(psk)
	resp.Announce(caps)
	reply, srv, err := resp.Accept(hello)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	cli, err = init.Finish(reply)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return cli, srv
}

func TestSessionConcurrentSealOpenUpgrade(t *testing.T) {
	cli, srv := newTestSessionPair(t, Capabilities)
	payload := bytes.Repeat([]byte{0x5a}, 1200)

	// Concurrent Seal + Open across both directions and paths, plus mid-flight Upgrade.
	const packetsPerDir = 256
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	sendAndRecv := func(sender, receiver *Session, path uint8) {
		defer wg.Done()
		for i := range packetsPerDir {
			buf := make([]byte, sender.HeaderSize(), sender.Overhead()+len(payload))
			buf = append(buf, payload...)
			wire, _ := sender.AppendSealed(buf[:0], path, buf[sender.HeaderSize():])
			pt, pk, err := receiver.OpenPacketIn(wire)
			if err != nil {
				errCh <- err
				return
			}
			if pk.Path != path || !bytes.Equal(pt, payload) {
				errCh <- ErrAuth
				return
			}
			if i == packetsPerDir/2 {
				_, _ = receiver.Arrived()
				_ = sender.Upgraded()
			}
		}
	}

	wg.Add(4)
	go sendAndRecv(cli, srv, 0)
	go sendAndRecv(cli, srv, 1)
	go sendAndRecv(srv, cli, 0)
	go sendAndRecv(srv, cli, 1)
	wg.Wait()

	// Upgrade both ends and verify phase-1 sealing & opening work and replays still fail.
	shared := bytes.Repeat([]byte{0x33}, 32)
	transcript := []byte("opt-upgrade-transcript")
	if err := cli.Upgrade(shared, transcript); err != nil {
		t.Fatalf("cli.Upgrade: %v", err)
	}
	if err := srv.Upgrade(shared, transcript); err != nil {
		t.Fatalf("srv.Upgrade: %v", err)
	}
	if !cli.Upgraded() || !srv.Upgraded() {
		t.Fatal("expected Upgraded() == true after Upgrade")
	}

	wire := cli.Seal(payload)
	wireCopy := append([]byte(nil), wire...)
	pt, pk, err := srv.OpenPacket(wire)
	if err != nil {
		t.Fatalf("OpenPacket after upgrade: %v", err)
	}
	if !pk.Upgraded || !bytes.Equal(pt, payload) {
		t.Fatalf("upgraded packet mismatch: pk=%+v len=%d", pk, len(pt))
	}
	if _, _, err := srv.OpenPacket(wireCopy); err != ErrReplay {
		t.Fatalf("duplicate packet err = %v, want ErrReplay", err)
	}

	// Out-of-order short-header packets and Arrived accounting.
	w1 := cli.Seal(payload)
	w2 := cli.Seal(payload)
	if _, err := srv.Open(w2); err != nil {
		t.Fatalf("Open(w2): %v", err)
	}
	if _, err := srv.Open(w1); err != nil {
		t.Fatalf("Open(w1 out-of-order): %v", err)
	}
	got, of := srv.Arrived()
	if got == 0 || got > of {
		t.Fatalf("unexpected Arrived() = (%d, %d)", got, of)
	}

	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}
}

func TestSessionAppendSealedAndOpenPacketInZeroAllocs(t *testing.T) {
	cli, srv := newTestSessionPair(t, Capabilities)
	payload := bytes.Repeat([]byte{0x42}, 1024)
	head := cli.HeaderSize()
	buf := make([]byte, 0, head+len(payload)+tagSize+64)

	// Warm up replay window and noncePool (if non-VAES).
	buf = append(buf[:head], payload...)
	w, _ := cli.AppendSealed(buf[:0], 0, buf[head:])
	if _, _, err := srv.OpenPacketIn(w); err != nil {
		t.Fatalf("warmup OpenPacketIn: %v", err)
	}

	allocs := testing.AllocsPerRun(200, func() {
		buf = append(buf[:head], payload...)
		w, _ := cli.AppendSealed(buf[:0], 0, buf[head:])
		if _, _, err := srv.OpenPacketIn(w); err != nil {
			t.Fatalf("OpenPacketIn: %v", err)
		}
	})
	if allocs > 0 {
		t.Fatalf("AppendSealed + OpenPacketIn allocs = %.1f, want 0", allocs)
	}
}
