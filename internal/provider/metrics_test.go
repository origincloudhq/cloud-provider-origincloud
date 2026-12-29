package provider

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	"go.origincloud.eu/sdk/core"
	"k8s.io/component-base/metrics/legacyregistry"
)

// redirect sends every request to the test server and keeps its Host, which
// names the service called.
type redirect struct{ to *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	moved := req.Clone(req.Context())
	moved.Host = req.URL.Host
	moved.URL.Scheme, moved.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(moved)
}

// overHTTP makes w's provider call the fake as it calls the API: through the
// SDK and the counting transport, with pages of pageSize.
func (w *lbWorld) overHTTP(pageSize int) {
	w.t.Helper()
	server := httptest.NewServer(w.f.Handler(pageSize))
	w.t.Cleanup(server.Close)
	to, err := url.Parse(server.URL)
	if err != nil {
		w.t.Fatal(err)
	}
	client, err := core.NewClient(context.Background(),
		core.WithCredentials(core.AccessToken("test")),
		core.WithImpersonateServiceAccount(""),
		core.WithRegion(""),
		core.WithHTTPClient(&http.Client{Transport: cloud.CountCalls(redirect{to})}))
	if err != nil {
		w.t.Fatal(err)
	}
	w.p, err = New(Config{Cloud: cloud.New(client), Project: project, ClusterName: cluster, Services: w.svc, Nodes: &nodeList{}, Identity: clusterUID(testClusterUID)})
	if err != nil {
		w.t.Fatal(err)
	}
}

// metric returns the values of a metric of /metrics by its labels, such as
// "compute GetInstance OK": a counter's value, a histogram's count.
func metric(t *testing.T, name string) map[string]int {
	t.Helper()
	families, err := legacyregistry.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]int{}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			key := strings.TrimSpace(labels["service"] + " " + labels["method"] + " " + labels["code"])
			values[key] = int(m.GetCounter().GetValue()) + int(m.GetHistogram().GetSampleCount())
		}
	}
	return values
}

// since returns what a metric grew by after before.
func since(t *testing.T, name string, before map[string]int) map[string]int {
	t.Helper()
	grown := metric(t, name)
	for key, value := range before {
		if grown[key] -= value; grown[key] == 0 {
			delete(grown, key)
		}
	}
	return grown
}

const (
	requests  = "origincloud_ccm_api_requests_total"
	durations = "origincloud_ccm_api_request_duration_seconds"
)

// One EnsureLoadBalancer and one node sync are counted call by call: the
// pages of a list and the polls of an operation each on their own.
func TestTheAPICallsAreCounted(t *testing.T) {
	w := newLBWorld(t)
	nodes := []string{"a", "b"}
	first := w.node(nodes[0], az1, "subnet-a")
	second := w.node(nodes[1], az1, "subnet-a")
	w.overHTTP(1)

	svc := service("uid-1", tcp("http", 80, 30080))
	before, timed := metric(t, requests), metric(t, durations)
	w.ensure(svc, first, second)
	got := since(t, requests, before)
	want := map[string]int{
		"compute GetInstance OK":               2,
		"compute ListInstances OK":             3,
		"compute UpdateInstance OK":            2,
		"compute WaitOperation OK":             2,
		"location ListZones OK":                1,
		"network CreateFloatingIp OK":          1,
		"network CreateListener OK":            1,
		"network CreateNetworkLoadBalancer OK": 1,
		"network CreateTargetGroup OK":         1,
		"network GetFloatingIp OK":             1,
		"network GetListener OK":               1,
		"network GetNetworkInterface OK":       1,
		"network GetNetworkLoadBalancer OK":    1,
		"network GetTargetGroup OK":            1,
		"network ListFloatingIps OK":           1,
		"network ListListeners OK":             1,
		"network ListNetworkLoadBalancers OK":  1,
		"network ListTargetGroups OK":          1,
		"network WaitOperation OK":             4,
	}
	if !maps.Equal(got, want) {
		t.Errorf("EnsureLoadBalancer counted %v\nwant %v", got, want)
	}
	// The API saw as many of each, an operation's polls under its change.
	arrived, polls := map[string]int{}, 0
	for kind, n := range w.f.Calls {
		if strings.HasPrefix(kind, "Wait") {
			polls += n
		} else {
			arrived[kind] = n
		}
	}
	counted, waited := map[string]int{}, 0
	for key, n := range got {
		if method := strings.Fields(key)[1]; method == "WaitOperation" {
			waited += n
		} else {
			counted[method] += n
		}
	}
	if !maps.Equal(counted, arrived) || waited != polls {
		t.Errorf("counted %v and %d polls, the API saw %v and %d", counted, waited, arrived, polls)
	}
	// Every call has its latency observed.
	var calls, observed int
	for _, n := range got {
		calls += n
	}
	for _, n := range since(t, durations, timed) {
		observed += n
	}
	if observed != calls {
		t.Errorf("%d latencies observed for %d calls", observed, calls)
	}

	before = metric(t, requests)
	if _, err := w.p.InstanceMetadata(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	got = since(t, requests, before)
	want = map[string]int{
		"compute GetInstance OK":     1,
		"network ListFloatingIps OK": 1,
	}
	if !maps.Equal(got, want) {
		t.Errorf("the node sync counted %v\nwant %v", got, want)
	}
}
