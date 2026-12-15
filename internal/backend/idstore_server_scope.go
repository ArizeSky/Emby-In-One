package backend

// 服务器作用域的原始 ID 查询。
//
// 同一个上游原始 ID 可能同时存在于多个服务器：IDStore 的主索引按
// (originalID, serverID) 复合键保存，因此“这个原始 ID 是否属于某一台固定服务器”
// 必须做服务器作用域查询。ResolveByOriginalID 只回答最早的一条全局映射，用于
// 校验某一服返回的关系字段时，会在另一服先出现同名物理 ID 的情况下误判（例如把
// 当前副本合法的 ParentId/SeriesId 当成别的上游、从而丢弃附件）。这里只增加一个
// 只读查询，不改变既有的全局解析语义。

// KnownOriginalIDOnServer reports whether this proxy has mapped originalID from
// the fixed server, either as that virtual ID's primary instance or as a verified
// additional instance. 关系校验用它回答“当前副本自己认识这个原始 ID 吗”；
// IDStore 里没有任何映射时仍返回 false，调用方据此保留上游尚未见过的父级引用。
func (s *IDStore) KnownOriginalIDOnServer(originalID, serverID string) bool {
	if s == nil || originalID == "" || serverID == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, virtualID := range s.originalIDToVirtual[originalID] {
		entry := s.virtualToOriginal[virtualID]
		if entry == nil {
			continue
		}
		if entry.OriginalID == originalID && s.serverIDLocked(entry.server) == serverID {
			return true
		}
		for _, instance := range entry.OtherInstances {
			if instance.OriginalID == originalID && instance.ServerID == serverID {
				return true
			}
		}
	}
	return false
}
