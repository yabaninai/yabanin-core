package resolver

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

type ServiceBinding = config.PackService

// ServiceGrant comes from the verified assignment, independently of the endpoint file.
type ServiceGrant struct {
	Declaration                       profile.ServiceDecl
	Purpose, DataClass, RecipientRole string
	Locations                         []string
}

type scopedService struct {
	binding         ServiceBinding
	locationAllowed bool
}
type ServiceResolver struct {
	orgs map[string]map[string]scopedService
	now  func() time.Time
}

type ServiceDenial string

func (e ServiceDenial) Error() string { return string(e) }

const (
	ErrUnknownServiceOrg      ServiceDenial = "unknown service organization"
	ErrUnknownService         ServiceDenial = "unknown logical service"
	ErrServiceDisabled        ServiceDenial = "service binding disabled"
	ErrServiceLocation        ServiceDenial = "service location not permitted"
	ErrServiceEvidenceExpired ServiceDenial = "service location evidence absent or expired"
)

func NewServiceResolver(rows []config.PackService, grant func(org, id string) (ServiceGrant, bool), now func() time.Time) (*ServiceResolver, error) {
	if now == nil {
		now = time.Now
	}
	r := &ServiceResolver{orgs: make(map[string]map[string]scopedService), now: now}
	for _, b := range rows {
		if err := b.Validate(); err != nil {
			return nil, err
		}
		if grant == nil {
			return nil, errors.New("service grant unavailable")
		}
		g, ok := grant(b.OrgID, b.ID)
		if !ok || !g.matches(b) {
			return nil, errors.New("service binding exceeds grant")
		}
		if r.orgs[b.OrgID] == nil {
			r.orgs[b.OrgID] = make(map[string]scopedService)
		}
		m := r.orgs[b.OrgID]
		if _, ok := m[b.ID]; ok {
			return nil, errors.New("duplicate service binding")
		}
		b.PermittedFields = slices.Clone(b.PermittedFields)
		m[b.ID] = scopedService{b, g.allowsLocation(b.ProcessingLocation) && g.allowsLocation(b.StorageLocation)}
	}
	return r, nil
}

func (g ServiceGrant) matches(b ServiceBinding) bool {
	d := g.Declaration
	return b.ID == d.ID && b.Operation == d.Channel && b.Purpose == g.Purpose && b.DataClass == g.DataClass && b.RecipientRole == g.RecipientRole && b.Input == d.Input && b.Output == d.Output && b.PermittedFields[0] == d.Projection.Field && withinServiceLimits(b, d)
}

func withinServiceLimits(b ServiceBinding, d profile.ServiceDecl) bool {
	return b.Deadline <= d.Deadline && b.RequestByteCap <= d.RequestByteCap && b.ReplyByteCap <= d.ReplyByteCap && b.MaxInFlight <= d.MaxInFlight && b.MaxCost <= d.MaxCost
}

var serviceLocationCode = regexp.MustCompile(`^[A-Z]{2}$`)

func (g ServiceGrant) allowsLocation(code string) bool {
	return serviceLocationCode.MatchString(code) && slices.Contains(g.Locations, code)
}

func (r *ServiceResolver) ResolveService(ctx context.Context, orgID, logicalID string) (ServiceBinding, error) {
	if err := ctx.Err(); err != nil {
		return ServiceBinding{}, err
	}
	org, ok := r.orgs[orgID]
	if !ok {
		return ServiceBinding{}, ErrUnknownServiceOrg
	}
	s, ok := org[logicalID]
	if !ok {
		return ServiceBinding{}, ErrUnknownService
	}
	b := s.binding
	switch {
	case !b.Enabled:
		return ServiceBinding{}, ErrServiceDisabled
	case !s.locationAllowed:
		return ServiceBinding{}, ErrServiceLocation
	case b.EvidenceExpires.IsZero() || !r.now().Before(b.EvidenceExpires):
		return ServiceBinding{}, ErrServiceEvidenceExpired
	}
	b.PermittedFields = slices.Clone(b.PermittedFields)
	return b, nil
}
