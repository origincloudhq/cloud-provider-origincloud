package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	"go.origincloud.eu/sdk/core"
	"google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"
)

// Handler serves the fake's API over HTTP, so that the SDK can call it: what
// a test needs to see the requests behind the provider's calls. A list
// answers pageSize resources a page, all of them when 0, and every page is
// counted in Calls. A change answers an operation that isn't done yet, which
// one poll then finishes.
func (c *Cloud) Handler(pageSize int) http.Handler {
	return &handler{cloud: c, pageSize: pageSize, operations: map[string]reflect.Value{}}
}

type handler struct {
	cloud    *Cloud
	pageSize int

	mu         sync.Mutex
	operations map[string]reflect.Value
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer, err := h.serve(r)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		writeError(w, err)
		return
	}
	body, err := protojson.Marshal(answer)
	if err != nil {
		writeError(w, err)
		return
	}
	_, _ = w.Write(body)
}

func (h *handler) serve(r *http.Request) (proto.Message, error) {
	route, ok := cloud.RouteOf(r.Method, r.Host, r.URL.EscapedPath())
	if !ok {
		return nil, APIError("NOT_FOUND", "no method answers %s %s%s", r.Method, r.Host, r.URL.Path)
	}
	name := string(route.Method.Name())
	if name == "WaitOperation" {
		return h.wait(r, route.PathFields["name"])
	}
	req, err := decodeRequest(r, route)
	if err != nil {
		return nil, APIError("BAD_REQUEST", "%v", err)
	}
	method, ok := h.method(name)
	if !ok {
		return nil, fmt.Errorf("the fake has no %s", name)
	}
	out := method.Call([]reflect.Value{reflect.ValueOf(r.Context()), reflect.ValueOf(req)})
	if len(out) == 1 {
		return h.page(route, req, out[0])
	}
	if err, _ := out[1].Interface().(error); err != nil {
		return nil, err
	}
	if route.Method.Output().FullName() != "google.longrunning.Operation" {
		return out[0].Interface().(proto.Message), nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	operation := fmt.Sprintf("projects/p/zones/eu-central1-az1/operations/op-%d", len(h.operations)+1)
	h.operations[operation] = out[0]
	return &longrunningpb.Operation{Name: operation}, nil
}

// method is the fake's method for an RPC: its namesake, and for a List the
// All that lists every page.
func (h *handler) method(rpc string) (reflect.Value, bool) {
	apis := reflect.ValueOf(h.cloud.Cloud())
	names := []string{rpc}
	if rest, ok := strings.CutPrefix(rpc, "List"); ok {
		names = append(names, "All"+rest)
	}
	for _, name := range names {
		for i := range apis.NumField() {
			if m := apis.Field(i).Elem().MethodByName(name); m.IsValid() {
				return m, true
			}
		}
	}
	return reflect.Value{}, false
}

// page answers one page of all, an iter.Seq2 of resources and errors.
func (h *handler) page(route cloud.Route, req proto.Message, all reflect.Value) (proto.Message, error) {
	var found []proto.Message
	var failed error
	all.Call([]reflect.Value{reflect.MakeFunc(all.Type().In(0), func(args []reflect.Value) []reflect.Value {
		if err, _ := args[1].Interface().(error); err != nil {
			failed = err
			return []reflect.Value{reflect.ValueOf(false)}
		}
		found = append(found, args[0].Interface().(proto.Message))
		return []reflect.Value{reflect.ValueOf(true)}
	})})
	if failed != nil {
		return nil, failed
	}
	answer, err := newMessage(route.Method.Output())
	if err != nil {
		return nil, err
	}
	m := answer.ProtoReflect()
	token := req.ProtoReflect().Descriptor().Fields().ByName("page_token")
	var first int
	if token != nil {
		first, _ = strconv.Atoi(req.ProtoReflect().Get(token).String())
	}
	found = found[min(first, len(found)):]
	if h.pageSize > 0 && len(found) > h.pageSize {
		found = found[:h.pageSize]
		m.Set(m.Descriptor().Fields().ByName("next_page_token"), protoreflect.ValueOfString(strconv.Itoa(first+h.pageSize)))
	}
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		if f := fields.Get(i); f.IsList() && f.Message() != nil {
			list := m.Mutable(f).List()
			for _, resource := range found {
				list.Append(protoreflect.ValueOfMessage(resource.ProtoReflect()))
			}
			break
		}
	}
	return answer, nil
}

// wait finishes the operation of name.
func (h *handler) wait(r *http.Request, name string) (proto.Message, error) {
	h.mu.Lock()
	op, ok := h.operations[name]
	h.mu.Unlock()
	if !ok {
		return nil, APIError("NOT_FOUND", "operation %s not found", name)
	}
	out := op.MethodByName("Wait").Call([]reflect.Value{reflect.ValueOf(r.Context())})
	done := &longrunningpb.Operation{Name: name, Done: true}
	if err, _ := out[1].Interface().(error); err != nil {
		reason := core.ReasonOf(err)
		detail, detailErr := anypb.New(&errdetails.ErrorInfo{Reason: reason})
		if detailErr != nil {
			return nil, detailErr
		}
		done.Result = &longrunningpb.Operation_Error{Error: &status.Status{
			Code: int32(code.Code_UNKNOWN), Message: err.Error(), Details: []*anypb.Any{detail},
		}}
		return done, nil
	}
	response, err := anypb.New(out[0].Interface().(proto.Message))
	if err != nil {
		return nil, err
	}
	done.Result = &longrunningpb.Operation_Response{Response: response}
	return done, nil
}

func newMessage(d protoreflect.MessageDescriptor) (proto.Message, error) {
	t, err := protoregistry.GlobalTypes.FindMessageByName(d.FullName())
	if err != nil {
		return nil, err
	}
	return t.New().Interface(), nil
}

// decodeRequest decodes the RPC's request from its body, query and path.
func decodeRequest(r *http.Request, route cloud.Route) (proto.Message, error) {
	req, err := newMessage(route.Method.Input())
	if err != nil {
		return nil, err
	}
	m := req.ProtoReflect()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	// The query's parameters are JSON paths, and its values JSON strings.
	query := map[string]any{}
	for key, values := range r.URL.Query() {
		at := query
		path := strings.Split(key, ".")
		for _, part := range path[:len(path)-1] {
			next, ok := at[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				at[part] = next
			}
			at = next
		}
		at[path[len(path)-1]] = values[0]
	}
	encoded, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	if err := protojson.Unmarshal(encoded, req); err != nil {
		return nil, err
	}
	switch route.Body {
	case "":
	case "*":
		if err := protojson.Unmarshal(body, req); err != nil {
			return nil, err
		}
	default:
		field := m.Descriptor().Fields().ByName(protoreflect.Name(route.Body))
		if err := protojson.Unmarshal(body, m.Mutable(field).Message().Interface()); err != nil {
			return nil, err
		}
	}
	for path, value := range route.PathFields {
		if value, err = url.PathUnescape(value); err != nil {
			return nil, err
		}
		at := m
		parts := strings.Split(path, ".")
		for _, part := range parts[:len(parts)-1] {
			at = at.Mutable(at.Descriptor().Fields().ByName(protoreflect.Name(part))).Message()
		}
		at.Set(at.Descriptor().Fields().ByName(protoreflect.Name(parts[len(parts)-1])), protoreflect.ValueOfString(value))
	}
	return req, nil
}

// writeError answers err as the API answers a refused call.
func writeError(w http.ResponseWriter, err error) {
	reason := core.ReasonOf(err)
	if reason == "" {
		reason = "INTERNAL"
	}
	httpStatus := http.StatusBadRequest
	if reason == "NOT_FOUND" {
		httpStatus = http.StatusNotFound
	}
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": httpStatus, "status": reason, "message": err.Error(),
		"details": []any{map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": reason}},
	}})
}
