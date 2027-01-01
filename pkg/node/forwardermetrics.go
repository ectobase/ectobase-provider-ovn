// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
)

// The metrics of a forwarder. All of them are of this machine, so none names it.
var (
	forwarderReady       = prometheus.NewDesc("ectobase_ovn_forwarder_ready", "1 while this forwarder is ready: it announces the public addresses, and the hosts send to it.", nil, nil)
	forwarderContact     = prometheus.NewDesc("ectobase_ovn_forwarder_contact_seconds", "How long ago the provider last answered this forwarder. Without contact it goes by what it has.", nil, nil)
	forwarderCertificate = prometheus.NewDesc("ectobase_ovn_forwarder_certificate_seconds", "How long the certificate of this forwarder is still valid.", nil, nil)
	forwarderDropped     = prometheus.NewDesc("ectobase_ovn_forwarder_dropped_packets_total", "Packets that this forwarder dropped, by the reason: a host sent it from what is not its own, no host has the port, it is of a kind that has no port, or it was one of too many pings or ICMP errors of shared addresses.", []string{"reason"}, nil)
	forwarderCached      = prometheus.NewDesc("ectobase_ovn_forwarder_cached_flows", "Flows that the kernel of this forwarder remembers. Each port block in use needs one for each direction.", nil, nil)
	forwarderCacheLimit  = prometheus.NewDesc("ectobase_ovn_forwarder_cached_flows_limit", "How many of them Open vSwitch allows right now. It lowers that by itself when it has too little CPU.", nil, nil)
	forwarderMissed      = prometheus.NewDesc("ectobase_ovn_forwarder_uncached_packets_total", "Packets that the kernel remembered no flow for, so that ovs-vswitchd had to look at them, which takes much longer.", nil, nil)
	forwarderLost        = prometheus.NewDesc("ectobase_ovn_forwarder_uncached_packets_lost_total", "Those of them that were lost, as ovs-vswitchd had too many of them.", nil, nil)
)

// Describe is for prometheus.Collector.
func (f *ForwarderAgent) Describe(c chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{forwarderReady, forwarderContact, forwarderCertificate, forwarderDropped, forwarderCached, forwarderCacheLimit, forwarderMissed, forwarderLost} {
		c <- d
	}
}

// Collect is for prometheus.Collector.
func (f *ForwarderAgent) Collect(c chan<- prometheus.Metric) {
	f.mu.Lock()
	ready, contact, table := f.s.ready, f.contact, f.k.table
	f.mu.Unlock()
	is := func(d *prometheus.Desc, v float64) {
		c <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	if ready {
		is(forwarderReady, 1)
	} else {
		is(forwarderReady, 0)
	}
	is(forwarderContact, time.Since(contact).Seconds())
	if end, err := certificateEnd(f.cfg.CertFile); err == nil {
		is(forwarderCertificate, time.Until(end).Seconds())
	} else {
		c <- prometheus.NewInvalidMetric(forwarderCertificate, err)
	}
	if table == "" {
		return // it has no rules, so nobody counts
	}
	ctx, cancel := context.WithTimeout(context.Background(), askFor)
	defer cancel()
	if cache, err := f.cfg.Edge.Cached(ctx); err != nil {
		c <- prometheus.NewInvalidMetric(forwarderCached, err)
	} else {
		is(forwarderCached, float64(cache.Flows))
		is(forwarderCacheLimit, float64(cache.Limit))
		c <- prometheus.MustNewConstMetric(forwarderMissed, prometheus.CounterValue, float64(cache.Missed))
		c <- prometheus.MustNewConstMetric(forwarderLost, prometheus.CounterValue, float64(cache.Lost))
	}
	dropped, err := f.cfg.Edge.Dropped(ctx)
	if err != nil {
		c <- prometheus.NewInvalidMetric(forwarderDropped, err)
		return
	}
	for _, r := range forward.Reasons {
		c <- prometheus.MustNewConstMetric(forwarderDropped, prometheus.CounterValue, float64(dropped[r]), r)
	}
}

// certificateEnd is until when the first certificate of a file is valid. It is read each time, as it is renewed there.
func certificateEnd(file string) (time.Time, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return time.Time{}, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return time.Time{}, errors.New(file + " has no certificate")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}
