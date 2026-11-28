package backend

// 附件 Intros 分页归属的回归测试。
//
// 合成上游会真正落实 StartIndex/Limit：修复前代理把客户端分页窗口同时转发给上游、
// 收到结果后再本地按同一窗口切页，上游已经按 offset 切过一刀，本地再切一刀就会得到
// 空页或丢项。这里用支持 offset 的假上游证明上游请求不携带分页窗口、本地只切一次，
// 同时验证普通用户、空结果与上游路径/用户身份语义没有改变。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// auxiliaryOffsetUserID 是合成上游的内置账号。
const auxiliaryOffsetUserID = "offset-user"

// auxiliaryOffsetUpstream 只实现附件 Intros 需要的端点（登录、公开系统信息、用户
// 视图、父项详情与 Intros），并记录每次请求的 path/query 供断言。
type auxiliaryOffsetUpstream struct {
	mu       sync.Mutex
	requests []compatClientRequest
	intros   map[string][]map[string]any
	server   *httptest.Server
}

func newAuxiliaryOffsetUpstream() *auxiliaryOffsetUpstream {
	return &auxiliaryOffsetUpstream{intros: map[string][]map[string]any{}}
}

func (u *auxiliaryOffsetUpstream) setIntros(parentOriginal string, items []map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.intros[parentOriginal] = append([]map[string]any(nil), items...)
}

func (u *auxiliaryOffsetUpstream) snapshot() []compatClientRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]compatClientRequest(nil), u.requests...)
}

func (u *auxiliaryOffsetUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.requests = append(u.requests, compatClientRequest{
			method:  r.Method,
			path:    r.URL.Path,
			query:   cloneValues(r.URL.Query()),
			headers: r.Header.Clone(),
		})
		u.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-offset",
				"User":        map[string]any{"Id": auxiliaryOffsetUserID, "Name": auxiliaryOffsetUserID},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-offset", "ServerName": "Offset"})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/"+auxiliaryOffsetUserID+"/Views":
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Users/"+auxiliaryOffsetUserID+"/Items/"):
			rest := strings.TrimPrefix(r.URL.Path, "/Users/"+auxiliaryOffsetUserID+"/Items/")
			parts := strings.Split(rest, "/")
			switch {
			case len(parts) == 2 && parts[1] == "Intros":
				u.serveIntros(w, r, parts[0])
			case len(parts) == 1:
				writeJSON(w, http.StatusOK, map[string]any{"Id": parts[0], "Name": "Offset Movie", "Type": "Movie"})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	u.mu.Lock()
	u.server = srv
	u.mu.Unlock()
	t.Cleanup(srv.Close)
	return srv
}

// serveIntros 按上游自己的 StartIndex/Limit 语义回答 Intros。
func (u *auxiliaryOffsetUpstream) serveIntros(w http.ResponseWriter, r *http.Request, parentOriginal string) {
	u.mu.Lock()
	all := append([]map[string]any(nil), u.intros[parentOriginal]...)
	u.mu.Unlock()
	query := r.URL.Query()
	start := 0
	if raw := query.Get("StartIndex"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			start = parsed
		}
	}
	if start > len(all) {
		start = len(all)
	}
	window := all[start:]
	if raw := query.Get("Limit"); raw != "" {
		if limit, err := strconv.Atoi(raw); err == nil && limit >= 0 && limit < len(window) {
			window = window[:limit]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            toAnySlice(window),
		"TotalRecordCount": len(all),
		"StartIndex":       start,
	})
}

func TestItemAuxiliaryIntrosUpstreamDoesNotApplyClientPaging(t *testing.T) {
	upstream := newAuxiliaryOffsetUpstream()
	server := upstream.start(t)
	config := compatAppConfig("aux-offset", 5000, server.URL)
	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		user, userToken := compatCreateUser(t, app, handler, adminToken, "aux-offset-user", nil)
		clients := app.Upstream.Clients()
		if len(clients) != 1 {
			t.Fatalf("upstream clients = %d, want 1", len(clients))
		}
		serverID := clients[0].ID

		intros := make([]map[string]any, 0, 4)
		for index := 0; index < 4; index++ {
			intros = append(intros, map[string]any{
				"Id":   fmt.Sprintf("intro-%d", index),
				"Name": fmt.Sprintf("Intro %d", index),
			})
		}
		upstream.setIntros("offset-movie", intros)
		movieVirtual := app.IDStore.GetOrCreateVirtualID("offset-movie", serverID)

		rr := doClientCompatRequest(t, handler, http.MethodGet,
			"/Users/"+user.ID+"/Items/"+movieVirtual+"/Intros?StartIndex=2&Limit=2", userToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("Intros status = %d, body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		page, _ := payload["Items"].([]any)
		if len(page) != 2 {
			// 旧行为：上游先按 StartIndex=2 返回第 3-4 项，本地再跳过 2 项，得到空页。
			t.Fatalf("Intros page = %#v, want 2 items (the client window must be applied only once)", payload["Items"])
		}
		for index, want := range []string{"intro-2", "intro-3"} {
			entry, _ := page[index].(map[string]any)
			id, _ := entry["Id"].(string)
			resolved := app.IDStore.ResolveVirtualID(id)
			if resolved == nil || resolved.OriginalID != want || resolved.ServerID != serverID {
				t.Fatalf("Intros page[%d] resolves to %#v, want %s on the fixed instance", index, resolved, want)
			}
		}
		if total, ok := numericInt(payload["TotalRecordCount"]); !ok || total != 4 {
			t.Fatalf("Intros TotalRecordCount = %#v, want the full filtered candidate count 4", payload["TotalRecordCount"])
		}
		if start, ok := numericInt(payload["StartIndex"]); !ok || start != 2 {
			t.Fatalf("Intros StartIndex = %#v, want 2", payload["StartIndex"])
		}

		// 上游只收到一次 Intros 请求，且不得携带客户端分页窗口；用户身份仍按固定
		// 上游账号翻译，说明剥离分页没有影响其他查询参数。
		introsRequests := make([]compatClientRequest, 0, 1)
		for _, request := range upstream.snapshot() {
			if strings.HasSuffix(request.path, "/Intros") {
				introsRequests = append(introsRequests, request)
			}
		}
		if len(introsRequests) != 1 {
			t.Fatalf("upstream Intros requests = %d, want 1", len(introsRequests))
		}
		if got := introsRequests[0].query.Get("StartIndex"); got != "" {
			t.Fatalf("upstream Intros StartIndex = %q, want it stripped", got)
		}
		if got := introsRequests[0].query.Get("Limit"); got != "" {
			t.Fatalf("upstream Intros Limit = %q, want it stripped", got)
		}
		if got := introsRequests[0].query.Get("UserId"); got != auxiliaryOffsetUserID {
			t.Fatalf("upstream Intros UserId = %q, want %q", got, auxiliaryOffsetUserID)
		}

		// 一个可证明为空的结果仍是成功分页对象，而不是错误或被上游窗口伪造的缺页。
		emptyVirtual := app.IDStore.GetOrCreateVirtualID("offset-movie-empty", serverID)
		emptyRR := doClientCompatRequest(t, handler, http.MethodGet,
			"/Users/"+user.ID+"/Items/"+emptyVirtual+"/Intros?StartIndex=0&Limit=5", userToken, nil)
		if emptyRR.Code != http.StatusOK {
			t.Fatalf("empty Intros status = %d, body=%s", emptyRR.Code, emptyRR.Body.String())
		}
		var emptyPayload map[string]any
		if err := json.Unmarshal(emptyRR.Body.Bytes(), &emptyPayload); err != nil {
			t.Fatalf("decode empty Intros: %v body=%s", err, emptyRR.Body.String())
		}
		if items, _ := emptyPayload["Items"].([]any); len(items) != 0 {
			t.Fatalf("empty Intros Items = %#v, want []", emptyPayload["Items"])
		}
		if total, ok := numericInt(emptyPayload["TotalRecordCount"]); !ok || total != 0 {
			t.Fatalf("empty Intros TotalRecordCount = %#v, want 0", emptyPayload["TotalRecordCount"])
		}
	})
}
