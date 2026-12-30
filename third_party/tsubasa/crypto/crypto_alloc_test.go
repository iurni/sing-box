// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

//go:build !race

package crypto

import (
	"bytes"
	"testing"
)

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
