package tsubasa

import (
	"net/netip"
	"testing"

	"github.com/sagernet/sing/common/json/badoption"
)

func TestApplyDefaultWindows(t *testing.T) {
	// Desktop leaves zeros as 0 (relay uses its desktop defaults).
	cw, sw, sb := applyDefaultWindows(0, 0, 0, false)
	if cw != 0 || sw != 0 || sb != 0 {
		t.Fatalf("desktop defaults = (%d, %d, %d), want (0, 0, 0)", cw, sw, sb)
	}

	// Mobile fills safe memory bounds when unset.
	cw, sw, sb = applyDefaultWindows(0, 0, 0, true)
	if cw != mobileDefaultConnWindow || sw != mobileDefaultStreamWindow || sb != mobileDefaultStreamSendBuffer {
		t.Fatalf("mobile defaults = (%d, %d, %d), want (%d, %d, %d)",
			cw, sw, sb, mobileDefaultConnWindow, mobileDefaultStreamWindow, mobileDefaultStreamSendBuffer)
	}

	// Mobile clamps default stream window if caller chose a smaller conn_window.
	cw, sw, sb = applyDefaultWindows(1024*1024, 0, 0, true)
	if cw != 1024*1024 || sw != 1024*1024 || sb != mobileDefaultStreamSendBuffer {
		t.Fatalf("mobile clamped = (%d, %d, %d)", cw, sw, sb)
	}

	// Explicit values always win on mobile.
	cw, sw, sb = applyDefaultWindows(8<<20, 4<<20, 3<<20, true)
	if cw != 8<<20 || sw != 4<<20 || sb != 3<<20 {
		t.Fatalf("mobile explicit = (%d, %d, %d)", cw, sw, sb)
	}
}

func TestFormatInboundListenAddr(t *testing.T) {
	v4Any := badoption.Addr(netip.MustParseAddr("0.0.0.0"))
	v6Any := badoption.Addr(netip.MustParseAddr("::"))
	v4Loop := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	cases := []struct {
		name    string
		listen  *badoption.Addr
		port    uint16
		portEnd uint16
		want    string
	}{
		{name: "nil defaults to loopback", listen: nil, port: 15300, portEnd: 0, want: "127.0.0.1:15300"},
		{name: "nil range defaults to loopback", listen: nil, port: 15300, portEnd: 15307, want: "127.0.0.1:15300-15307"},
		{name: "explicit v4 unspecified preserved", listen: &v4Any, port: 15300, portEnd: 15307, want: "0.0.0.0:15300-15307"},
		{name: "explicit v6 unspecified bracketed", listen: &v6Any, port: 15300, portEnd: 15307, want: "[::]:15300-15307"},
		{name: "explicit loopback range", listen: &v4Loop, port: 15300, portEnd: 15301, want: "127.0.0.1:15300-15301"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatInboundListenAddr(tc.listen, tc.port, tc.portEnd); got != tc.want {
				t.Fatalf("formatInboundListenAddr() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDefaultStreamRoom(t *testing.T) {
	if got := defaultStreamRoom(false); got != nil {
		t.Fatal("defaultStreamRoom(false) must return nil")
	}
	if got := defaultStreamRoom(true); got == nil {
		t.Fatal("defaultStreamRoom(true) must return memory.Room")
	}
}
