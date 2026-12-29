package wbexecutor

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync"
	"time"
)

// Auth401Gate suppresses accounts whose refreshed access token is still rejected,
// until local midnight. It never changes or removes stored credentials.
type auth401State struct {
	before [sha256.Size]byte
	after  [sha256.Size]byte
	until  time.Time
}

type Auth401Gate struct {
	mu   sync.Mutex
	byID map[string]auth401State
	Now  func() time.Time
}

func NewAuth401Gate() *Auth401Gate {
	return &Auth401Gate{byID: make(map[string]auth401State), Now: time.Now}
}

func (g *Auth401Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Auth401Gate) enter(authID, accessToken string) *ExecError {
	if g == nil || authID == "" {
		return nil
	}
	fingerprint := sha256.Sum256([]byte(accessToken))
	g.mu.Lock()
	defer g.mu.Unlock()
	state, ok := g.byID[authID]
	if !ok {
		return nil
	}
	now := g.now()
	if !now.Before(state.until) {
		delete(g.byID, authID)
		return nil
	}
	if fingerprint != state.before && fingerprint != state.after {
		return nil
	}
	wait := int(state.until.Sub(now).Round(time.Second).Seconds())
	if wait < 1 {
		wait = 1
	}
	return &ExecError{Kind: ErrAccountFault, Status: http.StatusServiceUnavailable,
		Msg: "account temporarily suppressed after refreshed access token was rejected", RetryAfterSec: wait}
}

func (g *Auth401Gate) suppressUntilMidnight(authID, before, after string) {
	if g == nil || authID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	local := now.In(time.Local)
	until := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, time.Local)
	g.byID[authID] = auth401State{before: sha256.Sum256([]byte(before)), after: sha256.Sum256([]byte(after)), until: until}
}

// refreshAfterUnauthorized retries exactly once and preserves the original 401
// when refresh fails. Only ordinary account HTTP 401s qualify; gateway 401s and
// business errors have their own classifications and must not rotate credentials.
func refreshAfterUnauthorized(ctx context.Context, cfg Config, req *ExecuteRequest, original *ExecError, attempt func() ([]byte, *ExecError)) ([]byte, *ExecError) {
	if ctx.Err() != nil || original == nil || original.Status != http.StatusUnauthorized || original.Kind != ErrClient || cfg.Refresh == nil {
		return nil, original
	}
	before := req.Cred.AccessToken
	refreshed, err := cfg.Refresh(ctx, req.AuthID, req.Cred)
	if err != nil {
		return nil, original
	}
	req.Cred = refreshed
	out, retryErr := attempt()
	if retryErr != nil && retryErr.Status == http.StatusUnauthorized && retryErr.Kind != ErrGatewayAuth {
		cfg.Auth401Gate.suppressUntilMidnight(req.AuthID, before, req.Cred.AccessToken)
		if guarded := cfg.Auth401Gate.enter(req.AuthID, req.Cred.AccessToken); guarded != nil {
			return nil, guarded
		}
		return nil, &ExecError{Kind: ErrAccountFault, Status: http.StatusServiceUnavailable,
			Msg: "refreshed access token was rejected; account suppressed until local midnight", RetryAfterSec: 86400}
	}
	return out, retryErr
}
