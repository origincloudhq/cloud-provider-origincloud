package cloud

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"k8s.io/component-base/metrics/testutil"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// answers is a transport that answers every request with status and body.
func answers(status int, body string) roundTrip {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func TestTheOutcomeOfACall(t *testing.T) {
	const (
		host     = "https://network.eu-central1.origincloudapis.eu"
		get      = host + "/v1beta1/projects/p/regions/r/targetGroups/tg-secret"
		wait     = host + "/v1beta1/projects/p/zones/z/operations/op-secret:wait"
		info     = `"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"%s"}]`
		tooMany  = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED",` + info + `}}`
		failedOp = `{"done":true,"error":{"code":9,` + info + `}}`
	)
	reason := func(body, r string) string { return strings.Replace(body, "%s", r, 1) }
	for _, test := range []struct {
		name, verb, url string
		next            roundTrip
		method, code    string
	}{
		{"success", "GET", get, answers(200, `{}`), "GetTargetGroup", "OK"},
		{"a refusal's reason", "GET", get, answers(429, reason(tooMany, "QUOTA_EXCEEDED")), "GetTargetGroup", "QUOTA_EXCEEDED"},
		{"a reason that isn't one", "GET", get, answers(429, reason(tooMany, "tg-secret")), "GetTargetGroup", "RESOURCE_EXHAUSTED"},
		{"a proxy's answer", "GET", get, answers(502, `bad gateway`), "GetTargetGroup", "HTTP_502"},
		{"a pending operation", "POST", wait, answers(200, `{"done":false}`), "WaitOperation", "OK"},
		{"a failed operation", "POST", wait, answers(200, reason(failedOp, "CONFLICT")), "WaitOperation", "CONFLICT"},
		{"a failed operation without a reason", "POST", wait, answers(200, `{"done":true,"error":{"code":9}}`), "WaitOperation", "FAILED_PRECONDITION"},
		{"no answer", "GET", get, func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }, "GetTargetGroup", "NO_RESPONSE"},
		{"a deadline", "GET", get, func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }, "GetTargetGroup", "DEADLINE_EXCEEDED"},
		{"an unknown path", "GET", host + "/v1beta1/secret", answers(200, `{}`), "unknown", "OK"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := "network"
			if test.method == unknown {
				service = unknown
			}
			counter := requestsTotal.WithLabelValues(service, test.method, test.code)
			before, err := testutil.GetCounterMetricValue(counter)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(test.verb, test.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := CountCalls(test.next).RoundTrip(req); err == nil {
				_ = resp.Body.Close()
			}
			if after, err := testutil.GetCounterMetricValue(counter); err != nil || after != before+1 {
				t.Errorf("%s %s %s counted %v times, %v", service, test.method, test.code, after-before, err)
			}
		})
	}
}

// The SDK reads the body the transport read before it.
func TestTheBodyIsHandedOn(t *testing.T) {
	req, err := http.NewRequest("GET", "https://location.origincloudapis.eu/v1beta1/zones", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := CountCalls(answers(200, `{"zones":[]}`)).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != `{"zones":[]}` {
		t.Fatalf("read %q, %v", body, err)
	}
}
