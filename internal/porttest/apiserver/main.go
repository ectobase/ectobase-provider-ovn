// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command apiserver is ectobase-ovn-apiserver for tests: it takes NATGateways of the type Dedicated, which the real one refuses until
// there are forwarders for them.
package main

import (
	"os"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver"
)

func main() {
	ovn.OffersDedicatedNAT = true
	os.Exit(apiserver.Main())
}
