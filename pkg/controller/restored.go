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

// ran is where it has what was so at the time of the backup and says nothing about now: which hosts take
// part, and where which VM runs. HostPorts is made anew from AddressPorts.
var ran = []string{
	"/registry/record.ovn.ectobase.dev/interfacerecords/",
	"/registry/dataplane.ovn.ectobase.dev/endpoints/",
	"/registry/dataplane.ovn.ectobase.dev/hoststates/",
	"/registry/dataplane.ovn.ectobase.dev/tunnelhosts/",
	"/registry/dataplane.ovn.ectobase.dev/hostports/",
}

// Restored begins a new life of the state in an etcd whose data comes from a backup. Nobody runs, and
// each host is like a new one: it takes part again once it has closed every port that the state does
// not name. So what is free in the backup can be given out, also if a host has it that is not heard of.
// It has to be done before an API server serves that data, so it goes to etcd itself. It can be
// repeated: that is another life.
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
		ops := []clientv3.Op{clientv3.OpPut(historyKey, string(b))}
		for _, prefix := range ran {
			ops = append(ops, clientv3.OpDelete(prefix, clientv3.WithPrefix()))
		}
		done, err := etcd.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(historyKey), "=", r.Kvs[0].ModRevision)).Then(ops...).Commit()
		if err != nil || done.Succeeded {
			return err
		}
	}
}
