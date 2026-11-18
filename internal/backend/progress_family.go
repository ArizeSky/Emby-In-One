package backend

// B-1: the logical item behind a public ID.
//
// The progress owner must decide ownership per media item, not per published ID.
// Two IDs the ID store verified as the same item (the same upstream copy
// republished, an additional-instance alias, or the two sides C-1 united) have
// one local progress record, so one playback of them cannot be overwritten by the
// other's stale events (design §5.4).
//
// The representative is deterministic and never client-facing: IDStore.aliasGroupID
// already uses the same "smallest verified alias" rule to group explicit played
// writes, so both paths agree on which IDs collapse into one logical item.

// progressFamily returns the verified alias family of one item: the canonical
// representative first, then the other published IDs of the same logical item.
// It returns nil when the ID store knows no alias, which keeps the plain
// per-ID ownership for every item without one.
//
// It is only called from the progress owner, under its commit lock, so a merge
// that happens during a commit cannot slip between the ownership check and the
// store write.
func (a *App) progressFamily(itemID string) []string {
	if a == nil || a.IDStore == nil || itemID == "" {
		return nil
	}
	canonical := a.IDStore.aliasGroupID(itemID)
	if canonical == "" {
		return nil
	}
	aliases := a.IDStore.AliasVirtualIDs(itemID)
	if len(aliases) <= 1 && canonical == itemID {
		return nil
	}
	members := make([]string, 0, len(aliases)+2)
	seen := make(map[string]struct{}, len(aliases)+2)
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		members = append(members, id)
	}
	add(canonical)
	add(itemID)
	for _, alias := range aliases {
		add(alias)
	}
	return members
}
