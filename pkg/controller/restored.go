// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apimachinery/pkg/util/uuid"

	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// historyKey is where the API server has the History in etcd.
const historyKey = "/registry/record.ovn.ectobase.dev/histories/" + recordv1alpha1.HistoryName

// Restored marks an etcd whose data comes from a backup: the state has a new life, and is not served
// before the controller knows what runs. It has to be done before an API server serves that data,
// so it goes to etcd itself. It can be repeated.
func Restored(ctx context.Context, etcd *clientv3.Client) error {
	for {
		r, err := etcd.Get(ctx, historyKey)
		if err != nil {
			return err
		}
		if len(r.Kvs) == 0 {
			// Either it is empty, and the controller begins a life of its own, or it is another etcd.
			return errors.New("this etcd has no History: is it the provider's, with the backup in it?")
		}
		h := &recordv1alpha1.History{}
		if err := json.Unmarshal(r.Kvs[0].Value, h); err != nil {
			return fmt.Errorf("the History cannot be read: %w", err)
		}
		h.Spec = recordv1alpha1.HistorySpec{ID: string(uuid.NewUUID())}
		b, err := json.Marshal(h)
		if err != nil {
			return err
		}
		done, err := etcd.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(historyKey), "=", r.Kvs[0].ModRevision)).Then(clientv3.OpPut(historyKey, string(b))).Commit()
		if err != nil || done.Succeeded {
			return err
		}
	}
}
