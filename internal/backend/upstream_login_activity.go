package backend

import (
	"context"
	"slices"
)

// Called on return from an authenticated aggregate handler. The current result
// already has its client set. Pure client-selection helpers never start logins.
func (a *App) retryForbiddenOnActivity(req *RequestContext, servers ...string) {
	if req == nil || req.ProxyUser == nil || a.Upstream == nil {
		return
	}
	pool := a.Upstream
	var offline []*UpstreamClient
	pool.mu.RLock()
	for _, client := range pool.clients {
		if client != nil && !client.IsOnline() {
			offline = append(offline, client)
		}
	}
	pool.mu.RUnlock()
	if len(offline) == 0 {
		return
	}
	identity := pool.identityService()
	for _, client := range offline {
		if len(servers) > 0 && !slices.Contains(servers, client.ID) {
			continue
		}
		if !a.canUseAggregatedServer(req, client.ID) || !pool.canAttemptIdentityLogin(client) {
			continue
		}
		ticket, snapshot := client.admitLogin(nil, identity, nil, upstreamLoginAttemptActivity)
		if ticket == nil {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), client.loginTimeout())
			defer cancel()
			client.runAdmittedLogin(ctx, nil, identity, ticket, snapshot)
		}()
	}
}
