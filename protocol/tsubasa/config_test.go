package tsubasa

import "testing"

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
