// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"net/netip"
	"slices"
	"testing"
)

// Who gets what comes for a whole address, and who may send as it.
func TestWholeAddresses(t *testing.T) {
	a := netip.MustParseAddr("198.51.100.9")
	has := func(giving int64, open bool) []Piece {
		return []Piece{{Address: a, Ports: 65536, Giving: giving, Open: open}}
	}
	ports := []Piece{{Address: a, First: 1024, Ports: 64, Open: true}}
	for name, c := range map[string]struct {
		pieces map[int32][]Piece
		want   Whole
		wrong  int
	}{
		"one host":                         {map[int32][]Piece{2: has(7, true)}, Whole{2, []int32{2}}, 0},
		"it rests, or has to close":        {map[int32][]Piece{2: has(7, false)}, Whole{0, []int32{2}}, 0},
		"a VM is about to come":            {map[int32][]Piece{2: has(7, true), 3: has(8, false)}, Whole{2, []int32{2, 3}}, 0},
		"it came, and the old one is open": {map[int32][]Piece{2: has(7, true), 3: has(8, true)}, Whole{3, []int32{2, 3}}, 0},
		"the same the other way round":     {map[int32][]Piece{3: has(7, true), 2: has(8, true)}, Whole{2, []int32{2, 3}}, 0},
		"it came back to the first":        {map[int32][]Piece{2: has(9, true), 3: has(8, true), 4: has(7, true)}, Whole{2, []int32{2, 3, 4}}, 0},
		"the same giving at two":           {map[int32][]Piece{2: has(7, true), 3: has(7, true)}, Whole{0, []int32{2, 3}}, 1},
		"and a later one at a third":       {map[int32][]Piece{2: has(7, true), 3: has(7, true), 4: has(8, true)}, Whole{4, []int32{2, 3, 4}}, 0},
		"ports of it at another one":       {map[int32][]Piece{2: has(7, true), 3: ports}, Whole{2, []int32{2}}, 1},
	} {
		for range 20 { // a map has no order
			table, wrong := TableOf("one", c.pieces, nil)
			got := table.Whole[a]
			if got.To != c.want.To || !slices.Equal(got.From, c.want.From) || len(table.Grains) != 0 || len(wrong) != c.wrong {
				t.Errorf("%s: %+v, with the ports %v, and wrong is %v", name, got, table.Grains, wrong)
			}
			if len(table.Public) != 1 || table.Public[0] != netip.PrefixFrom(a, 32) {
				t.Errorf("%s: it passes on %v", name, table.Public)
			}
			if t.Failed() {
				break
			}
		}
	}
}
