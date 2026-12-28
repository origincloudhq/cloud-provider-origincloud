package fake

import (
	"context"
	"fmt"
	"hash/fnv"
	"iter"
	"slices"
	"strings"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// PutSecurityGroup adds an empty security group,
// `projects/{project}/regions/{region}/securityGroups/{security_group}`.
func (c *Cloud) PutSecurityGroup(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.groups[name] = true
}

// PutSecurityGroupRule stores r as it is, named as the API names it under
// group.
func (c *Cloud) PutSecurityGroupRule(group string, r *networkv1beta1.SecurityGroupRule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r = proto.Clone(r).(*networkv1beta1.SecurityGroupRule)
	r.Name = ruleName(group, r)
	c.rules[r.Name] = r
}

// SecurityGroupRules returns the rules of group, by name.
func (c *Cloud) SecurityGroupRules(group string) []*networkv1beta1.SecurityGroupRule {
	var rules []*networkv1beta1.SecurityGroupRule
	for _, r := range values(c, c.rules) {
		if strings.HasPrefix(r.GetName(), group+"/rules/") {
			rules = append(rules, r)
		}
	}
	return rules
}

// ruleName names a rule as the API does: its id comes from what it says.
func ruleName(group string, r *networkv1beta1.SecurityGroupRule) string {
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, r.GetDirection(), r.GetProtocol(), r.GetFirstPort(), r.GetLastPort(), r.GetCidrBlock(), r.GetDescription())
	return fmt.Sprintf("%s/rules/sgr-%x", group, h.Sum64())
}

type securityGroupRules struct{ c *Cloud }

func (s securityGroupRules) AllSecurityGroupRules(_ context.Context, req *networkv1beta1.ListSecurityGroupRulesRequest) iter.Seq2[*networkv1beta1.SecurityGroupRule, error] {
	return func(yield func(*networkv1beta1.SecurityGroupRule, error) bool) {
		group := relative(req.GetParent())
		s.c.mu.Lock()
		err := s.c.call("ListSecurityGroupRules")
		if err == nil && !s.c.groups[group] {
			err = APIError("NOT_FOUND", "security group %s not found", group)
		}
		var found []*networkv1beta1.SecurityGroupRule
		if err == nil {
			for name, r := range s.c.rules {
				if strings.HasPrefix(name, group+"/rules/") && !s.c.hidden(name) {
					found = append(found, proto.Clone(r).(*networkv1beta1.SecurityGroupRule))
				}
			}
		}
		s.c.mu.Unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		slices.SortFunc(found, func(a, b *networkv1beta1.SecurityGroupRule) int { return strings.Compare(a.GetName(), b.GetName()) })
		for _, r := range found {
			if !yield(r, nil) {
				return
			}
		}
	}
}

func (s securityGroupRules) CreateSecurityGroupRule(_ context.Context, req *networkv1beta1.CreateSecurityGroupRuleRequest) (cloud.Operation[*networkv1beta1.SecurityGroupRule], error) {
	group := relative(req.GetParent())
	want := proto.Clone(req.GetSecurityGroupRule()).(*networkv1beta1.SecurityGroupRule)
	want.Name = ruleName(group, want)
	return start(s.c, "CreateSecurityGroupRule", req, req.GetRequestId(), func() error {
		if !s.c.groups[group] {
			return APIError("NOT_FOUND", "security group %s not found", group)
		}
		if _, ok := s.c.rules[want.Name]; ok {
			return APIError("FAILED_PRECONDITION", "the group has the rule already")
		}
		return nil
	}, func() (*networkv1beta1.SecurityGroupRule, error) {
		s.c.rules[want.Name] = want
		return proto.Clone(want).(*networkv1beta1.SecurityGroupRule), nil
	})
}

func (s securityGroupRules) DeleteSecurityGroupRule(_ context.Context, req *networkv1beta1.DeleteSecurityGroupRuleRequest) (cloud.Operation[*emptypb.Empty], error) {
	name := relative(req.GetName())
	return start(s.c, "DeleteSecurityGroupRule", req, req.GetRequestId(), func() error {
		if _, ok := s.c.rules[name]; !ok {
			return APIError("NOT_FOUND", "rule %s not found", name)
		}
		return nil
	}, func() (*emptypb.Empty, error) {
		delete(s.c.rules, name)
		return &emptypb.Empty{}, nil
	})
}
