// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

// Package hack keeps the tools of hack/ in go.mod.
package hack

import (
	_ "k8s.io/code-generator"
)
