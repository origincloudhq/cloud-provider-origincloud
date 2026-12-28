package provider

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
)

// The tags the load balancer part sets. Everything it creates carries
// TagCluster and TagServiceUID, and it finds what it created by them,
// never by name.
const (
	// TagCluster is the cluster's name, `--cluster-name`. On an instance,
	// it says the instance is one of the cluster's nodes: whatever
	// provisions the nodes sets it, and the provider only reads it.
	TagCluster = "ccm.origincloud.eu/cluster"
	// TagServiceUID is the UID of the Service the resource is for.
	TagServiceUID = "ccm.origincloud.eu/service-uid"
	// TagServicePort is, on a target group and a listener, the Service
	// port it serves: its protocol and port, such as `TCP-443`.
	TagServicePort = "ccm.origincloud.eu/service-port"
	// TagLBMember is on the instance of every node the cluster's load
	// balancers forward to, with the cluster's name as its value. Every
	// target group selects its targets by it.
	TagLBMember = "ccm.origincloud.eu/lb-member"
	// tagName is the name the console shows.
	tagName = "origin:name"
)

// The annotations the load balancer part reads and sets on a Service.
const (
	// AnnotationInternal, "true", makes the load balancer INTERNAL instead
	// of INTERNET_FACING.
	AnnotationInternal = "load-balancer.origincloud.eu/internal"
	// AnnotationSubnets names the zonal parts' subnets, as a
	// comma-separated list of full names, at most one per zone.
	AnnotationSubnets = "load-balancer.origincloud.eu/subnets"
	// AnnotationFloatingIPs names existing floating IPs for an
	// internet-facing load balancer's zonal parts, as a comma-separated
	// list of full names, one per zone.
	AnnotationFloatingIPs = "load-balancer.origincloud.eu/floating-ips"
	// AnnotationDNSName is set by the provider to the load balancer's DNS
	// name.
	AnnotationDNSName = "load-balancer.origincloud.eu/dns-name"
	// annotationSourceRanges is Kubernetes' older spelling of
	// spec.loadBalancerSourceRanges.
	annotationSourceRanges = "service.beta.kubernetes.io/load-balancer-source-ranges"
)

// The Warning events the load balancer part records on a Service.
const (
	// EventZoneWithoutPart: a node is in a zone where the load balancer
	// has no zonal part, so it gets no traffic from there.
	EventZoneWithoutPart = "ZoneWithoutLoadBalancerPart"
	// EventImmutable: the Service asks for a scheme, subnets or floating
	// IPs other than the load balancer's, which never change.
	EventImmutable = "LoadBalancerImmutable"
)

// kubeProxyHealthPort is kube-proxy's health endpoint, `/healthz`, which
// answers whether kube-proxy on the node is serving.
const kubeProxyHealthPort = 10256

// maxNameTag is the most characters `origin:name` takes.
const maxNameTag = 128

const (
	networkHost = "//network.origincloudapis.eu/"
)

// ValidClusterName checks that name, `--cluster-name`, can be a tag
// value: not empty, at most 256 characters, no control characters and no
// leading or trailing spaces.
func ValidClusterName(name string) error {
	switch {
	case name == "":
		return errors.New("--cluster-name must not be empty: it tags what the cloud controller manager creates")
	case utf8.RuneCountInString(name) > 256:
		return fmt.Errorf("--cluster-name %q is longer than a tag value, 256 characters", name)
	case strings.TrimSpace(name) != name:
		return fmt.Errorf("--cluster-name %q starts or ends with a space, which a tag value can't", name)
	case strings.ContainsFunc(name, unicode.IsControl):
		return fmt.Errorf("--cluster-name %q holds a control character, which a tag value can't", name)
	}
	return nil
}

// refusedError is a Service the load balancer part doesn't serve.
type refusedError struct{ reason string }

func (e *refusedError) Error() string {
	return "the Service gets no load balancer: " + e.reason
}

// lbSpec is what a Service asks of its load balancer.
type lbSpec struct {
	cluster string
	uid     string
	// display is `<cluster>/<namespace>/<name>`.
	display string
	scheme  networkv1beta1.NetworkLoadBalancer_Scheme
	// subnets are the subnets the Service names, by full name, sorted;
	// nil when it names none.
	subnets []string
	// floatingIPs are the floating IPs the Service names, by full name and
	// by zone; nil when it names none.
	floatingIPs map[string]string
	ports       []portSpec
	// sources are the source ranges the node rules admit, sorted; nil when the
	// Service names none or the provider keeps no rules.
	sources []string
}

// portSpec is one Service port: a listener and its target group.
type portSpec struct {
	// key is its protocol and port, such as `TCP-443`, its TagServicePort.
	key string
	// label is the port's name, or its number when it has none.
	label    string
	udp      bool
	port     int32
	nodePort int32
	health   *networkv1beta1.HealthCheck
}

// tags returns the tags of a resource for the Service.
func (s *lbSpec) tags(name string) map[string]string {
	return map[string]string{TagCluster: s.cluster, TagServiceUID: s.uid, tagName: truncate(name, maxNameTag)}
}

// owns reports whether tags are those of a resource for the Service.
func (s *lbSpec) owns(tags map[string]string) bool {
	return owned(tags, s.cluster, s.uid)
}

func owned(tags map[string]string, cluster, uid string) bool {
	return tags[TagCluster] == cluster && tags[TagServiceUID] == uid
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func (p portSpec) listenerProtocol() networkv1beta1.Listener_Protocol {
	if p.udp {
		return networkv1beta1.Listener_UDP
	}
	return networkv1beta1.Listener_TCP
}

func (p portSpec) targetGroupProtocol() networkv1beta1.TargetGroup_Protocol {
	if p.udp {
		return networkv1beta1.TargetGroup_UDP
	}
	return networkv1beta1.TargetGroup_TCP
}

// parseService reads what svc asks of its load balancer. A Service the
// provider doesn't serve is a *refusedError. openPorts is the range of
// NodePorts the node rules may open, nil when the provider keeps none: only
// with node rules are source ranges served, and only then must every NodePort
// be in the range.
func parseService(cluster string, svc *v1.Service, openPorts *nodePortRange) (*lbSpec, error) {
	if openPorts == nil && (len(svc.Spec.LoadBalancerSourceRanges) > 0 || strings.TrimSpace(svc.Annotations[annotationSourceRanges]) != "") {
		return nil, &refusedError{"loadBalancerSourceRanges are not supported without --node-security-groups, and the load balancer would admit every client"}
	}
	if svc.Spec.LoadBalancerIP != "" {
		return nil, &refusedError{"spec.loadBalancerIP is not supported; name existing floating IPs with the annotation " + AnnotationFloatingIPs + " instead"}
	}
	spec := &lbSpec{
		cluster: cluster,
		uid:     string(svc.UID),
		display: cluster + "/" + svc.Namespace + "/" + svc.Name,
		scheme:  networkv1beta1.NetworkLoadBalancer_INTERNET_FACING,
	}
	if svc.UID == "" {
		return nil, fmt.Errorf("the Service %s/%s has no UID", svc.Namespace, svc.Name)
	}
	if openPorts != nil {
		sources, err := sourceRanges(svc)
		if err != nil {
			return nil, err
		}
		spec.sources = sources
	}
	if v, ok := svc.Annotations[AnnotationInternal]; ok {
		internal, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %q is not true or false", AnnotationInternal, v)
		}
		if internal {
			spec.scheme = networkv1beta1.NetworkLoadBalancer_INTERNAL
		}
	}
	if v, ok := svc.Annotations[AnnotationSubnets]; ok {
		subnets, err := parseZonalNames(AnnotationSubnets, v, "subnets")
		if err != nil {
			return nil, err
		}
		spec.subnets = slices.Sorted(maps.Values(subnets))
	}
	if v, ok := svc.Annotations[AnnotationFloatingIPs]; ok {
		if spec.scheme == networkv1beta1.NetworkLoadBalancer_INTERNAL {
			return nil, fmt.Errorf("annotation %s: an internal load balancer takes no floating IPs", AnnotationFloatingIPs)
		}
		fips, err := parseZonalNames(AnnotationFloatingIPs, v, "floatingIps")
		if err != nil {
			return nil, err
		}
		spec.floatingIPs = fips
	}
	local := svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal
	if local && svc.Spec.HealthCheckNodePort == 0 {
		return nil, errors.New("externalTrafficPolicy is Local, but the Service has no healthCheckNodePort yet")
	}
	for _, sp := range svc.Spec.Ports {
		p := portSpec{port: sp.Port, nodePort: sp.NodePort, label: sp.Name}
		if p.label == "" {
			p.label = strconv.Itoa(int(sp.Port))
		}
		switch sp.Protocol {
		case v1.ProtocolTCP, "":
		case v1.ProtocolUDP:
			p.udp = true
		default:
			return nil, &refusedError{fmt.Sprintf("port %s is %s; a network load balancer forwards TCP and UDP", p.label, sp.Protocol)}
		}
		if sp.NodePort == 0 {
			return nil, &refusedError{fmt.Sprintf("port %s has no NodePort; the load balancer forwards to NodePorts, so leave allocateLoadBalancerNodePorts on", p.label)}
		}
		if openPorts != nil && !openPorts.contains(sp.NodePort) {
			return nil, &refusedError{fmt.Sprintf("port %s has NodePort %d, outside --node-port-range %s, the NodePorts the node security groups may be opened on", p.label, sp.NodePort, openPorts)}
		}
		p.key = p.listenerProtocol().String() + "-" + strconv.Itoa(int(sp.Port))
		switch {
		case local:
			p.health = &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_HTTP, Port: svc.Spec.HealthCheckNodePort, Path: "/healthz"}
		case p.udp:
			p.health = &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_HTTP, Port: kubeProxyHealthPort, Path: "/healthz"}
		default:
			p.health = &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_TCP, Port: sp.NodePort}
		}
		spec.ports = append(spec.ports, p)
	}
	if len(spec.ports) == 0 {
		return nil, &refusedError{"it has no ports"}
	}
	return spec, nil
}

// parseZonalNames parses an annotation's comma-separated full names of
// zonal network resources of kind, such as
// `//network.origincloudapis.eu/projects/{project}/zones/{zone}/subnets/{subnet}`,
// at most one per zone, by zone.
func parseZonalNames(annotation, value, kind string) (map[string]string, error) {
	byZone := map[string]string{}
	for item := range strings.SplitSeq(value, ",") {
		name := strings.TrimSpace(item)
		if name == "" {
			continue
		}
		zone, err := zoneOfFullName(name, kind)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", annotation, err)
		}
		if other, ok := byZone[zone]; ok {
			return nil, fmt.Errorf("annotation %s: %s and %s are both in zone %s; name at most one per zone", annotation, other, name, zone)
		}
		byZone[zone] = name
	}
	if len(byZone) == 0 {
		return nil, fmt.Errorf("annotation %s names nothing", annotation)
	}
	return byZone, nil
}

// zoneOfFullName returns the zone of a zonal network resource of kind by
// its full name, `//network.origincloudapis.eu/projects/{project}/zones/{zone}/{kind}/{id}`.
func zoneOfFullName(name, kind string) (string, error) {
	relative, ok := strings.CutPrefix(name, networkHost)
	parts := strings.Split(relative, "/")
	if !ok || len(parts) != 6 || parts[0] != "projects" || parts[2] != "zones" || parts[4] != kind ||
		!validID(parts[1]) || !validID(parts[3]) || !validID(parts[5]) {
		return "", fmt.Errorf("%q is not %sprojects/{project}/zones/{zone}/%s/{id}", name, networkHost, kind)
	}
	return parts[3], nil
}

// zoneOf returns the zone of a zonal resource by its relative or full
// name, or "".
func zoneOf(name string) string {
	parts := strings.Split(relativeName(name), "/")
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "zones" {
			return parts[i+1]
		}
	}
	return ""
}

// relativeName returns a full name's relative part, and a relative name as
// it is.
func relativeName(name string) string {
	if rest, ok := strings.CutPrefix(name, "//"); ok {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			return rest[i+1:]
		}
	}
	return name
}

// requestNamespace is the namespace of the request ids the provider
// derives, a UUID of its own.
var requestNamespace = uuid.MustParse("6f1d7c2e-5a0b-4c8e-9b7a-3e2f1d0c9b8a")

// requestID derives a create's request id from the Service's UID, the
// role of the resource for it (such as `target-group/TCP-443`), and the
// request itself: a retry of the same create sends the same id, so the API
// answers the first one's result instead of creating a second resource,
// and a create that differs gets an id of its own rather than CONFLICT.
// after is "" or the name of a resource an earlier create with these
// parts made, which is gone since: the API keeps answering it for a day.
func requestID(uid, role string, req proto.Message, after string) string {
	m := proto.Clone(req)
	if f := m.ProtoReflect().Descriptor().Fields().ByName("request_id"); f != nil {
		m.ProtoReflect().Clear(f)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		// Marshaling a request the provider built doesn't fail.
		panic(err)
	}
	data := slices.Concat([]byte(uid), []byte{0}, []byte(role), []byte{0}, b, []byte{0}, []byte(after))
	return uuid.NewSHA1(requestNamespace, data).String()
}
