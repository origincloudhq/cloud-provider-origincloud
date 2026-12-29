package provider

import (
	"context"
	"errors"
	"fmt"

	"go.origincloud.eu/sdk/core"
)

// The kinds of API error the provider tells apart. An error the provider
// returns wraps one of them, and the API's own error beside it, so that
// callers and logs see both. Kubernetes' controllers retry every error;
// what matters is that none of them reads as "the instance is gone".
var (
	// ErrNotFound: the API answered NOT_FOUND. For an instance the
	// provider returns cloudprovider.InstanceNotFound instead.
	ErrNotFound = errors.New("not found")
	// ErrUnauthenticated: the API refused the credentials (UNAUTHORIZED).
	// The instance the cloud controller manager runs on has no service
	// account, or its token could not be had.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrPermissionDenied: the API refused the call (FORBIDDEN). The
	// service account lacks roles/compute.cloud-controller on the project.
	ErrPermissionDenied = errors.New("permission denied")
	// ErrUnavailable: the API is unavailable for now
	// (SERVICE_UNAVAILABLE); a retry may succeed.
	ErrUnavailable = errors.New("unavailable")
)

// apiError wraps err, an error from the API, with what the provider was
// doing and the kind of error it is. The mapping follows the platform's
// error reasons, which the API documents as stable, not the HTTP status:
//
//   - NOT_FOUND: ErrNotFound.
//   - UNAUTHORIZED: ErrUnauthenticated.
//   - FORBIDDEN: ErrPermissionDenied.
//   - SERVICE_UNAVAILABLE: ErrUnavailable.
//   - anything else, and an error that is not the API's (the context
//     ending, a connection that failed): err as it is, with what.
//
// A reason the provider doesn't know falls back on the canonical status
// the API sent along.
func apiError(err error, what string) error {
	if err == nil {
		return nil
	}
	if kind := kindOf(err); kind != nil {
		return &Error{What: what, Kind: kind, Err: err}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// Error is an API error the provider tells apart by its Kind.
type Error struct {
	// What the provider was doing, such as "getting instance ...".
	What string
	// Kind is ErrNotFound, ErrUnauthenticated, ErrPermissionDenied or
	// ErrUnavailable.
	Kind error
	// Err is the API's error.
	Err error
	// Grant says what to grant for ErrPermissionDenied, when
	// roles/compute.cloud-controller isn't it.
	Grant string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s: %v", e.What, e.Err)
	switch {
	case errors.Is(e.Kind, ErrUnauthenticated):
		msg += " (the instance the cloud controller manager runs on needs a service account)"
	case errors.Is(e.Kind, ErrPermissionDenied) && e.Grant != "":
		msg += " (" + e.Grant + ")"
	case errors.Is(e.Kind, ErrPermissionDenied):
		msg += " (bind roles/compute.cloud-controller on the project to the service account the cloud controller manager's instance runs as)"
	}
	return msg
}

// Unwrap returns the kind and the API's error, so that errors.Is finds
// either.
func (e *Error) Unwrap() []error { return []error{e.Kind, e.Err} }

// isConflict reports whether the API refused a change with CONFLICT, such as
// an update whose etag the resource no longer has.
func isConflict(err error) bool {
	var apiErr *core.Error
	return errors.As(err, &apiErr) && apiErr.Reason == "CONFLICT"
}

func kindOf(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	var apiErr *core.Error
	if !errors.As(err, &apiErr) {
		return nil
	}
	switch apiErr.Reason {
	case "NOT_FOUND":
		return ErrNotFound
	case "UNAUTHORIZED":
		return ErrUnauthenticated
	case "FORBIDDEN":
		return ErrPermissionDenied
	case "SERVICE_UNAVAILABLE":
		return ErrUnavailable
	}
	// No reason the provider knows: fall back on the canonical status.
	switch apiErr.Status {
	case "NOT_FOUND":
		return ErrNotFound
	case "UNAUTHENTICATED":
		return ErrUnauthenticated
	case "PERMISSION_DENIED":
		return ErrPermissionDenied
	case "UNAVAILABLE":
		return ErrUnavailable
	}
	return nil
}
