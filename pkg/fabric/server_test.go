// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"os"
	"slices"
	"strconv"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }

func store(t testing.TB) client.Client { return storetest.Empty(t) }

// direct reads all from the store, so that a test knows what the backend sees. It does what
// the indexes of the cache do.
type direct struct{ client.Client }

func (d direct) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if o.FieldSelector == nil {
		return d.Client.List(ctx, l, opts...)
	}
	if err := d.Client.List(ctx, l); err != nil {
		return err
	}
	of, keep := map[string]client.IndexerFunc{byHost: hostsOf, byHolder: holderOf}, []runtime.Object(nil)
	for _, r := range o.FieldSelector.Requirements() {
		if err := meta.EachListItem(l, func(i runtime.Object) error {
			if slices.Contains(of[r.Field](i.(client.Object)), r.Value) {
				keep = append(keep, i.DeepCopyObject())
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return meta.SetList(l, keep)
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func number(version string) int {
	n, err := strconv.Atoi(version)
	if err != nil {
		panic(err)
	}
	return n
}
