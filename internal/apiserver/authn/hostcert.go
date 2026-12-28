// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// ParseHost is core's rule for the certificate of a host. It is core's to say, so this goes
// once core exports its own.
func ParseHost(name string, groups []string) (string, error) {
	const prefix, group = "system:hypervisor:", "ectobase:hypervisors"
	host, ok := strings.CutPrefix(name, prefix)
	if !ok || !slices.Equal(groups, []string{group}) {
		return "", fmt.Errorf("the certificate of a host has the name %s<host> and the group %s alone, not %q and %q", prefix, group, name, groups)
	}
	if errs := validation.IsDNS1123Subdomain(host); len(errs) > 0 {
		return "", fmt.Errorf("the certificate names the host %q: %s", host, strings.Join(errs, "; "))
	}
	return host, nil
}
