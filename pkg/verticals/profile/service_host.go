package profile

import (
	"context"

	"github.com/reireirei/yabanin/pkg/verticals"
)

// ServiceCheck discharges one declared service check for the text at its
// pipeline position. A non-nil error stops the program with a denial.
type ServiceCheck func(context.Context, ServiceDecl, verticals.Request) error

type serviceCheckKey struct{}

// WithServiceCheck lets a host discharge a program's service_check step.
// Without it the step refuses: a local transform cannot execute the check.
func WithServiceCheck(ctx context.Context, check ServiceCheck) context.Context {
	return context.WithValue(ctx, serviceCheckKey{}, check)
}

func serviceCheckFrom(ctx context.Context) ServiceCheck {
	if ctx == nil {
		return nil
	}
	check, _ := ctx.Value(serviceCheckKey{}).(ServiceCheck)
	return check
}
