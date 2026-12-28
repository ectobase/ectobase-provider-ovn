// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver

import (
	"context"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authn"
)

// A watch of a host ends after this many seconds, and up to twice as many, so that not all
// come back at once. Then what it may read is looked at again.
const hostWatchSeconds = 300

// gate stands between the checks of who may do what and the storage:
//   - Before the History is served, only the controller and administrators get anything. A host
//     still gets the orders for itself, and says what it did.
//   - A host reads nothing that may be older than what others have read: another server may be
//     behind.
//   - A watch of a host ends.
func gate(next http.Handler, codecs runtime.NegotiatedSerializer, served func(context.Context) (bool, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := request.RequestInfoFrom(r.Context())
		u, known := request.UserFrom(r.Context())
		if !ok || !known || !info.IsResourceRequest {
			next.ServeHTTP(w, r)
			return
		}
		fail := func(err error) {
			responsewriters.ErrorNegotiated(err, codecs, schema.GroupVersion{Group: info.APIGroup, Version: info.APIVersion}, w, r)
		}
		_, host := authn.HostName(u)
		always := slices.Contains(u.GetGroups(), authn.GroupController) || slices.Contains(u.GetGroups(), authn.GroupAdmins) ||
			host && (info.APIGroup == dataplane.GroupName && info.Resource == "hoststates" || info.APIGroup == record.GroupName && info.Resource == "histories")
		if !always {
			switch yes, err := served(r.Context()); {
			case err != nil:
				fail(apierrors.NewServiceUnavailable("the history of the store cannot be read: " + err.Error()))
				return
			case !yes:
				fail(apierrors.NewServiceUnavailable("nothing is served before the controller asked every cell which VMs run"))
				return
			}
		}
		if host && (info.Verb == "get" || info.Verb == "list" || info.Verb == "watch") {
			q := r.URL.Query()
			if v := q.Get("resourceVersion"); v == "0" || v == "" && info.Verb == "watch" && q.Get("sendInitialEvents") != "true" {
				fail(apierrors.NewBadRequest("this may give an old state: a host starts with a list without resourceVersion, or with sendInitialEvents"))
				return
			}
			if info.Verb == "watch" {
				if s, err := strconv.Atoi(q.Get("timeoutSeconds")); err != nil || s <= 0 || s > 2*hostWatchSeconds {
					q.Set("timeoutSeconds", strconv.Itoa(hostWatchSeconds+rand.IntN(hostWatchSeconds+1)))
					r = r.Clone(r.Context())
					r.URL.RawQuery = q.Encode()
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
