// Command origincloud-cloud-controller-manager is Kubernetes' cloud
// controller manager with the Origin Cloud provider, `origincloud`, for a
// cluster whose nodes are Origin Cloud instances and run with
// `--cloud-provider=external`. Run it with `--cloud-provider=origincloud`,
// on a node of the cluster, or outside it with
// `--credentials=federated-token-file`.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	"github.com/origincloudhq/cloud-provider-origincloud/internal/metadata"
	"github.com/origincloudhq/cloud-provider-origincloud/internal/provider"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.origincloud.eu/sdk/core"
	"k8s.io/apimachinery/pkg/util/wait"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/app"
	"k8s.io/cloud-provider/app/config"
	"k8s.io/cloud-provider/names"
	"k8s.io/cloud-provider/options"
	"k8s.io/component-base/cli"
	cliflag "k8s.io/component-base/cli/flag"
	_ "k8s.io/component-base/logs/json/register"          // the optional JSON log format
	_ "k8s.io/component-base/metrics/prometheus/clientgo" // client-go's metrics
	_ "k8s.io/component-base/metrics/prometheus/version"  // the version metric
	"k8s.io/klog/v2"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// settings are the provider's own flags. None of them takes a credential's
// value: --credentials picks its source, and --federated-token-file names a
// file.
type settings struct {
	project     string
	region      string
	credentials string
	tokenFile   string
	// nodeGroups is --node-security-groups, a comma-separated list.
	nodeGroups string
	// nodePorts is --node-port-range.
	nodePorts string
	// clusterName is Kubernetes' --cluster-name, which tags what the
	// provider creates; cloudInitializer takes it from the shared config.
	clusterName string
}

func main() {
	command, err := newCommand(&settings{}, wait.NeverStop)
	if err != nil {
		klog.Fatalf("origincloud-cloud-controller-manager: %v", err)
	}
	os.Exit(cli.Run(command))
}

// newCommand returns the cloud controller manager's command with the
// provider registered as `origincloud` and its flags in their own section.
func newCommand(s *settings, stop <-chan struct{}) (*cobra.Command, error) {
	ccmOptions, err := options.NewCloudControllerManagerOptions()
	if err != nil {
		return nil, fmt.Errorf("initializing the options: %w", err)
	}
	fss := cliflag.NamedFlagSets{}
	addFlags(fss.FlagSet(provider.ProviderName), s)

	cloudprovider.RegisterCloudProvider(provider.ProviderName, func(config io.Reader) (cloudprovider.Interface, error) {
		return newProvider(context.Background(), s, config)
	})
	initializer := func(c *config.CompletedConfig) cloudprovider.Interface { return cloudInitializer(c, s) }
	command := app.NewCloudControllerManagerCommand(ccmOptions, initializer, app.DefaultInitFuncConstructors, names.CCMControllerAliases(), fss, stop)
	command.Use = "origincloud-cloud-controller-manager"
	return command, nil
}

func addFlags(fs *pflag.FlagSet, s *settings) {
	fs.StringVar(&s.project, "project", "", "the project whose instances are the cluster's nodes (default: with --credentials=metadata, the project of the instance the cloud controller manager runs on; required with --credentials=federated-token-file)")
	fs.StringVar(&s.region, "region", os.Getenv("ORIGINCLOUD_REGION"), "the region whose API to call (default $ORIGINCLOUD_REGION; empty, the regionless one)")
	fs.StringVar(&s.credentials, "credentials", credentialsMetadata, "where the Origin Cloud credential comes from: metadata, the service account of the instance the cloud controller manager runs on, or federated-token-file, the workload service account the token in --federated-token-file is exchanged for")
	fs.StringVar(&s.tokenFile, "federated-token-file", "", "with --credentials=federated-token-file, the file holding the Kubernetes service account token to exchange, read again at every exchange (default $ORIGINCLOUD_OIDC_TOKEN_FILE)")
	fs.StringVar(&s.nodeGroups, "node-security-groups", os.Getenv("ORIGINCLOUD_NODE_SECURITY_GROUPS"), "the security groups of the nodes, as comma-separated full names, to keep ingress rules in that admit each LoadBalancer Service's clients on its NodePorts (default $ORIGINCLOUD_NODE_SECURITY_GROUPS; empty, no security group is changed)")
	fs.StringVar(&s.nodePorts, "node-port-range", cmp.Or(os.Getenv("ORIGINCLOUD_NODE_PORT_RANGE"), provider.DefaultNodePortRange), "with --node-security-groups, the NodePorts they may be opened on, as <first>-<last>; a Service with a NodePort outside it is refused (default $ORIGINCLOUD_NODE_PORT_RANGE, else the API server's default range)")
}

// splitList returns the entries of a comma-separated list, without the
// spaces around them and without empty ones.
func splitList(list string) []string {
	var entries []string
	for entry := range strings.SplitSeq(list, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

// cloudInitializer initializes the provider. It refuses to start with a
// --cluster-name that can't be a tag value: the load balancer part tags
// everything it creates with it, and finds it by it.
func cloudInitializer(c *config.CompletedConfig, s *settings) cloudprovider.Interface {
	shared := c.ComponentConfig.KubeCloudShared.CloudProvider
	if shared.Name != provider.ProviderName {
		klog.Fatalf("--cloud-provider must be %s, got %q", provider.ProviderName, shared.Name)
	}
	s.clusterName = c.ComponentConfig.KubeCloudShared.ClusterName
	if err := provider.ValidClusterName(s.clusterName); err != nil {
		klog.Fatalf("%v", err)
	}
	cloud, err := cloudprovider.InitCloudProvider(shared.Name, shared.CloudConfigFile)
	if err != nil {
		klog.Fatalf("initializing the cloud provider: %v", err)
	}
	if cloud == nil {
		klog.Fatalf("the cloud provider %s is not registered", shared.Name)
	}
	return cloud
}

// newProvider returns the provider. It takes no cloud config: every
// setting is a flag, and --credentials names where the credential comes from.
func newProvider(ctx context.Context, s *settings, cloudConfig io.Reader) (cloudprovider.Interface, error) {
	if err := refuseCloudConfig(cloudConfig); err != nil {
		return nil, err
	}
	credentials, err := credentialsFor(s)
	if err != nil {
		return nil, err
	}
	project := s.project
	if project == "" {
		// Only the instance's own credentials say there is an instance,
		// and so a metadata service to ask.
		if s.credentials != credentialsMetadata {
			return nil, fmt.Errorf("--project is required with --credentials=%s: there is no instance to take it from", s.credentials)
		}
		meta := metadata.Client{Endpoint: os.Getenv("ORIGINCLOUD_METADATA_ENDPOINT")}
		if project, err = projectOfInstance(ctx, meta); err != nil {
			return nil, fmt.Errorf("finding the project (set --project to name it): %w", err)
		}
	}
	client, err := newClient(ctx, s.region, credentials)
	if err != nil {
		return nil, err
	}
	p, err := provider.New(provider.Config{Cloud: cloud.New(client), Project: project, ClusterName: s.clusterName, NodeSecurityGroups: splitList(s.nodeGroups), NodePortRange: s.nodePorts})
	if err != nil {
		return nil, err
	}
	klog.InfoS("Origin Cloud provider ready", "version", version, "project", project, "region", s.region, "cluster", s.clusterName, "credentials", s.credentials)
	return p, nil
}

// refuseCloudConfig fails when --cloud-config names a file that holds
// anything: the provider has no config file, so that no credential can
// reach it through one.
func refuseCloudConfig(cloudConfig io.Reader) error {
	if cloudConfig == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(cloudConfig, 1<<20))
	if err != nil {
		return fmt.Errorf("reading --cloud-config: %w", err)
	}
	if strings.TrimSpace(string(data)) != "" {
		return errors.New("the origincloud provider takes no --cloud-config: its settings are flags, and --credentials names where its credential comes from")
	}
	return nil
}

// projectOfInstance returns the project of the instance the cloud
// controller manager runs on.
func projectOfInstance(ctx context.Context, meta metadata.Client) (string, error) {
	inst, err := meta.Instance(ctx)
	if err != nil {
		return "", err
	}
	return provider.ProjectOfFullName(inst.Name)
}

// newClient returns an API client that authenticates with credentials, from
// credentialsFor, and nothing else: no static key, token or file of the SDK's
// is read, whatever the environment holds, and no service account is
// impersonated. extra is for tests.
func newClient(ctx context.Context, region string, credentials core.Credentials, extra ...core.Option) (*core.Client, error) {
	opts := []core.Option{
		core.WithCredentials(credentials),
		core.WithImpersonateServiceAccount(""),
		core.WithUserAgent("origincloud-cloud-controller-manager/" + version),
		core.WithRegion(region),
		core.WithHTTPClient(&http.Client{Transport: cloud.CountCalls(http.DefaultTransport)}),
	}
	return core.NewClient(ctx, append(opts, extra...)...)
}
