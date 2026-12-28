package provider

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// The node rules are the ingress rules the provider keeps in the security
// groups of Config.NodeSecurityGroups: for every Service of type
// LoadBalancer, one per group, port and source range, admitting the range on
// the port's NodePort. A rule takes no tags and never changes, so the
// provider knows its own by their description alone, and replaces one by
// creating the new rule and deleting the old one. The description names the
// cluster by the UID of its kube-system namespace, so that clusters of one
// name don't take each other's rules for their own.
//
// Health checks need no rule: they come from 169.254.169.254, on the
// target's own host, which security groups don't filter.

// anyIPv4 is the source of an internet-facing load balancer's Service without
// source ranges.
const anyIPv4 = "0.0.0.0/0"

// DefaultNodePortRange is the API server's default range of NodePorts.
const DefaultNodePortRange = "30000-32767"

const (
	// maxDescription is the most characters a rule's description takes.
	maxDescription = 255
	// uidLength is the length of a Kubernetes UID.
	uidLength = 36
	// digestLength is how much of a Service's digest stands for the part of
	// its name that doesn't fit a description.
	digestLength = 32
	// longestPort is the longest port that ends a description.
	longestPort = ` port="TCP-65535"`
)

// rulePort matches what follows nodeRuleOwner in a rule's description.
var rulePort = regexp.MustCompile(`^"(TCP|UDP)-[0-9]+"$`)

// nodeRuleHead is what a description says of the cluster. The values are
// quoted, so that no cluster name can read as another's.
func nodeRuleHead(clusterUID, cluster string) string {
	return fmt.Sprintf("ccm.origincloud.eu cluster=%q uid=%q service=", cluster, clusterUID)
}

// serviceRoom is how many bytes a description has, beside head, for the
// Service's name between its quotes.
func serviceRoom(head string) int {
	return maxDescription - len(head) - len(longestPort) - len(`""`)
}

// validRuleClusterName checks that cluster leaves a rule's description room
// to tell Services apart.
func validRuleClusterName(cluster string) error {
	if serviceRoom(nodeRuleHead(strings.Repeat("0", uidLength), cluster)) < len("~")+digestLength {
		return fmt.Errorf("--cluster-name %q is too long for the description of a node security group rule; with --node-security-groups, use at most 120 characters", cluster)
	}
	return nil
}

// nodeRuleOwner starts the description of every node rule of a Service. A
// `<namespace>/<name>` that doesn't fit is cut short and ends in `~` and a
// digest of the whole, which no Service's own name does.
func nodeRuleOwner(clusterUID, cluster string, svc *v1.Service) string {
	head := nodeRuleHead(clusterUID, cluster)
	name := svc.Namespace + "/" + svc.Name
	if room := serviceRoom(head); len(name) > room {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))[:digestLength]
		name = name[:max(room-len("~")-digestLength, 0)] + "~" + digest
	}
	return head + strconv.Quote(name) + " port="
}

// ownsNodeRule reports whether r is a node rule that owner, from
// nodeRuleOwner, describes.
func ownsNodeRule(r *networkv1beta1.SecurityGroupRule, owner string) bool {
	rest, ok := strings.CutPrefix(r.GetDescription(), owner)
	return ok && rulePort.MatchString(rest) && r.GetDirection() == networkv1beta1.SecurityGroupRule_INGRESS
}

// parseNodeSecurityGroups checks the full names of the security groups that
// take node rules, which are the project's, and returns their relative names,
// without repeats.
func parseNodeSecurityGroups(names []string, project string) ([]string, error) {
	var groups []string
	for _, name := range names {
		relative, ok := strings.CutPrefix(name, networkHost)
		parts := strings.Split(relative, "/")
		if !ok || len(parts) != 6 || parts[0] != "projects" || parts[2] != "regions" || parts[4] != "securityGroups" ||
			!validID(parts[1]) || !validID(parts[3]) || !validID(parts[5]) {
			return nil, fmt.Errorf("the node security group %q is not %sprojects/{project}/regions/{region}/securityGroups/{security_group}", name, networkHost)
		}
		if parts[1] != project {
			return nil, fmt.Errorf("the node security group %q is in project %s, not in --project %s", name, parts[1], project)
		}
		if !slices.Contains(groups, relative) {
			groups = append(groups, relative)
		}
	}
	return groups, nil
}

// nodePortRange is the range of NodePorts the provider opens, both ends
// included.
type nodePortRange struct{ first, last int32 }

func (r nodePortRange) contains(port int32) bool { return port >= r.first && port <= r.last }

func (r nodePortRange) String() string { return fmt.Sprintf("%d-%d", r.first, r.last) }

// parseNodePortRange parses `--node-port-range`, `<first>-<last>`.
func parseNodePortRange(value string) (nodePortRange, error) {
	first, last, ok := strings.Cut(value, "-")
	from, errFirst := strconv.ParseUint(first, 10, 16)
	to, errLast := strconv.ParseUint(last, 10, 16)
	if !ok || errFirst != nil || errLast != nil || from == 0 || from > to {
		return nodePortRange{}, fmt.Errorf("--node-port-range %q is not a range of ports, <first>-<last>, such as %s", value, DefaultNodePortRange)
	}
	return nodePortRange{first: int32(from), last: int32(to)}, nil
}

// sourceRanges returns the ranges whose clients svc asks to admit:
// spec.loadBalancerSourceRanges, else the annotation of the same meaning,
// else none.
func sourceRanges(svc *v1.Service) ([]string, error) {
	ranges := svc.Spec.LoadBalancerSourceRanges
	if len(ranges) == 0 {
		if v := strings.TrimSpace(svc.Annotations[annotationSourceRanges]); v != "" {
			ranges = strings.Split(v, ",")
		}
	}
	var sources []string
	for _, r := range ranges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(r))
		if err != nil || !prefix.Addr().Is4() {
			return nil, &refusedError{fmt.Sprintf("source range %q is not an IPv4 range in CIDR notation", r)}
		}
		sources = append(sources, prefix.Masked().String())
	}
	slices.Sort(sources)
	return slices.Compact(sources), nil
}

// defaultSources returns the range the node rules of a Service without source
// ranges admit: every IPv4 address for an internet-facing load balancer, the
// VPC's range for an internal one. A load balancer's scheme and VPC never
// change, so those of the one there is count, not what the Service asks for
// now; before there is one, its VPC is that of a subnet it is going to have
// a zonal part in.
func (p *Provider) defaultSources(ctx context.Context, clusterName string, spec *lbSpec, nodes []*v1.Node) ([]string, error) {
	lb, err := p.findLoadBalancer(ctx, clusterName, spec.uid)
	if err != nil {
		return nil, err
	}
	scheme, vpcName := spec.scheme, lb.GetVpc()
	if lb != nil {
		scheme = lb.GetScheme()
	}
	if scheme != networkv1beta1.NetworkLoadBalancer_INTERNAL {
		return []string{anyIPv4}, nil
	}
	if lb == nil {
		if vpcName, err = p.vpcToBe(ctx, spec, nodes); err != nil {
			return nil, err
		}
	}
	vpcName = relativeName(vpcName)
	vpc, err := p.cloud.VPCs.GetVpc(ctx, &networkv1beta1.GetVpcRequest{Name: vpcName})
	if err != nil {
		return nil, vpcError(err, "getting VPC "+vpcName)
	}
	prefix, err := netip.ParsePrefix(vpc.GetIpv4CidrBlock())
	if err != nil {
		return nil, fmt.Errorf("VPC %s has no IPv4 range to admit: %w", vpcName, err)
	}
	return []string{prefix.Masked().String()}, nil
}

// vpcToBe returns the VPC the Service's load balancer is going to be in: that
// of the first subnet it names, else of the boot interface of its first
// member.
func (p *Provider) vpcToBe(ctx context.Context, spec *lbSpec, nodes []*v1.Node) (string, error) {
	var subnet string
	if spec.subnets != nil {
		subnet = spec.subnets[0]
	} else {
		members, err := p.members(ctx, nodes)
		if err != nil {
			return "", err
		}
		if len(members) == 0 {
			return "", fmt.Errorf("the Service %s has no node to find its load balancer's VPC by; name the subnets with the annotation %s", spec.display, AnnotationSubnets)
		}
		if subnet, err = p.bootSubnet(ctx, members[0].inst); err != nil {
			return "", err
		}
	}
	name := relativeName(subnet)
	s, err := p.cloud.Subnets.GetSubnet(ctx, &networkv1beta1.GetSubnetRequest{Name: name})
	if err != nil {
		return "", apiError(err, "getting subnet "+name)
	}
	return s.GetVpc(), nil
}

// nodeRule is what tells one node rule of a Service from another.
type nodeRule struct {
	protocol    networkv1beta1.SecurityGroupRule_Protocol
	first, last int32
	source      string
	description string
}

func nodeRuleOf(r *networkv1beta1.SecurityGroupRule) nodeRule {
	return nodeRule{r.GetProtocol(), r.GetFirstPort(), r.GetLastPort(), r.GetCidrBlock(), r.GetDescription()}
}

// wantedNodeRules returns the rules each group holds for the Service.
func wantedNodeRules(spec *lbSpec, sources []string, owner string) []nodeRule {
	var rules []nodeRule
	for _, port := range spec.ports {
		protocol := networkv1beta1.SecurityGroupRule_TCP
		if port.udp {
			protocol = networkv1beta1.SecurityGroupRule_UDP
		}
		for _, source := range sources {
			rules = append(rules, nodeRule{protocol: protocol, first: port.nodePort, source: source, description: owner + fmt.Sprintf("%q", port.key)})
		}
	}
	return rules
}

// ruleOwner returns nodeRuleOwner of the Service in this cluster.
func (p *Provider) ruleOwner(ctx context.Context, clusterName string, svc *v1.Service) (string, error) {
	if p.identity == nil {
		return "", errors.New("the cluster's UID can't be read before Initialize")
	}
	uid, err := p.identity.ClusterUID(ctx)
	if err != nil {
		return "", err
	}
	return nodeRuleOwner(uid, clusterName, svc), nil
}

// syncNodeRules brings the Service's rules in every node security group in
// line with spec; a nil spec asks for none. nodes are the load balancer's,
// which a spec without source ranges may need. It touches no rule it didn't
// make. A group that fails doesn't stop the others.
func (p *Provider) syncNodeRules(ctx context.Context, clusterName string, svc *v1.Service, spec *lbSpec, nodes []*v1.Node) error {
	if len(p.nodeGroups) == 0 {
		return nil
	}
	owner, err := p.ruleOwner(ctx, clusterName, svc)
	if err != nil {
		return err
	}
	var wanted []nodeRule
	if spec != nil {
		sources := spec.sources
		if len(sources) == 0 {
			if sources, err = p.defaultSources(ctx, clusterName, spec, nodes); err != nil {
				return err
			}
		}
		wanted = wantedNodeRules(spec, sources, owner)
	}
	var errs []error
	for _, group := range p.nodeGroups {
		errs = append(errs, p.syncGroupRules(ctx, group, owner, wanted))
	}
	return errors.Join(errs...)
}

// hasNodeRules reports whether any node security group holds a rule of the
// Service.
func (p *Provider) hasNodeRules(ctx context.Context, clusterName string, svc *v1.Service) (bool, error) {
	if len(p.nodeGroups) == 0 {
		return false, nil
	}
	owner, err := p.ruleOwner(ctx, clusterName, svc)
	if err != nil {
		return false, err
	}
	for _, group := range p.nodeGroups {
		for r, err := range p.cloud.SecurityGroupRules.AllSecurityGroupRules(ctx, &networkv1beta1.ListSecurityGroupRulesRequest{Parent: group}) {
			if err != nil {
				err = groupError(err, "listing the rules of security group "+group)
				if errors.Is(err, ErrNotFound) {
					break
				}
				return false, err
			}
			if ownsNodeRule(r, owner) {
				return true, nil
			}
		}
	}
	return false, nil
}

// syncGroupRules creates the wanted rules group lacks, then deletes the
// Service's rules that are not wanted, so that a client both sets admit is
// admitted in between too. While a create fails, such as in a full group, the
// stale rules stay.
func (p *Provider) syncGroupRules(ctx context.Context, group, owner string, wanted []nodeRule) error {
	missing := map[nodeRule]bool{}
	for _, rule := range wanted {
		missing[rule] = true
	}
	var stale []string
	for r, err := range p.cloud.SecurityGroupRules.AllSecurityGroupRules(ctx, &networkv1beta1.ListSecurityGroupRulesRequest{Parent: group}) {
		if err != nil {
			err = groupError(err, "listing the rules of security group "+group)
			// A group that is gone holds no rule to delete.
			if len(wanted) == 0 && errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if !ownsNodeRule(r, owner) {
			continue
		}
		if rule := nodeRuleOf(r); slices.Contains(wanted, rule) {
			delete(missing, rule)
		} else {
			stale = append(stale, r.GetName())
		}
	}

	var errs []error
	for _, rule := range wanted {
		if missing[rule] {
			errs = append(errs, p.createNodeRule(ctx, group, rule))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, name := range stale {
		errs = append(errs, p.deleteNodeRule(ctx, name))
	}
	return errors.Join(errs...)
}

// A rule's name comes from what it says, so a rule made again has the name
// it had before, and a request id derived from the request would have the
// API answer for the earlier one. Each create and delete takes a new one:
// the API refuses a rule the group has already, so a repeat adds nothing.

func (p *Provider) createNodeRule(ctx context.Context, group string, rule nodeRule) error {
	op, err := p.cloud.SecurityGroupRules.CreateSecurityGroupRule(ctx, &networkv1beta1.CreateSecurityGroupRuleRequest{
		Parent: group,
		SecurityGroupRule: &networkv1beta1.SecurityGroupRule{
			Direction:   networkv1beta1.SecurityGroupRule_INGRESS,
			Protocol:    rule.protocol,
			FirstPort:   rule.first,
			LastPort:    rule.last,
			Peer:        &networkv1beta1.SecurityGroupRule_CidrBlock{CidrBlock: rule.source},
			Description: rule.description,
		},
		RequestId: uuid.NewString(),
	})
	var r *networkv1beta1.SecurityGroupRule
	if err == nil {
		r, err = op.Wait(ctx)
	}
	if err != nil {
		return groupError(err, fmt.Sprintf("adding a rule for %s port %d from %s to security group %s", rule.protocol, rule.first, rule.source, group))
	}
	klog.InfoS("Created node security group rule", "rule", r.GetName(), "protocol", rule.protocol, "port", rule.first, "source", rule.source)
	return nil
}

func (p *Provider) deleteNodeRule(ctx context.Context, name string) error {
	op, err := p.cloud.SecurityGroupRules.DeleteSecurityGroupRule(ctx, &networkv1beta1.DeleteSecurityGroupRuleRequest{Name: name, RequestId: uuid.NewString()})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err = groupError(err, "deleting security group rule "+name); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	klog.InfoS("Deleted node security group rule", "rule", name)
	return nil
}

// groupError is apiError for a call on a node security group, which takes
// permissions that roles/compute.cloud-controller doesn't hold.
func groupError(err error, what string) error {
	return withGrant(apiError(err, what), "bind roles/network.security-group-rule-manager on the group's project to the service account the cloud controller manager runs as")
}

// vpcError is apiError for reading a VPC, which roles/compute.cloud-controller
// doesn't allow either.
func vpcError(err error, what string) error {
	return withGrant(apiError(err, what), "grant network.vpc.get on the VPC's project to the service account the cloud controller manager runs as")
}

// withGrant says in err, if it is a denial, what to grant.
func withGrant(err error, grant string) error {
	if e := (*Error)(nil); errors.As(err, &e) && errors.Is(e.Kind, ErrPermissionDenied) {
		e.Grant = grant
	}
	return err
}
