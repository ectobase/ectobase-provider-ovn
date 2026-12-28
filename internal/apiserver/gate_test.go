// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authn"
)

// pass sends a request for endpoints through the gate. It returns the code, and what came
// through.
func pass(t *testing.T, group, verb, query string, served func(context.Context) (bool, error)) (int, url.Values) {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddUnversionedTypes(schema.GroupVersion{Version: "v1"}, &metav1.Status{})
	var got url.Values
	h := gate(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.URL.Query() }), serializer.NewCodecFactory(scheme), served)
	r := httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
	ctx := request.WithUser(r.Context(), &user.DefaultInfo{Name: "ovn.ectobase.dev:host:a.h1", Groups: []string{group}})
	ctx = request.WithRequestInfo(ctx, &request.RequestInfo{IsResourceRequest: true, Verb: verb, APIGroup: "dataplane.ovn.ectobase.dev", APIVersion: "v1alpha1", Resource: "endpoints"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r.WithContext(ctx))
	return w.Code, got
}

func yes(context.Context) (bool, error) { return true, nil }

// A watch of a host ends after 5 to 10 minutes, whatever it asks for.
func TestWatchOfAHostEnds(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range []struct{ group, verb, asks, want string }{
		{authn.GroupHosts, "watch", "", ""},
		{authn.GroupHosts, "watch", "", ""},
		{authn.GroupHosts, "watch", "", ""},
		{authn.GroupHosts, "watch", "0", ""},
		{authn.GroupHosts, "watch", "-1", ""},
		{authn.GroupHosts, "watch", "86400", ""},
		{authn.GroupHosts, "watch", "7", "7"},
		{authn.GroupHosts, "list", "86400", "86400"},
		{authn.GroupController, "watch", "86400", "86400"},
	} {
		code, q := pass(t, c.group, c.verb, "resourceVersion=5&fieldSelector=spec.vpc%3Dv1&timeoutSeconds="+c.asks, yes)
		got := q.Get("timeoutSeconds")
		if code != 200 || q.Get("fieldSelector") != "spec.vpc=v1" || q.Get("resourceVersion") != "5" {
			t.Fatalf("%+v: %d %v", c, code, q)
		}
		if c.want != "" {
			if got != c.want {
				t.Errorf("%+v: %s", c, got)
			}
			continue
		}
		seen[got] = true
		if s, err := strconv.Atoi(got); err != nil || s < 300 || s > 600 {
			t.Errorf("%+v: %s", c, got)
		}
	}
	if len(seen) < 2 {
		t.Errorf("all end at the same time: %v", seen)
	}
}

func TestAHostReadsNothingOld(t *testing.T) {
	for _, c := range []struct {
		group, verb, query string
		want               int
	}{
		{authn.GroupHosts, "list", "", 200},
		{authn.GroupHosts, "list", "resourceVersion=7", 200},
		{authn.GroupHosts, "list", "resourceVersion=0", 400},
		{authn.GroupHosts, "get", "resourceVersion=0", 400},
		{authn.GroupHosts, "watch", "resourceVersion=0", 400},
		{authn.GroupHosts, "watch", "", 400},
		{authn.GroupHosts, "watch", "sendInitialEvents=false", 400},
		{authn.GroupHosts, "watch", "sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true", 200},
		{authn.GroupHosts, "watch", "sendInitialEvents=true&resourceVersion=0", 400},
		{authn.GroupController, "watch", "resourceVersion=0", 200},
	} {
		if code, _ := pass(t, c.group, c.verb, c.query, yes); code != c.want {
			t.Errorf("%+v: %d", c, code)
		}
	}
}

func TestHistoryNotReadable(t *testing.T) {
	broken := func(context.Context) (bool, error) { return true, errors.New("etcd is away") }
	if code, _ := pass(t, authn.GroupHosts, "list", "", broken); code != 503 {
		t.Errorf("%d", code)
	}
}
