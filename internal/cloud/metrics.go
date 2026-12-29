package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/code"
	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
)

const (
	metricsNamespace = "origincloud_ccm"
	metricsSubsystem = "api"
)

// The metrics of the calls to the API, on the registry Kubernetes' /metrics
// serves.
var (
	requestsTotal = k8smetrics.NewCounterVec(&k8smetrics.CounterOpts{
		Namespace:      metricsNamespace,
		Subsystem:      metricsSubsystem,
		Name:           "requests_total",
		Help:           "Requests to the Origin Cloud API, by service, RPC and outcome (OK or the error's reason).",
		StabilityLevel: k8smetrics.ALPHA,
	}, []string{"service", "method", "code"})

	requestDuration = k8smetrics.NewHistogramVec(&k8smetrics.HistogramOpts{
		Namespace: metricsNamespace,
		Subsystem: metricsSubsystem,
		Name:      "request_duration_seconds",
		Help:      "Latency of requests to the Origin Cloud API, by service and RPC.",
		// An operation poll is held up to a minute by the API.
		Buckets:        []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 90},
		StabilityLevel: k8smetrics.ALPHA,
	}, []string{"service", "method"})
)

func init() {
	legacyregistry.MustRegister(requestsTotal, requestDuration)
}

const (
	// codeOK is the code of a call that succeeded.
	codeOK = "OK"
	// codeNoResponse is the code of a call that got no answer.
	codeNoResponse = "NO_RESPONSE"
	// unknown stands for a service or a method no RPC is known for.
	unknown = "unknown"

	// The most of a response body the SDK reads.
	maxResponseBytes = 32 << 20
)

// CountCalls returns a transport that sends requests with next, and counts
// and times every one in the metrics. It sits below the SDK, so that each
// page of a list, each poll of an operation and each retried attempt is a
// call of its own.
func CountCalls(next http.RoundTripper) http.RoundTripper {
	return countingTransport{next: next}
}

type countingTransport struct{ next http.RoundTripper }

func (t countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	service, method, operation := unknown, unknown, false
	if route, ok := RouteOf(req.Method, req.URL.Hostname(), req.URL.EscapedPath()); ok {
		service, method = route.Service, string(route.Method.Name())
		operation = route.Method.Output().FullName() == "google.longrunning.Operation"
	}
	start := time.Now()
	record := func(code string) {
		requestsTotal.WithLabelValues(service, method, code).Inc()
		requestDuration.WithLabelValues(service, method).Observe(time.Since(start).Seconds())
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		record(codeOfTransport(req.Context(), err))
		return nil, err
	}
	// The body is read here: a call lasts until it has arrived, and it says
	// why a call was refused.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	rest := resp.Body
	replay := io.Reader(bytes.NewReader(body))
	switch {
	case err != nil:
		record(codeOfTransport(req.Context(), err))
		replay = io.MultiReader(replay, failingReader{err})
	default:
		record(codeOfResponse(resp.StatusCode, body, operation))
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{replay, rest}
	return resp, nil
}

// failingReader hands on the error reading a body ended with.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func codeOfTransport(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "DEADLINE_EXCEEDED"
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		return "CANCELLED"
	}
	return codeNoResponse
}

// reasonPattern is the form of the API's error reasons and canonical codes.
// Anything else isn't taken for a label's value, which keeps them bounded.
var reasonPattern = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)

// apiStatus is a google.rpc.Status in either of its JSON forms: a refused
// call's, whose code is the HTTP status and status the canonical code, and
// a failed operation's, whose code is the canonical code.
type apiStatus struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Details []struct {
		// Reason is ErrorInfo's.
		Reason string `json:"reason"`
		Type   string `json:"@type"`
	} `json:"details"`
}

func (s apiStatus) reason() string {
	for _, d := range s.Details {
		if strings.HasSuffix(d.Type, "/google.rpc.ErrorInfo") && reasonPattern.MatchString(d.Reason) {
			return d.Reason
		}
	}
	return ""
}

// codeOfResponse returns the code label of an answer. operation says that
// the RPC answers with an operation, which may carry the change's failure.
func codeOfResponse(status int, body []byte, operation bool) string {
	if status == http.StatusOK && !operation {
		return codeOK
	}
	var answer struct {
		Done  bool       `json:"done"`
		Error *apiStatus `json:"error"`
	}
	parsed := json.Unmarshal(body, &answer) == nil && answer.Error != nil
	if status == http.StatusOK {
		if !parsed || !answer.Done {
			return codeOK
		}
		if reason := answer.Error.reason(); reason != "" {
			return reason
		}
		return code.Code(answer.Error.Code).String()
	}
	if parsed {
		if reason := answer.Error.reason(); reason != "" {
			return reason
		}
		if reasonPattern.MatchString(answer.Error.Status) {
			return answer.Error.Status
		}
	}
	// An answer that isn't the API's, such as a proxy's.
	return "HTTP_" + strconv.Itoa(status)
}
