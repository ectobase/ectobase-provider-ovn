// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
)

const (
	manyVPCs, endpointsPerVPC = 500, 20
	// maxPerWatch is what a watch may cost the server, in KB, with its part of the connection.
	maxPerWatch = 100
)

// vpcsOf has the VPCs of host n: one that every host has a VM in, and two others.
func vpcsOf(n int) []types.UID {
	return []types.UID{"many-0", types.UID(fmt.Sprintf("many-%d", 1+n%249)), types.UID(fmt.Sprintf("many-%d", 250+n*7%250))}
}

func hostNumber(n int) string { return fmt.Sprintf("many-%d", n) }

// watchFrom is how a watch begins with all there is.
const watchFrom = "watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true&fieldSelector="

// watchesOf is all that a host follows.
func watchesOf(n int) []string {
	const from = watchFrom
	all := []string{plane + "/tunnelhosts?" + from, plane + "/hoststates?" + from + "metadata.name%3Da." + hostNumber(n)}
	for _, v := range vpcsOf(n) {
		all = append(all, plane+"/vpcstates?"+from+"metadata.name%3D"+string(v), plane+"/endpoints?"+from+"spec.vpc%3D"+string(v))
	}
	return all
}

// What many hosts cost the server, and how fast a change is at the last of them. OVN_HOSTS
// says how many. With 2000 it takes some 2 GB and a minute, and a host cost 291 KB with VMs in
// one VPC (4 watches) and 537 KB in three (8 watches), as here. So it is the watches that count.
func TestManyHosts(t *testing.T) {
	if os.Getenv("HOSTS_URL") != "" {
		hosts(t)
		return
	}
	if testing.Short() {
		t.Skip("takes a while")
	}
	n := 300
	if s := os.Getenv("OVN_HOSTS"); s != "" {
		var err error
		if n, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	ctl := env.controllerPair(t)
	c, err := client.New(env.server.config(ctl), client.Options{Scheme: env.scheme})
	if err != nil {
		t.Fatal(err)
	}
	var all []client.Object
	for v := range manyVPCs {
		vpc := types.UID(fmt.Sprintf("many-%d", v))
		all = append(all, &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(vpc)}, Spec: dataplanev1alpha1.VPCStateSpec{Number: 1000000, MTU: 1400,
			Subnets: []dataplanev1alpha1.SubnetState{{UID: "s", Number: 1000001, IPv4: "10.0.0.0/16"}}}})
		for i := range endpointsPerVPC {
			all = append(all, endpoint(fmt.Sprintf("many-%d-%d", v, i), vpc, fmt.Sprintf("10.0.1.%d", i+2), "a.x"))
		}
	}
	for i := range n {
		name := "a." + hostNumber(i)
		all = append(all, &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.HostStateSpec{VPCs: vpcsOf(i)}},
			&dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: name}},
			&dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: fmt.Sprintf("10.1.%d.%d", i/250, i%250+1)}})
	}
	var wg sync.WaitGroup
	for w := range 32 {
		wg.Go(func() {
			for i := w; i < len(all); i += 32 {
				if err := c.Create(ctx, all[i]); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	before := memory(t, ctl)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManyHosts$", "-test.v")
	cmd.Env = append(os.Environ(), "HOSTS_URL="+env.server.url, "HOSTS="+strconv.Itoa(n), "HOSTS_CA="+env.write("cell-a.json", must(json.Marshal(env.a.Keep()))))
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	out := bufio.NewScanner(pipe)
	next := func(prefix string) string {
		for out.Scan() {
			if l, ok := strings.CutPrefix(out.Text(), prefix+" "); ok {
				return l
			}
			if strings.HasPrefix(out.Text(), "FAIL") {
				break
			}
		}
		t.Fatalf("the hosts are gone: %s", out.Text())
		return ""
	}
	next("READY")
	synced := time.Since(start).Round(time.Millisecond)
	perHost := (memory(t, ctl) - before) / 1024 / float64(n)
	t.Logf("%d hosts with %d watches each are there after %v: %.0f KB for each", n, len(watchesOf(0)), synced, perHost)
	if perWatch := perHost / float64(len(watchesOf(0))); perWatch > maxPerWatch {
		t.Errorf("a watch costs %.0f KB, more than %d", perWatch, maxPerWatch)
	}
	for i := range 3 {
		e := &dataplanev1alpha1.Endpoint{}
		if err := c.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("many-0-%d", i)}, e); err != nil {
			t.Fatal(err)
		}
		e.Annotations = map[string]string{"at": strconv.FormatInt(time.Now().UnixNano(), 10)}
		if err := c.Update(ctx, e); err != nil {
			t.Fatal(err)
		}
		t.Logf("a change is at half and at all of them after %s", next("SEEN"))
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// memory is what the server has in use after a collection, in bytes.
func memory(t *testing.T, ctl pkitest.Pair) float64 {
	c := env.http(t, &ctl)
	for range 2 {
		if code, body := c.do("GET", env.server.url+"/debug/pprof/heap?gc=1", "", nil); code != http.StatusOK {
			t.Fatalf("%d %.200s", code, body)
		}
	}
	_, body := c.do("GET", env.server.url+"/metrics", "", nil)
	sum := 0.0
	for l := range strings.Lines(body) {
		if f := strings.Fields(l); len(f) == 2 && (f[0] == "go_memstats_heap_alloc_bytes" || f[0] == "go_memstats_stack_inuse_bytes") {
			sum += must(strconv.ParseFloat(f[1], 64))
		}
	}
	return sum
}

// hosts is all hosts, in a process of its own. It prints READY once each has all that it
// follows, and for each change with a time how long it took.
func hosts(t *testing.T) {
	var kept pkitest.Kept
	if err := json.Unmarshal(must(os.ReadFile(os.Getenv("HOSTS_CA"))), &kept); err != nil {
		t.Fatal(err)
	}
	ca, n, url := pkitest.Restore(t, kept), must(strconv.Atoi(os.Getenv("HOSTS"))), os.Getenv("HOSTS_URL")
	s := &site{}
	var mu sync.Mutex
	seen := map[string][]time.Duration{}
	var ready sync.WaitGroup
	line := make(chan struct{}, 32) // so many start at once
	for i := range n {
		pair := hostPair(t, ca, hostNumber(i))
		c := s.http(t, &pair).http
		for _, w := range watchesOf(i) {
			ready.Add(1)
			go func() {
				line <- struct{}{}
				r := must(http.NewRequestWithContext(context.Background(), http.MethodGet, url+w, nil))
				resp, err := c.Do(r)
				if err != nil || resp.StatusCode != http.StatusOK {
					fmt.Println("FAIL", i, w, err, resp)
					os.Exit(1)
				}
				in, synced := bufio.NewReaderSize(resp.Body, 4096), false
				for {
					event, err := in.ReadBytes('\n')
					if err != nil {
						fmt.Println("FAIL", i, w, err)
						os.Exit(1)
					}
					if !synced {
						if bytes.Contains(event, []byte(`"k8s.io/initial-events-end":"true"`)) {
							synced = true
							<-line
							ready.Done()
						}
						continue
					}
					_, at, ok := bytes.Cut(event, []byte(`"at":"`))
					if !ok {
						continue
					}
					at, _, _ = bytes.Cut(at, []byte(`"`))
					took := time.Since(time.Unix(0, must(strconv.ParseInt(string(at), 10, 64))))
					mu.Lock()
					l := append(seen[string(at)], took)
					if seen[string(at)] = l; len(l) == n {
						slices.Sort(l)
						fmt.Println("SEEN", l[n/2], l[n-1])
					}
					mu.Unlock()
				}
			}()
		}
	}
	ready.Wait()
	fmt.Println("READY now")
	select {}
}
