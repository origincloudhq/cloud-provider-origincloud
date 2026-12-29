package cloud

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	_ "go.origincloud.eu/sdk/longrunning/v1beta1" // describes WaitOperation
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Route is the RPC an HTTP request of the SDK's calls.
type Route struct {
	// Service is the API's short code, such as "compute": the first label of
	// its host.
	Service string
	// Method describes the RPC, such as ListInstances.
	Method protoreflect.MethodDescriptor
	// PathFields are the request fields the path carries, by their proto
	// path, such as "parent" or "target_group.name".
	PathFields map[string]string
	// Body is the request field the body holds, "*" for the whole request,
	// and "" for none.
	Body string
}

type binding struct {
	service string // "" answers at every service's host
	method  protoreflect.MethodDescriptor
	verb    string
	path    *regexp.Regexp
	fields  []string
	body    string
}

// bindings are the HTTP bindings of the RPCs the linked SDK packages
// describe, so that they stay complete when the provider calls another one.
var bindings = sync.OnceValue(func() []binding {
	var all []binding
	protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		// origincloud.{service}.{version}; the longrunning operations are
		// served by each service at its own host.
		parts := strings.Split(string(file.Package()), ".")
		if len(parts) != 3 || parts[0] != "origincloud" {
			return true
		}
		service := parts[1]
		if service == "longrunning" {
			service = ""
		}
		for i := range file.Services().Len() {
			methods := file.Services().Get(i).Methods()
			for j := range methods.Len() {
				method := methods.Get(j)
				rule, ok := proto.GetExtension(method.Options(), annotations.E_Http).(*annotations.HttpRule)
				if !ok || rule == nil {
					continue
				}
				for _, r := range append([]*annotations.HttpRule{rule}, rule.GetAdditionalBindings()...) {
					if b, ok := newBinding(r); ok {
						b.service, b.method = service, method
						all = append(all, b)
					}
				}
			}
		}
		return true
	})
	return all
})

// variable is a path template's `{field=pattern}` or `{field}`.
var variable = regexp.MustCompile(`\{([^}=]+)(?:=([^}]*))?\}`)

func newBinding(rule *annotations.HttpRule) (binding, bool) {
	var verb, template string
	switch p := rule.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		verb, template = "GET", p.Get
	case *annotations.HttpRule_Put:
		verb, template = "PUT", p.Put
	case *annotations.HttpRule_Post:
		verb, template = "POST", p.Post
	case *annotations.HttpRule_Delete:
		verb, template = "DELETE", p.Delete
	case *annotations.HttpRule_Patch:
		verb, template = "PATCH", p.Patch
	default:
		return binding{}, false
	}
	// A segment holds no colon: that starts a custom verb, such as ":wait".
	segments := func(pattern string) string {
		return strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `[^/:]+`)
	}
	b := binding{verb: verb, body: rule.GetBody()}
	var expr strings.Builder
	expr.WriteString("^")
	end := 0
	for _, m := range variable.FindAllStringSubmatchIndex(template, -1) {
		pattern := "*"
		if m[4] >= 0 {
			pattern = template[m[4]:m[5]]
		}
		expr.WriteString(segments(template[end:m[0]]))
		expr.WriteString("(" + segments(pattern) + ")")
		b.fields = append(b.fields, template[m[2]:m[3]])
		end = m[1]
	}
	expr.WriteString(segments(template[end:]) + "$")
	b.path = regexp.MustCompile(expr.String())
	return b, true
}

// RouteOf returns the RPC that a request with verb to path at host calls.
func RouteOf(verb, host, path string) (Route, bool) {
	service, _, _ := strings.Cut(host, ".")
	all := bindings()
	// The host must name a service there is.
	if !slices.ContainsFunc(all, func(b binding) bool { return b.service == service }) {
		return Route{}, false
	}
	for _, b := range all {
		if b.verb != verb || b.service != "" && b.service != service {
			continue
		}
		m := b.path.FindStringSubmatch(path)
		if m == nil {
			continue
		}
		fields := make(map[string]string, len(b.fields))
		for i, field := range b.fields {
			fields[field] = m[i+1]
		}
		return Route{Service: service, Method: b.method, PathFields: fields, Body: b.body}, true
	}
	return Route{}, false
}
