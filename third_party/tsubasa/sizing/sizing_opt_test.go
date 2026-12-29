// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package sizing

import (
	"slices"
	"testing"
)

func TestPlanIntoMatchesPlanAndZeroAllocs(t *testing.T) {
	cases := []struct {
		name   string
		params Params
		sizes  []int
	}{
		{
			name: "no_window",
			params: Params{
				Overhead: 24,
				DataHdr:  4,
				FragHdr:  10,
				MaxWire:  1452,
				Policy:   Auto,
			},
			sizes: []int{0, 1, 64, 1024, 1424, 1425, 4096},
		},
		{
			name: "window_below_mtu_auto",
			params: Params{
				Overhead: 24,
				DataHdr:  7,
				FragHdr:  10,
				MaxWire:  1452,
				Win:      Window{Lo: 200, Hi: 400},
				Policy:   Auto,
			},
			sizes: []int{0, 100, 250, 380, 1000, 2500},
		},
		{
			name: "window_reaches_mtu_auto",
			params: Params{
				Overhead: 24,
				DataHdr:  7,
				FragHdr:  10,
				MaxWire:  1452,
				Win:      Window{Lo: 600, Hi: 1452},
				Policy:   Auto,
			},
			sizes: []int{0, 100, 700, 1400},
		},
		{
			name: "window_split_policy",
			params: Params{
				Overhead: 24,
				DataHdr:  7,
				FragHdr:  10,
				MaxWire:  1452,
				Win:      Window{Lo: 200, Hi: 400},
				Policy:   Split,
			},
			sizes: []int{0, 100, 250, 1200},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf [8]Chunk
			for _, n := range tc.sizes {
				want, errW := tc.params.Plan(nil, n)
				got, errG := tc.params.Plan(buf[:0], n)
				if (errW != nil) != (errG != nil) {
					t.Fatalf("size %d: Plan(nil) err=%v Plan(buf) err=%v", n, errW, errG)
				}
				if !slices.Equal(want, got) {
					t.Fatalf("size %d: Plan(nil)=%+v Plan(buf)=%+v", n, want, got)
				}
			}
		})
	}

	p := Params{Overhead: 24, DataHdr: 4, FragHdr: 10, MaxWire: 1452, Policy: Auto}
	allocs := testing.AllocsPerRun(200, func() {
		var buf [2]Chunk
		chunks, err := p.Plan(buf[:0], 1024)
		if err != nil || len(chunks) != 1 {
			t.Fatalf("unexpected result: len=%d err=%v", len(chunks), err)
		}
	})
	if allocs > 0 {
		t.Fatalf("Plan single-chunk allocs = %.1f, want 0", allocs)
	}
}
