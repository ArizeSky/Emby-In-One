package backend

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

func (c *UpstreamClient) trustedResponse(resp *http.Response) bool {
	return resp.Request != nil && c.classifyOutboundTarget(resp.Request.URL) == outboundTargetTrusted
}

// A forbidden resource says nothing about the validity of the shared login.
// Probe with a frozen credential and no recovery hook.
func (c *UpstreamClient) probeForbidden(auth upstreamAuthSnapshot, headers http.Header) {
	if c.onAuthError == nil || auth.UserID == "" || auth.AccessToken == "" {
		return
	}
	c.recoveryMu.Lock()
	if c.forbiddenProbe != nil || (c.probeGeneration == auth.Generation && time.Since(c.lastForbiddenProbe) < recoveryDebounce) {
		c.recoveryMu.Unlock()
		return
	}
	probe := c.snapshot()
	if probe.authGeneration != auth.Generation {
		c.recoveryMu.Unlock()
		return
	}
	done := make(chan struct{})
	c.forbiddenProbe = done
	c.lastForbiddenProbe = time.Now()
	c.probeGeneration = auth.Generation
	c.recoveryMu.Unlock()
	headers = normalizeCapturedHeaders(headers)
	go func() {
		defer func() {
			c.recoveryMu.Lock()
			c.forbiddenProbe = nil
			close(done)
			c.recoveryMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), probe.healthCheckTimeout())
		defer cancel()
		resp, err := probe.doRequest(ctx, nil, http.MethodGet, "/Users/"+url.PathEscape(auth.UserID), nil, nil, headers, false)
		if err != nil {
			return
		}
		resp.Body.Close()
		if !probe.trustedResponse(resp) || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
			return
		}
		if c.recoveryPool != nil {
			c.recoveryPool.recoverUpstreamAuth(c, auth)
		} else if c.authSnapshot().Generation == auth.Generation {
			c.onAuthError(c)
		}
	}()
}
