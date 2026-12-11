package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.origincloud.eu/sdk/core"
)

func TestAPIErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		reason, status string
		want           error
	}{
		{"NOT_FOUND", "NOT_FOUND", ErrNotFound},
		{"UNAUTHORIZED", "UNAUTHENTICATED", ErrUnauthenticated},
		{"FORBIDDEN", "PERMISSION_DENIED", ErrPermissionDenied},
		{"SERVICE_UNAVAILABLE", "UNAVAILABLE", ErrUnavailable},
		// A reason the provider doesn't know falls back on the status.
		{"SOMETHING_NEW", "UNAVAILABLE", ErrUnavailable},
		{"", "NOT_FOUND", ErrNotFound},
		{"", "PERMISSION_DENIED", ErrPermissionDenied},
		{"", "UNAUTHENTICATED", ErrUnauthenticated},
	} {
		apiErr := &core.Error{Reason: tc.reason, Status: tc.status, Message: "m"}
		err := apiError(apiErr, "doing it")
		if !errors.Is(err, tc.want) {
			t.Errorf("%s/%s: %v is not %v", tc.reason, tc.status, err, tc.want)
		}
		var got *core.Error
		if !errors.As(err, &got) || got != apiErr {
			t.Errorf("%s/%s: %v doesn't wrap the API's error", tc.reason, tc.status, err)
		}
		if !strings.HasPrefix(err.Error(), "doing it: ") {
			t.Errorf("%s/%s: message %q doesn't say what the provider did", tc.reason, tc.status, err)
		}
	}
}

func TestAPIErrorOtherErrorsAreNoKind(t *testing.T) {
	for _, err := range []error{
		&core.Error{Reason: "CONFLICT", Status: "FAILED_PRECONDITION"},
		&core.Error{Reason: "BAD_REQUEST", Status: "INVALID_ARGUMENT"},
		&core.Error{HTTPStatus: 500},
		context.DeadlineExceeded,
		context.Canceled,
		fmt.Errorf("dial: %w", errors.New("connection refused")),
		core.ErrNoCredentials,
	} {
		got := apiError(err, "doing it")
		for _, kind := range []error{ErrNotFound, ErrUnauthenticated, ErrPermissionDenied, ErrUnavailable} {
			if errors.Is(got, kind) {
				t.Errorf("%v is %v", got, kind)
			}
		}
		if !errors.Is(got, err) {
			t.Errorf("%v doesn't wrap %v", got, err)
		}
	}
	if apiError(nil, "doing it") != nil {
		t.Error("apiError(nil) is not nil")
	}
}

func TestAPIErrorMessagesSayWhatToDo(t *testing.T) {
	err := apiError(&core.Error{Reason: "FORBIDDEN"}, "listing")
	if !strings.Contains(err.Error(), "roles/compute.cloud-controller") {
		t.Errorf("FORBIDDEN doesn't name the role: %v", err)
	}
	err = apiError(&core.Error{Reason: "UNAUTHORIZED"}, "listing")
	if !strings.Contains(err.Error(), "service account") {
		t.Errorf("UNAUTHORIZED doesn't name the service account: %v", err)
	}
}
