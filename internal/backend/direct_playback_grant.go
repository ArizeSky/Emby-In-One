package backend

// directPlaybackGranted reports whether the current request may be redirected
// straight to an upstream configured for direct playback. It re-reads the live
// user record on every call and denies anything unknown.
func (a *App) directPlaybackGranted(reqCtx *RequestContext) bool {
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return false
	}
	if reqCtx.ProxyUser.Role == "admin" {
		return true
	}
	if reqCtx.ProxyUser.Role != "user" || a.UserStore == nil {
		return false
	}
	user := a.UserStore.Get(reqCtx.ProxyUser.UserID)
	if user == nil || !user.Enabled || !user.AllowDirectPlayback {
		return false
	}
	return !parentalRestricted(user.MaxParentalRating, user.BlockUnratedItems)
}
