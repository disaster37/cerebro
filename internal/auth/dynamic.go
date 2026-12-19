package auth

import (
	"sync/atomic"

	"cerebro/internal/domain"
)

// DynamicAuthService is a domain.AuthService whose implementation can be
// swapped on configuration reload (auth.settings.* changed, auth.type
// unchanged). Swapping is atomic, so concurrent logins always see one
// complete service and never a half-applied configuration.
type DynamicAuthService struct {
	cur atomic.Pointer[domain.AuthService]
}

// NewDynamicAuthService wraps initial. A nil initial behaves like auth
// disabled.
func NewDynamicAuthService(initial domain.AuthService) *DynamicAuthService {
	d := &DynamicAuthService{}
	if initial != nil {
		d.cur.Store(&initial)
	}
	return d
}

// Auth delegates to the current service.
func (d *DynamicAuthService) Auth(username, password string) (string, bool) {
	return d.current().Auth(username, password)
}

// IsEnabled delegates to the current service.
func (d *DynamicAuthService) IsEnabled() bool { return d.current().IsEnabled() }

// Swap replaces the current service. Callers must only do this when auth.type
// is unchanged: the type selects the implementation and is restart-required.
func (d *DynamicAuthService) Swap(svc domain.AuthService) {
	if svc == nil {
		return
	}
	d.cur.Store(&svc)
}

func (d *DynamicAuthService) current() domain.AuthService {
	if p := d.cur.Load(); p != nil && *p != nil {
		return *p
	}
	return &NoneAuth{}
}
