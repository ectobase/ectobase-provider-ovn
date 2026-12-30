// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"math/rand"
	"slices"
	"testing"
)

func TestFill(t *testing.T) {
	const y, n = true, false
	for _, c := range []struct {
		healthy []bool
		want    []int
	}{
		{nil, []int{}},
		{[]bool{n, n}, nil},
		{[]bool{y, y, y}, []int{0, 1, 2}},
		{[]bool{y, n, y}, []int{0, 2, 2}},             // the next one
		{[]bool{y, y, n}, []int{0, 1, 0}},             // around the end
		{[]bool{n, n, y, y}, []int{2, 3, 2, 3}},       // not all by the same
		{[]bool{n, n, n, y}, []int{3, 3, 3, 3}},       // one for all
		{[]bool{n, y, n, y, n}, []int{1, 1, 3, 3, 1}}, // the one with the fewest
	} {
		if got := Fill(c.healthy); !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("Fill(%v) = %v, want %v", c.healthy, got, c.want)
		}
	}
}

// Whatever happens to the others, a healthy target keeps its own place, and nobody fills many more places
// than another one.
func TestFillKeepsPlaces(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 1000 {
		healthy := make([]bool, 1+r.Intn(MaxPlaces))
		some := false
		for i := range healthy {
			healthy[i] = r.Intn(3) > 0
			some = some || healthy[i]
		}
		to := Fill(healthy)
		if !some {
			continue
		}
		has := map[int]int{}
		for i, j := range to {
			if !healthy[j] || healthy[i] && i != j {
				t.Fatalf("%v: place %d is filled by %d", healthy, i, j)
			}
			has[j]++
		}
		least, most := len(to), 0
		for i, ok := range healthy {
			if ok {
				least, most = min(least, has[i]), max(most, has[i])
			}
		}
		if most-least > 1 {
			t.Fatalf("%v: one target has %d places, another one %d", healthy, most, least)
		}
	}
}
