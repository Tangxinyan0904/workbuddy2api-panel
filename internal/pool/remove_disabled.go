package pool

import (
	"fmt"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
)

// RemoveDisabledIf rechecks the disabled account under the pool lock. An
// intervening revive or credential replacement must invalidate a purge candidate.
// prepare deletes its credential file before removal, so an I/O failure leaves
// the account disabled in the pool. It must not call back into the pool. The
// caller can Flush once after a batch.
func (p *Pool) RemoveDisabledIf(uid, reason, disabledAt string, expected *auth.Auth, prepare func(*auth.Auth) error) (bool, error) {
	p.authIdentityMu.Lock()
	defer p.authIdentityMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || !e.disabled || e.reason != reason || disabledAtRFC3339(e) != disabledAt || e.a != expected {
		return false, nil
	}
	if e.inFlight.Load() > 0 {
		return false, fmt.Errorf("账号仍有在途请求，请稍后重试")
	}
	if err := prepare(e.a); err != nil {
		return false, err
	}
	delete(p.byUID, uid)
	p.dirty.Store(true)
	return true, nil
}
