// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"
	"time"
)

// Probes say how a host looks at the forwarders, and a forwarder at its next routers, the hosts, and OVN on its own machine.
type Probes struct {
	// Period is the time from one look to the next, and Timeout how long the answers may take.
	Period, Timeout time.Duration
	// Retry is when a look asks those again that did not answer yet. Each look fails if one answer is lost otherwise, and where a tenth of all
	// packets is lost, three in a row fail within minutes.
	Retry time.Duration
	// Failures is how many bad looks in a row make it leave, and Successes how many good ones make it come back.
	Failures, Successes int
}

// DefaultProbes notice what is lost after 2 seconds, and do not mind that a tenth of all packets is lost.
var DefaultProbes = Probes{Period: 500 * time.Millisecond, Timeout: 400 * time.Millisecond, Retry: 100 * time.Millisecond, Failures: 3, Successes: 10}

const (
	// minRetry keeps the packets from one machine to another at 20 a second, and the same of answers.
	minRetry = 50 * time.Millisecond
	// minTimeout is what OVN and the kernel of a busy machine may need for their own answers.
	minTimeout = 100 * time.Millisecond
	// maxReturn is how long all may have to be well before a forwarder begins: the alerts wait for a minute.
	maxReturn = time.Minute
)

// notices is the most time until somebody who does not answer any more is left.
func (p Probes) notices() time.Duration { return time.Duration(p.Failures)*p.Period + p.Timeout }

// Check names the flag of ectobase-ovn-node that is wrong.
func (p Probes) Check() error {
	switch {
	case p.Timeout < minTimeout:
		return fmt.Errorf("--probe-timeout=%s is below %s", p.Timeout, minTimeout)
	case p.Timeout >= p.Period:
		return fmt.Errorf("--probe-timeout=%s has to be shorter than --probe-period=%s", p.Timeout, p.Period)
	case p.Retry < minRetry:
		return fmt.Errorf("--probe-retry-interval=%s is below %s", p.Retry, minRetry)
	case p.Retry > p.Timeout:
		return fmt.Errorf("--probe-retry-interval=%s is longer than --probe-timeout=%s", p.Retry, p.Timeout)
	case p.Failures < 1:
		return fmt.Errorf("--probe-failure-threshold=%d is below 1", p.Failures)
	case p.Successes < 1:
		return fmt.Errorf("--probe-success-threshold=%d is below 1", p.Successes)
	// A forwarder that is deleted gives no answers any more, and the hosts have to leave it while it still passes on what comes. Each factor is
	// compared first, as the product may not fit.
	case p.Period > drainFor || p.Failures > int(drainFor/minTimeout) || p.notices() > drainFor:
		return fmt.Errorf("--probe-failure-threshold=%d times --probe-period=%s and --probe-timeout=%s are more than %s: so long a forwarder that is deleted passes packets on", p.Failures, p.Period, p.Timeout, drainFor)
	case p.Successes > int(maxReturn/minTimeout) || time.Duration(p.Successes)*p.Period > maxReturn:
		return fmt.Errorf("--probe-success-threshold=%d times --probe-period=%s is more than %s", p.Successes, p.Period, maxReturn)
	}
	return nil
}
