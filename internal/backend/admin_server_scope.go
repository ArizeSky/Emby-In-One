package backend

import "errors"

// A nil patch leaves grants unchanged. A pointer to a nil slice explicitly
// clears the restriction. Legacy clients use [] for that operation.
func adminServerScope(servers *[]string, restricted *bool) (*[]string, error) {
	if servers == nil && restricted == nil {
		return nil, nil
	}
	if servers != nil && len(*servers) > 0 {
		if restricted != nil && !*restricted {
			return nil, errors.New("选择全部服务器时不能指定服务器")
		}
		return servers, nil
	}
	if restricted != nil && *restricted {
		if servers == nil {
			return nil, errors.New("选择“仅指定服务器”时必须提供服务器列表")
		}
		return servers, nil
	}
	return new([]string), nil
}
