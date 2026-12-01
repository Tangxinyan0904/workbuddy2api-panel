package pool

import (
	"sync"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// AccountTestLease pins a manual test's in-flight slot to the entry and access
// token selected at admission. It holds no locks across the upstream request.
type AccountTestLease struct {
	pool  *Pool
	entry *entry
	auth  *auth.Auth
	token string
	close sync.Once
}

// AcquireAccountTest verifies the prevalidated account and reserves its slot
// atomically. Returns nil if its credentials or eligibility changed.
func (p *Pool) AcquireAccountTest(a *auth.Auth, token string) *AccountTestLease {
	p.authIdentityMu.RLock()
	defer p.authIdentityMu.RUnlock()
	p.mu.RLock()
	defer p.mu.RUnlock()
	e := p.byUID[a.UID]
	if e == nil || e.a != a || e.disabled || e.paused ||
		a.AccessTokenValue() != token || !e.acquire(p.inFlightLimit(e)) {
		return nil
	}
	return &AccountTestLease{pool: p, entry: e, auth: a, token: token}
}

// Close releases the captured entry's slot even if the entry was removed.
func (l *AccountTestLease) Close() {
	l.close.Do(l.entry.release)
}

// ApplyIfCurrent applies short result updates only to the leased credential.
// apply can use pool state operations, but must not add, replace or remove
// credentials, or perform network calls.
func (l *AccountTestLease) ApplyIfCurrent(apply func()) bool {
	p := l.pool
	p.authIdentityMu.RLock()
	defer p.authIdentityMu.RUnlock()
	p.mu.RLock()
	e := p.byUID[l.auth.UID]
	current := e == l.entry && e.a == l.auth
	p.mu.RUnlock()
	if !current || l.auth.AccessTokenValue() != l.token {
		return false
	}
	apply()
	return true
}
