// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import "github.com/ectobase/ectobase-provider-ovn/api/ovn"

// MaxPlaces is how many places a load balancer may have for its targets: at most as many are free as are taken.
const MaxPlaces = 2 * ovn.MaxTargets

// Fill says which place gets the connections of each place: itself if its target is healthy, else a
// healthy one that has the fewest so far, and of these the next one in the list. Without a healthy one it is
// nil. Every host has to get the same from the same list, or a VM that moves is sent to another target. So
// this stays as it is, or all hosts change at once.
//
// A place whose target is healthy never changes with the others.
func Fill(healthy []bool) []int {
	n := len(healthy)
	to, has := make([]int, n), make([]int, n)
	least := func(from int) int {
		best := -1
		for i := range n {
			if j := (from + i) % n; healthy[j] && (best < 0 || has[j] < has[best]) {
				best = j
			}
		}
		return best
	}
	for i, ok := range healthy {
		if ok {
			to[i], has[i] = i, 1
		}
	}
	for i, ok := range healthy {
		if ok {
			continue
		}
		if to[i] = least(i); to[i] < 0 {
			return nil
		}
		has[to[i]]++
	}
	return to
}
