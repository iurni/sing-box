// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

//go:build !race

package vaes

import "testing"

func TestCTRXORSmallBlockFallbackZeroAllocs(t *testing.T) {
	savedWidth := width
	width = 0
	t.Cleanup(func() { width = savedWidth })

	key := make([]byte, KeySize)
	for i := range key {
		key[i] = byte(i*3 + 7)
	}
	var nonce [nonceSize]byte
	for i := range nonce {
		nonce[i] = byte(i*5 + 1)
	}
	ctr := NewCTR(key)

	for _, n := range []int{4, 16} {
		buf := make([]byte, n)
		ctr.XOR(buf, buf, &nonce)
		allocs := testing.AllocsPerRun(100, func() {
			ctr.XOR(buf, buf, &nonce)
		})
		if allocs != 0 {
			t.Fatalf("len=%d allocs = %v, want 0", n, allocs)
		}
	}
}
