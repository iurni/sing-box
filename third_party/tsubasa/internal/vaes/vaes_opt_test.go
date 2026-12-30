// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package vaes

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

func TestCTRXORSmallBlockFallback(t *testing.T) {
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
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	var iv [aes.BlockSize]byte
	copy(iv[:], nonce[:])

	for _, n := range []int{1, 4, 8, 12, 16, 17, 64} {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*11 + 3)
		}
		want := make([]byte, n)
		cipher.NewCTR(block, iv[:]).XORKeyStream(want, src)

		got := make([]byte, n)
		ctr.XOR(got, src, &nonce)
		if !bytes.Equal(got, want) {
			t.Fatalf("len=%d out-of-place mismatch: got %x want %x", n, got, want)
		}

		inPlace := append([]byte(nil), src...)
		ctr.XOR(inPlace, inPlace, &nonce)
		if !bytes.Equal(inPlace, want) {
			t.Fatalf("len=%d in-place mismatch: got %x want %x", n, inPlace, want)
		}
	}

	for _, n := range []int{4, 16} {
		buf := make([]byte, n)
		allocs := testing.AllocsPerRun(100, func() {
			ctr.XOR(buf, buf, &nonce)
		})
		if allocs != 0 {
			t.Fatalf("len=%d allocs = %v, want 0", n, allocs)
		}
	}
}
