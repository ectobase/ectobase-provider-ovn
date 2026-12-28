// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// ectobase-ovn-apiserver serves the API of the OVN provider: to users through central's API
// server, and to the hosts and the controller directly.
package main

import (
	"os"

	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver"
)

func main() { os.Exit(apiserver.Main()) }
