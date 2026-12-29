// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package link

import (
	"bytes"
	"testing"
	"time"

	"github.com/sagernet/sing-box/third_party/tsubasa/crypto"
	"github.com/sagernet/sing-box/third_party/tsubasa/sizing"
)

func newTestLinkPair(t *testing.T, caps crypto.Caps, enableFEC bool) (cli, srv *Link) {
	t.Helper()
	psk := crypto.DerivePSK("link-opt-test-psk")
	init, err := crypto.NewInitiator(psk)
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	caps &^= crypto.CapPQ
	init.Announce(caps)
	hello, err := init.Hello()
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}
	resp := crypto.NewResponder(psk)
	resp.Announce(caps)
	reply, srvSess, err := resp.Accept(hello)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	cliSess, err := init.Finish(reply)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	cli, err = New(cliSess, sizing.Window{}, 1452, sizing.Auto)
	if err != nil {
		t.Fatalf("New(cli): %v", err)
	}
	srv, err = New(srvSess, sizing.Window{}, 1452, sizing.Auto)
	if err != nil {
		t.Fatalf("New(srv): %v", err)
	}
	if enableFEC {
		cli.EnableFEC(16, 2)
		srv.EnableFEC(16, 2)
	}
	return cli, srv
}

func TestAppendDataRoundTripAndOwnership(t *testing.T) {
	modes := []struct {
		name      string
		caps      crypto.Caps
		enableFEC bool
	}{
		{name: "along_fec", caps: crypto.Capabilities, enableFEC: true},
		{name: "no_fec", caps: crypto.Capabilities, enableFEC: false},
		{name: "legacy_gen_fec", caps: crypto.Capabilities &^ crypto.CapAlong, enableFEC: true},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			cli, srv := newTestLinkPair(t, m.caps, m.enableFEC)
			// Trigger piggybacked control fields so sealAs exercises AppendJoin in-place.
			cli.SayCarry(2)
			srv.WantReports(time.Millisecond)

			prefix := []byte{0x01, 0xaa, 0xbb, 0xcc, 0xdd, 0x05}
			sizes := []int{0, 64, 1024, 3000} // includes >MTU fragmentation fallback
			buf := make([]byte, 17+65535)
			var room [2]Event

			for _, sz := range sizes {
				body := bytes.Repeat([]byte{byte(sz%251 + 1)}, sz)
				want := append(append([]byte(nil), prefix...), body...)

				wire, extra, err := cli.AppendData(buf[:17], prefix, body)
				if err != nil {
					t.Fatalf("AppendData(%d): %v", sz, err)
				}
				var toSend [][]byte
				if wire != nil {
					toSend = append(toSend, append([]byte(nil), wire[17:]...))
				}
				toSend = append(toSend, extra...)
				if len(toSend) == 0 {
					t.Fatalf("AppendData(%d) produced no datagrams", sz)
				}

				var got []byte
				for _, w := range toSend {
					wireCopy := append([]byte(nil), w...)
					evs, err := srv.DecodeInto(room[:], wireCopy, time.Now())
					if err != nil {
						t.Fatalf("DecodeInto(%d): %v", sz, err)
					}
					// Clobber wireCopy immediately to verify EventData.Data does not alias wire buffer.
					clear(wireCopy)
					for _, ev := range evs {
						if ev.Type == EventData {
							got = ev.Data
						}
					}
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("size %d: decoded len=%d want len=%d", sz, len(got), len(want))
				}
			}
		})
	}
}
