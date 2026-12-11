package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/metadata"
	"github.com/spf13/pflag"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	"go.origincloud.eu/sdk/core"
	cliflag "k8s.io/component-base/cli/flag"
)

// credentialName is how hack/check_no_credentials.py recognizes a
// credential by its name.
var credentialName = regexp.MustCompile(`(?i)TOKEN|SECRET|PASSW(OR)?D|CREDENTIAL|IMPERSONATE|KEY`)

// The provider's own flags are --project and --region, and none of them
// takes a credential. The rest of the command's flags are Kubernetes' own,
// which reach the Kubernetes API, never Origin Cloud's.
func TestTheProviderTakesNoCredentialFlag(t *testing.T) {
	fss := cliflag.NamedFlagSets{}
	addFlags(fss.FlagSet("origincloud"), &settings{})
	var names []string
	fss.FlagSet("origincloud").VisitAll(func(f *pflag.Flag) {
		names = append(names, f.Name)
		if credentialName.MatchString(f.Name) || credentialName.MatchString(f.Usage) {
			t.Errorf("flag --%s looks like it takes a credential: %s", f.Name, f.Usage)
		}
	})
	if strings.Join(names, ",") != "project,region" {
		t.Errorf("the provider's flags are %v, want project and region: a new one needs this test's review", names)
	}

	command, err := newCommand(&settings{}, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"project", "region", "cloud-provider", "cloud-config"} {
		if command.Flags().Lookup(name) == nil {
			t.Errorf("the command has no --%s", name)
		}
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

	client, err := newClient(context.Background(), "", core.WithEndpoint(api.URL), core.WithHTTPClient(api.Client()))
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
	p, err := newProvider(context.Background(), &settings{project: "flag-project", clusterName: "kubernetes"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.ProviderName() != "origincloud" {
		t.Fatalf("ProviderName = %q", p.ProviderName())
	}
	if _, err := newProvider(context.Background(), &settings{clusterName: "kubernetes"}, nil); err == nil || !strings.Contains(err.Error(), "--project") {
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
