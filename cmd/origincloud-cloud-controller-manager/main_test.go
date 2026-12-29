package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/metadata"
	"github.com/spf13/pflag"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	"go.origincloud.eu/sdk/core"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/metrics/legacyregistry"
)

// credentialName is how hack/check_no_credentials.py recognizes a
// credential by its name.
var credentialName = regexp.MustCompile(`(?i)TOKEN|SECRET|PASSW(OR)?D|CREDENTIAL|IMPERSONATE|KEY`)

// None of the provider's own flags takes a credential's value: --credentials
// picks a source, and --federated-token-file names a file. The rest of the
// command's flags are Kubernetes' own, which reach the Kubernetes API, never
// Origin Cloud's.
func TestTheProviderTakesNoCredentialFlag(t *testing.T) {
	fss := cliflag.NamedFlagSets{}
	addFlags(fss.FlagSet("origincloud"), &settings{})
	var names []string
	fss.FlagSet("origincloud").VisitAll(func(f *pflag.Flag) {
		names = append(names, f.Name)
		if f.Name == "credentials" || f.Name == "federated-token-file" || f.Name == "project" {
			return
		}
		if credentialName.MatchString(f.Name) || credentialName.MatchString(f.Usage) {
			t.Errorf("flag --%s looks like it takes a credential: %s", f.Name, f.Usage)
		}
	})
	if got := strings.Join(names, ","); got != "credentials,federated-token-file,node-port-range,node-security-groups,project,region" {
		t.Errorf("the provider's flags are %v: a new one needs this test's review", names)
	}

	command, err := newCommand(&settings{}, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"project", "region", "credentials", "federated-token-file", "cloud-provider", "cloud-config"} {
		if command.Flags().Lookup(name) == nil {
			t.Errorf("the command has no --%s", name)
		}
	}
}

func TestTheCredentialFlagsDefaults(t *testing.T) {
	t.Setenv("ORIGINCLOUD_OIDC_TOKEN_FILE", "/var/run/token")
	s := &settings{}
	addFlags(pflag.NewFlagSet("origincloud", pflag.ContinueOnError), s)
	// The variable is read with the token file source only, so that alone it
	// doesn't make the default source refuse to start.
	if s.credentials != "metadata" || s.tokenFile != "" {
		t.Fatalf("--credentials=%q --federated-token-file=%q", s.credentials, s.tokenFile)
	}
	if _, err := credentialsFor(s); err != nil {
		t.Errorf("the default source with ORIGINCLOUD_OIDC_TOKEN_FILE set: %v", err)
	}
	s.credentials = credentialsTokenFile
	if _, err := credentialsFor(s); err != nil {
		t.Errorf("the token file source with ORIGINCLOUD_OIDC_TOKEN_FILE only: %v", err)
	}
}

// metadataServer serves the metadata service: a session, the service
// account's token and the instance.
func metadataServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			_, _ = w.Write([]byte("session-1"))
		case r.Method == http.MethodGet && r.URL.Path == "/latest/meta-data/service-account/token":
			if r.Header.Get("X-Origincloud-Metadata-Token") != "session-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"` + token + `","expires_at":"` + time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339) + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/origin/v1/instance":
			_, _ = w.Write([]byte(`{"name":"//compute.origincloudapis.eu/projects/node-project/zones/eu-central1-az1/instances/i-1","zone":"eu-central1-az1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The client authenticates with the metadata service's token only,
// whatever credentials the environment offers.
func TestTheClientAuthenticatesOnlyThroughTheMetadataService(t *testing.T) {
	meta := metadataServer(t, "from-metadata")
	keyFile := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(keyFile, []byte(`{"type":"service_account_key"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORIGINCLOUD_METADATA_ENDPOINT", meta.URL)
	t.Setenv("ORIGINCLOUD_ACCESS_TOKEN", "from-environment")
	t.Setenv("ORIGINCLOUD_CREDENTIALS_FILE", keyFile)
	t.Setenv("ORIGINCLOUD_OIDC_TOKEN", "from-oidc")
	t.Setenv("ORIGINCLOUD_IMPERSONATE_SERVICE_ACCOUNT", "//iam.origincloudapis.eu/organizations/o/serviceAccounts/other")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var mu sync.Mutex
	var auth []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/p/zones/eu-central1-az1/instances/i-1"}`))
	}))
	t.Cleanup(api.Close)

	credentials, err := credentialsFor(&settings{credentials: credentialsMetadata})
	if err != nil {
		t.Fatal(err)
	}
	client, err := newClient(context.Background(), "", credentials, core.WithEndpoint(api.URL), core.WithHTTPClient(api.Client()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := computev1beta1.NewInstanceClient(client).GetInstance(context.Background(), &computev1beta1.GetInstanceRequest{Name: "projects/p/zones/eu-central1-az1/instances/i-1"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auth) != 1 || auth[0] != "Bearer from-metadata" {
		t.Fatalf("the API was called with %q, want the metadata service's token only", auth)
	}
}

func TestProjectComesFromTheMetadataService(t *testing.T) {
	meta := metadataServer(t, "t")
	got, err := projectOfInstance(context.Background(), metadata.Client{Endpoint: meta.URL})
	if err != nil || got != "node-project" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestTheProjectFlagOverridesTheMetadataService(t *testing.T) {
	// No metadata service answers: --project needs none.
	t.Setenv("ORIGINCLOUD_METADATA_ENDPOINT", "http://127.0.0.1:1")
	p, err := newProvider(context.Background(), &settings{credentials: credentialsMetadata, project: "flag-project", clusterName: "kubernetes"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ProviderName() != "origincloud" {
		t.Fatalf("ProviderName = %q", p.ProviderName())
	}
	if _, err := newProvider(context.Background(), &settings{credentials: credentialsMetadata, clusterName: "kubernetes"}, nil); err == nil || !strings.Contains(err.Error(), "--project") {
		t.Fatalf("without --project and a metadata service: %v, want an error naming --project", err)
	}
}

func TestTheProviderTakesNoCloudConfig(t *testing.T) {
	for _, config := range []string{"", "  \n"} {
		if err := refuseCloudConfig(strings.NewReader(config)); err != nil {
			t.Errorf("an empty cloud config is refused: %v", err)
		}
	}
	if err := refuseCloudConfig(nil); err != nil {
		t.Errorf("no cloud config is refused: %v", err)
	}
	if err := refuseCloudConfig(strings.NewReader("[Global]\naccess-token = abc\n")); err == nil {
		t.Error("a cloud config is accepted")
	}
}

// forbiddenMetadataService fails the test when anything asks it.
func forbiddenMetadataService(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the metadata service was called: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ORIGINCLOUD_METADATA_ENDPOINT", srv.URL)
}

// With a token file, the client authenticates with what the security token
// service gives for the file's current token, whatever credentials the
// environment offers, and never asks the metadata service.
func TestTheClientAuthenticatesWithTheTokenFile(t *testing.T) {
	forbiddenMetadataService(t)
	t.Setenv("ORIGINCLOUD_ACCESS_TOKEN", "from-environment")
	t.Setenv("ORIGINCLOUD_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "key.json"))
	t.Setenv("ORIGINCLOUD_OIDC_TOKEN", "from-oidc")
	t.Setenv("ORIGINCLOUD_IMPERSONATE_SERVICE_ACCOUNT", "//iam.origincloudapis.eu/organizations/o/serviceAccounts/other")

	var mu sync.Mutex
	var subjects, auth []string
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		subjects = append(subjects, r.PostFormValue("subject_token"))
		w.Header().Set("Content-Type", "application/json")
		// It expires within the SDK's margin, so that every call exchanges.
		_, _ = w.Write([]byte(`{"access_token":"for-` + r.PostFormValue("subject_token") + `","token_type":"Bearer","expires_in":1}`))
	}))
	t.Cleanup(sts.Close)
	t.Setenv("ORIGINCLOUD_STS_ENDPOINT", sts.URL)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auth = append(auth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/p/zones/eu-central1-az1/instances/i-1"}`))
	}))
	t.Cleanup(api.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	credentials, err := credentialsFor(&settings{credentials: credentialsTokenFile, tokenFile: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	client, err := newClient(context.Background(), "", credentials, core.WithEndpoint(api.URL), core.WithHTTPClient(api.Client()))
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"first", "rotated"} {
		if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := computev1beta1.NewInstanceClient(client).GetInstance(context.Background(), &computev1beta1.GetInstanceRequest{Name: "projects/p/zones/eu-central1-az1/instances/i-1"}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(subjects, ","); got != "first,rotated" {
		t.Errorf("the exchanged tokens are %q", got)
	}
	if got := strings.Join(auth, ","); got != "Bearer for-first,Bearer for-rotated" {
		t.Errorf("the API was called with %q", got)
	}
}

func TestStartingWithATokenFile(t *testing.T) {
	forbiddenMetadataService(t)
	s := settings{credentials: credentialsTokenFile, tokenFile: "/nonexistent", clusterName: "kubernetes"}
	if _, err := newProvider(context.Background(), &s, nil); err == nil || !strings.Contains(err.Error(), "--project is required") {
		t.Errorf("without --project: %v", err)
	}
	s.project = "flag-project"
	if _, err := newProvider(context.Background(), &s, nil); err != nil {
		t.Errorf("with --project: %v", err)
	}
	s.tokenFile = ""
	t.Setenv("ORIGINCLOUD_OIDC_TOKEN_FILE", "")
	if _, err := newProvider(context.Background(), &s, nil); err == nil || !strings.Contains(err.Error(), "--federated-token-file") {
		t.Errorf("without a token file: %v", err)
	}
}

func TestAnUnknownCredentialSourceIsRefused(t *testing.T) {
	forbiddenMetadataService(t)
	for _, source := range []string{"", "environment"} {
		_, err := newProvider(context.Background(), &settings{credentials: source, project: "p", clusterName: "kubernetes"}, nil)
		if err == nil || !strings.Contains(err.Error(), "--credentials") {
			t.Errorf("--credentials=%q: %v", source, err)
		}
	}
}

func TestATokenFileWithTheMetadataSourceIsRefused(t *testing.T) {
	forbiddenMetadataService(t)
	s := &settings{clusterName: "kubernetes", project: "p"}
	fs := pflag.NewFlagSet("origincloud", pflag.ContinueOnError)
	addFlags(fs, s)
	if err := fs.Parse([]string{"--project=p", "--federated-token-file=/var/run/token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := newProvider(context.Background(), s, nil); err == nil || !strings.Contains(err.Error(), "--federated-token-file") {
		t.Fatalf("got %v, want a refusal naming --federated-token-file", err)
	}
}

func TestTheSTSEndpointMustBeHTTPS(t *testing.T) {
	s := &settings{credentials: credentialsTokenFile, tokenFile: "/var/run/token"}
	for endpoint, ok := range map[string]bool{
		"":                              true,
		"https://sts.example.com":       true,
		"http://127.0.0.1:8080":         true,
		"http://[::1]:8080":             true,
		"http://localhost:8080":         true,
		"http://sts.example.com":        false,
		"http://10.0.0.1":               false,
		"http://localhost.example.com":  false,
		"sts.example.com":               false,
		"https://":                      false,
		"https://:443":                  false,
		"HTTPS://sts.example.com":       true,
		"http://127.0.0.1@evil.example": false,
	} {
		t.Setenv("ORIGINCLOUD_STS_ENDPOINT", endpoint)
		_, err := credentialsFor(s)
		if (err == nil) != ok {
			t.Errorf("ORIGINCLOUD_STS_ENDPOINT=%q: %v", endpoint, err)
		}
		if err != nil && endpoint != "" && strings.Contains(err.Error(), endpoint) {
			t.Errorf("the refusal repeats the endpoint: %v", err)
		}
	}
}

// federated is a client on the token file source, with a security token
// service that answers with sts and an API that counts the Authorization
// headers it is sent.
type federated struct {
	tokenFile string
	get       func() error

	mu        sync.Mutex
	exchanges int
	auth      []string
}

func newFederated(t *testing.T, sts http.HandlerFunc) *federated {
	t.Helper()
	forbiddenMetadataService(t)
	f := &federated{tokenFile: filepath.Join(t.TempDir(), "token")}
	stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.exchanges++
		f.mu.Unlock()
		sts(w, r)
	}))
	t.Cleanup(stsServer.Close)
	t.Setenv("ORIGINCLOUD_STS_ENDPOINT", stsServer.URL)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/p/zones/eu-central1-az1/instances/i-1"}`))
	}))
	t.Cleanup(api.Close)
	credentials, err := credentialsFor(&settings{credentials: credentialsTokenFile, tokenFile: f.tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	client, err := newClient(context.Background(), "", credentials, core.WithEndpoint(api.URL), core.WithHTTPClient(api.Client()))
	if err != nil {
		t.Fatal(err)
	}
	f.get = func() error {
		_, err := computev1beta1.NewInstanceClient(client).GetInstance(context.Background(), &computev1beta1.GetInstanceRequest{Name: "projects/p/zones/eu-central1-az1/instances/i-1"})
		return err
	}
	return f
}

func (f *federated) writeToken(t *testing.T, token string) {
	t.Helper()
	if err := os.WriteFile(f.tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestALongLivedAccessTokenIsExchangedOnce(t *testing.T) {
	f := newFederated(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access","token_type":"Bearer","expires_in":3600}`))
	})
	f.writeToken(t, "subject")
	for range 3 {
		if err := f.get(); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := strings.Join(f.auth, ","); f.exchanges != 1 || got != "Bearer access,Bearer access,Bearer access" {
		t.Fatalf("%d exchanges, the API was called with %q", f.exchanges, got)
	}
}

func TestAnUnusableTokenFileFails(t *testing.T) {
	for name, content := range map[string]*string{"missing": nil, "empty": new(""), "blank": new(" \n")} {
		t.Run(name, func(t *testing.T) {
			f := newFederated(t, func(http.ResponseWriter, *http.Request) {})
			if content != nil {
				f.writeToken(t, *content)
			}
			if err := f.get(); err == nil || !strings.Contains(err.Error(), "token file") {
				t.Fatalf("got %v, want an error about the token file", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.exchanges != 0 || len(f.auth) != 0 {
				t.Errorf("%d exchanges and %d API calls, want none", f.exchanges, len(f.auth))
			}
		})
	}
}

func TestARefusedExchangeFailsWithoutTheToken(t *testing.T) {
	const subject = "subject-token-value"
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"invalid grant":         {http.StatusBadRequest, `{"error":"invalid_grant","error_description":"` + subject + `"}`},
		"forbidden":             {http.StatusForbidden, `{"error":"access_denied"}`},
		"server error":          {http.StatusInternalServerError, `{"error":"server_error"}`},
		"server error, no JSON": {http.StatusBadGateway, "bad gateway: " + subject},
		"unavailable":           {http.StatusServiceUnavailable, subject},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFederated(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(answer.status)
				_, _ = w.Write([]byte(answer.body))
			})
			f.writeToken(t, subject)
			err := f.get()
			if err == nil {
				t.Fatal("the call succeeded")
			}
			if strings.Contains(err.Error(), subject) {
				t.Errorf("the error holds the token: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.exchanges == 0 || len(f.auth) != 0 {
				t.Errorf("%d exchanges and %d API calls, want an exchange and no call", f.exchanges, len(f.auth))
			}
		})
	}
}

func TestTheNodeSecurityGroupsFlag(t *testing.T) {
	t.Setenv("ORIGINCLOUD_NODE_SECURITY_GROUPS", " a, b ,,")
	s := &settings{}
	addFlags(pflag.NewFlagSet("origincloud", pflag.ContinueOnError), s)
	if got := splitList(s.nodeGroups); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("from the environment: %q", got)
	}
}

// The client the provider gets counts its calls in the metrics.
func TestTheClientCountsItsCalls(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(api.Close)
	client, err := newClient(context.Background(), "", core.AccessToken("t"), core.WithEndpoint(api.URL))
	if err != nil {
		t.Fatal(err)
	}
	counted := func() (n float64) {
		families, err := legacyregistry.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() == "origincloud_ccm_api_requests_total" {
				for _, m := range family.GetMetric() {
					n += m.GetCounter().GetValue()
				}
			}
		}
		return n
	}
	before := counted()
	if _, err := computev1beta1.NewInstanceClient(client).GetInstance(context.Background(), &computev1beta1.GetInstanceRequest{Name: "projects/p/zones/eu-central1-az1/instances/i-1"}); err != nil {
		t.Fatal(err)
	}
	if got := counted() - before; got != 1 {
		t.Fatalf("%v calls counted, want 1", got)
	}
}
