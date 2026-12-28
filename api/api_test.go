// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package api_test checks the three API groups together.
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand"
	"os"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/apitesting/fuzzer"
	"k8s.io/apimachinery/pkg/api/apitesting/roundtrip"
	metafuzzer "k8s.io/apimachinery/pkg/apis/meta/fuzzer"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/randfill"
	"sigs.k8s.io/yaml"

	"go.opendefense.cloud/kit/apiserver/rest"

	dataplaneinstall "github.com/ectobase/ectobase-provider-ovn/api/dataplane/install"
	ovninstall "github.com/ectobase/ectobase-provider-ovn/api/ovn/install"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordinstall "github.com/ectobase/ectobase-provider-ovn/api/record/install"
)

// Nothing gets lost between the version that is written and the one that the server uses.
func TestRoundTrip(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, install := range []func(*runtime.Scheme){ovninstall.Install, dataplaneinstall.Install, recordinstall.Install} {
		install(scheme)
	}
	codecs := serializer.NewCodecFactory(scheme)
	raw := func(serializer.CodecFactory) []any {
		return []any{func(r *runtime.RawExtension, _ randfill.Continue) { r.Raw = []byte(`{"epoch":1}`) }}
	}
	f := fuzzer.FuzzerFor(fuzzer.MergeFuzzerFuncs(metafuzzer.Funcs, raw), rand.NewSource(rand.Int63()), codecs)
	roundtrip.RoundTripTypesWithoutProtobuf(t, scheme, codecs, f, nil)
}

// What the documentation shows is right.
func TestExamples(t *testing.T) {
	scheme := runtime.NewScheme()
	ovninstall.Install(scheme)
	decoder := serializer.NewCodecFactory(scheme, serializer.EnableStrict).UniversalDecoder()
	b, err := os.ReadFile("testdata/web.yaml")
	if err != nil {
		t.Fatal(err)
	}
	kinds := 0
	for doc := range bytes.SplitSeq(b, []byte("\n---\n")) {
		obj, gvk, err := decoder.Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, doc)
		}
		if p, ok := obj.(rest.PrepareForCreater); ok {
			p.PrepareForCreate(context.Background())
		}
		if errs := obj.(rest.Validater).Validate(context.Background()); len(errs) > 0 {
			t.Errorf("%s: %v", gvk.Kind, errs)
		}
		kinds++
	}
	if kinds != 4 {
		t.Errorf("%d objects", kinds)
	}
}

func TestExampleInterface(t *testing.T) {
	b, err := os.ReadFile("testdata/interface.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var iface struct {
		Attachment struct {
			Ref        struct{ APIGroup, Kind string }
			Parameters json.RawMessage
		}
	}
	if err := yaml.Unmarshal(b, &iface); err != nil {
		t.Fatal(err)
	}
	if r := iface.Attachment.Ref; r.APIGroup != v1alpha1.GroupName || r.Kind != v1alpha1.KindSubnet {
		t.Errorf("ref = %+v", r)
	}
	p, err := v1alpha1.DecodeInterfaceParameters(iface.Attachment.Parameters)
	if err != nil || !slices.Equal(p.Addresses, []string{"web-1", "web-1-v6"}) {
		t.Errorf("parameters = %+v, %v", p, err)
	}
}
