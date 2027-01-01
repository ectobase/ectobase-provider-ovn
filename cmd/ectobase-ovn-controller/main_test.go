// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestFlags(t *testing.T) {
	cells := []string{"--cell-certificate-dir=" + t.TempDir(), "--known-cells=" + t.TempDir(), "--known-cells-configmap=ns/name"}
	for name, x := range map[string]struct {
		args []string
		code int
		says string
	}{
		"help":                     {[]string{"--help"}, 0, "-api-kubeconfig"},
		"help of a command":        {[]string{"restored", "-h"}, 0, "-etcd-servers"},
		"no API":                   {cells, 2, "--api-kubeconfig is required"},
		"no cells":                 {[]string{"--api-kubeconfig=x"}, 2, "--cell-certificate-dir"},
		"no certificate for cells": {append([]string{"--api-kubeconfig=x"}, cells...), 1, "certificate for the cells"},
		"an MTU below that of v6":  {append([]string{"--api-kubeconfig=x", "--mtu=1200"}, cells...), 2, "--mtu 1200"},
		"no power of two":          {append([]string{"--api-kubeconfig=x", "--nat-start-ports=100"}, cells...), 2, "--nat-start-ports"},
		"more at first than ever":  {append([]string{"--api-kubeconfig=x", "--nat-start-ports=128", "--nat-max-ports=64"}, cells...), 2, "from what it has at first, 128"},
		"no wait for ports":        {append([]string{"--api-kubeconfig=x", "--nat-wait=0s"}, cells...), 2, "--nat-wait"},
		"no time to close":         {append([]string{"--api-kubeconfig=x", "--close-timeout=0s"}, cells...), 2, "--close-timeout"},
		"no DNS server":            {append([]string{"--api-kubeconfig=x", "--default-dns-servers=10.0.0.53,dns"}, cells...), 2, `--default-dns-servers[1]: Invalid value: "dns": not an address`},
		"a DNS server twice":       {append([]string{"--api-kubeconfig=x", "--default-dns-servers=10.0.0.53", "--default-dns-servers=10.0.0.53"}, cells...), 2, "--default-dns-servers[1]: Duplicate"},
		"right DNS servers":        {append([]string{"--api-kubeconfig=x", "--default-dns-servers=10.0.0.53,2001:db8::53", "--default-dns-servers="}, cells...), 1, "certificate for the cells"},
		"an unknown command":       {[]string{"restore"}, 2, `"restore"`},
		"an unknown flag":          {[]string{"--nope"}, 2, "nope"},
		"restored without an etcd": {[]string{"restored"}, 2, "--etcd-servers is required"},
		"register without a name":  {[]string{"register"}, 2, "--service-account is required"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if code := Main(t.Context(), x.args, &out); code != x.code || !strings.Contains(out.String(), x.says) {
				t.Errorf("code %d, want %d with %q:\n%s", code, x.code, x.says, out.String())
			}
		})
	}
}
