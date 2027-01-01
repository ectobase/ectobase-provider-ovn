// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command apiserver is ectobase-ovn-apiserver for tests: it takes publicAddresses of a NetworkInterface, which the real one refuses until
// hosts and forwarders do something with them.
package main

import (
	"os"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver"
)

func main() {
	ovn.OffersPublicAddresses = true
	os.Exit(apiserver.Main())
}
