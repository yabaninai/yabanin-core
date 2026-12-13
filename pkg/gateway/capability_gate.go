package cli

import (
	"net/http"

	apierrors "github.com/reireirei/yabanin/pkg/errors"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/router"
)

// Unsupported capabilities are terminal client errors before dispatch.
// Retrying could silently drop a requested feature. No provider should be
// charged, quarantined or penalized.
func capabilityPolicy(capErr *provider.CapabilityError) *router.PolicyError {
	return &router.PolicyError{
		Status:  http.StatusBadRequest,
		ErrType: apierrors.ErrorCodeInvalidRequest,
		ErrCode: apierrors.CodeCapabilityNotSupported,
		Message: capErr.Error(),
	}
}
