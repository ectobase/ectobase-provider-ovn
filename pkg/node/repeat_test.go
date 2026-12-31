// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// Everything is compared every ten seconds, also while somebody rings all the time and nothing changes. Else no wait for a
// block ends, and nothing that somebody else changed on the host is put right.
func TestRepeat(t *testing.T) {
	for name, c := range map[string]struct {
		ring    time.Duration
		err     error
		atLeast int
		atMost  int
	}{
		"nobody rings":            {time.Hour, nil, 5, 6},
		"somebody rings always":   {3 * time.Second, nil, 5, 6},
		"it fails":                {time.Hour, errors.New("no"), 45, 60},
		"it fails, and they ring": {300 * time.Millisecond, errors.New("no"), 45, 60},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				b := make(bell, 1)
				go func() {
					for wait(ctx, c.ring) {
						b.ring()
					}
				}()
				n := 0
				repeat(ctx, b, 10*time.Second, func(due bool) error {
					if due {
						n++
					}
					return c.err
				})
				if n < c.atLeast || n > c.atMost {
					t.Errorf("due %d times in a minute", n)
				}
			})
		})
	}
}
