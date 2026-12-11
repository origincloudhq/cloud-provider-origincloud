package provider

import (
	"fmt"
	"strings"
)

// providerIDScheme starts every provider ID this provider sets.
const providerIDScheme = ProviderName + "://"

// computeHost starts an instance's full name.
const computeHost = "//compute.origincloudapis.eu/"

// InstanceName names a compute instance by its parts.
type InstanceName struct {
	Project  string
	Zone     string
	Instance string
}

// String returns the instance's relative name,
// `projects/{project}/zones/{zone}/instances/{instance}`.
func (n InstanceName) String() string {
	return "projects/" + n.Project + "/zones/" + n.Zone + "/instances/" + n.Instance
}

// ProviderID returns the node's provider ID: `origincloud://` and the
// instance's relative name.
func (n InstanceName) ProviderID() string { return providerIDScheme + n.String() }

// zoneParent returns the name of the instance's zone as a list's parent,
// `projects/{project}/zones/{zone}`.
func (n InstanceName) zoneParent() string { return "projects/" + n.Project + "/zones/" + n.Zone }

// ParseProviderID parses a provider ID this provider set,
// `origincloud://projects/{project}/zones/{zone}/instances/{instance}`.
// Any other form is an error: nothing is completed from parts.
func ParseProviderID(providerID string) (InstanceName, error) {
	relative, ok := strings.CutPrefix(providerID, providerIDScheme)
	if !ok {
		return InstanceName{}, fmt.Errorf("provider ID %q is not %sprojects/{project}/zones/{zone}/instances/{instance}", providerID, providerIDScheme)
	}
	n, err := parseRelativeName(relative)
	if err != nil {
		return InstanceName{}, fmt.Errorf("provider ID %q: %w", providerID, err)
	}
	return n, nil
}

// parseInstanceName parses an instance's relative name,
// `projects/{project}/zones/{zone}/instances/{instance}`, as the API
// answers it.
func parseInstanceName(name string) (InstanceName, error) {
	n, err := parseRelativeName(name)
	if err != nil {
		return InstanceName{}, fmt.Errorf("instance name %q: %w", name, err)
	}
	return n, nil
}

// parseFullInstanceName parses an instance's full name,
// `//compute.origincloudapis.eu/projects/{project}/zones/{zone}/instances/{instance}`,
// as the metadata service answers it.
func parseFullInstanceName(name string) (InstanceName, error) {
	relative, ok := strings.CutPrefix(name, computeHost)
	if !ok {
		return InstanceName{}, fmt.Errorf("instance name %q is not %sprojects/{project}/zones/{zone}/instances/{instance}", name, computeHost)
	}
	n, err := parseRelativeName(relative)
	if err != nil {
		return InstanceName{}, fmt.Errorf("instance name %q: %w", name, err)
	}
	return n, nil
}

func parseRelativeName(name string) (InstanceName, error) {
	parts := strings.Split(name, "/")
	if len(parts) != 6 || parts[0] != "projects" || parts[2] != "zones" || parts[4] != "instances" {
		return InstanceName{}, fmt.Errorf("not projects/{project}/zones/{zone}/instances/{instance}")
	}
	for _, id := range []string{parts[1], parts[3], parts[5]} {
		if !validID(id) {
			return InstanceName{}, fmt.Errorf("%q is not an id", id)
		}
	}
	return InstanceName{Project: parts[1], Zone: parts[3], Instance: parts[5]}, nil
}

// validID reports whether s can be one segment of a resource name: not
// empty, not a wildcard, and only letters, digits, `-`, `_` and `.`.
func validID(s string) bool {
	if s == "" || s == "-" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// lastSegment returns what a name ends in after its last `/`, or "" when
// that is empty or the name has none.
func lastSegment(name string) string {
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return ""
	}
	return name[i+1:]
}

// ProjectOfFullName returns the project of an instance by its full name,
// `//compute.origincloudapis.eu/projects/{project}/zones/{zone}/instances/{instance}`,
// as the metadata service answers it.
func ProjectOfFullName(name string) (string, error) {
	n, err := parseFullInstanceName(name)
	if err != nil {
		return "", err
	}
	return n.Project, nil
}
