package provider

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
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
// creating the new rule and deleting the old one.
//
// Health checks need no rule: they come from 169.254.169.254, on the
// target's own host, which security groups don't filter.

// anyIPv4 is the source of a Service without source ranges.
const anyIPv4 = "0.0.0.0/0"

// rulePort matches what follows nodeRuleOwner in a rule's description.
var rulePort = regexp.MustCompile(`^"(TCP|UDP)-[0-9]+"$`)

// nodeRuleOwner starts the description of every node rule of a Service.
// The values are quoted, so that no cluster name can read as another's.
func nodeRuleOwner(cluster string, svc *v1.Service) string {
	return fmt.Sprintf("ccm.origincloud.eu cluster=%q service=%q port=", cluster, svc.Namespace+"/"+svc.Name)
}

// ownsNodeRule reports whether r is a node rule that owner, from
// nodeRuleOwner, describes.
func ownsNodeRule(r *networkv1beta1.SecurityGroupRule, owner string) bool {
	rest, ok := strings.CutPrefix(r.GetDescription(), owner)
	return ok && rulePort.MatchString(rest) && r.GetDirection() == networkv1beta1.SecurityGroupRule_INGRESS
}

// parseNodeSecurityGroups checks the full names of the security groups that
// take node rules, and returns their relative names, without repeats.
func parseNodeSecurityGroups(names []string) ([]string, error) {
	var groups []string
	for _, name := range names {
		relative, ok := strings.CutPrefix(name, networkHost)
		parts := strings.Split(relative, "/")
		if !ok || len(parts) != 6 || parts[0] != "projects" || parts[2] != "regions" || parts[4] != "securityGroups" ||
			!validID(parts[1]) || !validID(parts[3]) || !validID(parts[5]) {
			return nil, fmt.Errorf("the node security group %q is not %sprojects/{project}/regions/{region}/securityGroups/{security_group}", name, networkHost)
		}
		if !slices.Contains(groups, relative) {
			groups = append(groups, relative)
		}
	}
	return groups, nil
}

// sourceRanges returns the ranges whose clients svc admits:
// spec.loadBalancerSourceRanges, else the annotation of the same meaning,
// else every IPv4 address.
func sourceRanges(svc *v1.Service) ([]string, error) {
	ranges := svc.Spec.LoadBalancerSourceRanges
	if len(ranges) == 0 {
		if v := strings.TrimSpace(svc.Annotations[annotationSourceRanges]); v != "" {
			ranges = strings.Split(v, ",")
		}
	}
	if len(ranges) == 0 {
		return []string{anyIPv4}, nil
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
func wantedNodeRules(spec *lbSpec, owner string) []nodeRule {
	var rules []nodeRule
	for _, port := range spec.ports {
		protocol := networkv1beta1.SecurityGroupRule_TCP
		if port.udp {
			protocol = networkv1beta1.SecurityGroupRule_UDP
		}
		for _, source := range spec.sources {
			rules = append(rules, nodeRule{protocol: protocol, first: port.nodePort, source: source, description: owner + fmt.Sprintf("%q", port.key)})
		}
	}
	return rules
}

// syncNodeRules brings the Service's rules in every node security group in
// line with spec; a nil spec asks for none. It touches no rule it didn't
// make. A group that fails doesn't stop the others.
func (p *Provider) syncNodeRules(ctx context.Context, clusterName string, svc *v1.Service, spec *lbSpec) error {
	owner := nodeRuleOwner(clusterName, svc)
	var wanted []nodeRule
	if spec != nil {
		wanted = wantedNodeRules(spec, owner)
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
	owner := nodeRuleOwner(clusterName, svc)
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
// admitted in between too. A create that fails, such as in a full group,
// doesn't keep the stale rules.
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
	err = apiError(err, what)
	if e := (*Error)(nil); errors.As(err, &e) && errors.Is(e.Kind, ErrPermissionDenied) {
		e.Grant = "grant network.security_group.get and network.security_group.update on the group's project to the service account the cloud controller manager runs as"
	}
	return err
}
