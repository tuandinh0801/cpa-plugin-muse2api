package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
)

func mgmtCall(t *testing.T, rt *pluginRuntime, method, path string, query url.Values, headers http.Header, body []byte) (int, map[string]any, []byte) {
	t.Helper()
	payload := map[string]any{
		"Method": method,
		"Path":   path,
	}
	if query != nil {
		payload["Query"] = query
	}
	if headers != nil {
		payload["Headers"] = headers
	}
	if body != nil {
		payload["Body"] = body
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal management.handle request: %v", err)
	}
	ok, res, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", rawReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("management.handle(%s %s) failed: ok=%v err=%+v", method, path, ok, errObj)
	}
	status := int(res["StatusCode"].(float64))
	hdrs, _ := res["Headers"].(map[string]any)
	var bodyBytes []byte
	if b64, ok := res["Body"].(string); ok && b64 != "" {
		bodyBytes, err = base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("decode management body base64: %v", err)
		}
	}
	return status, hdrs, bodyBytes
}

func TestManagementRoutesAndAdminHTML(t *testing.T) {
	const sidecarKey = "sidecar-secret-xyz"

	var (
		mu         sync.Mutex
		lastImport map[string]any
		failReadyz bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","time":1700000000}`))
		case "/readyz":
			mu.Lock()
			fail := failReadyz
			mu.Unlock()
			if fail {
				http.Error(w, `{"detail":"unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"status":"ready","accounts":2,"warm_noise_conns":3,"rust_worker":true}`))
		case "/admin/keepalive/status":
			if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"running":false,"last_run":1700000000,"next_run":1700000900}`))
		case "/admin/status":
			if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"active_accounts":2,"total_accounts":4,"browser_running":false,"transport":"noise"}`))
		case "/admin/accounts":
			if r.Method == http.MethodPost {
				bodyBytes, _ := io.ReadAll(r.Body)
				var doc map[string]any
				if err := json.Unmarshal(bodyBytes, &doc); err != nil {
					http.Error(w, `{"detail":"bad json"}`, http.StatusBadRequest)
					return
				}
				if _, ok := doc["cookies"].(map[string]any); !ok {
					if ch, ok2 := doc["cookie_header"].(string); !ok2 || ch == "" {
						http.Error(w, `[{"type":"dict_type","loc":["body","cookies"],"msg":"Input should be a valid dictionary"}]`, http.StatusUnprocessableEntity)
						return
					}
				}
				mu.Lock()
				lastImport = doc
				mu.Unlock()
				_, _ = w.Write([]byte(`{"status":"imported","id":"acc-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"accounts":[{"id":"acc-1","label":"main","status":"ready"}]}`))
		case "/admin/quota":
			_, _ = w.Write([]byte(`{"checked":2}`))
		case "/admin/accounts/keepalive":
			_, _ = w.Write([]byte(`{"renewed":2,"force":"` + r.URL.Query().Get("force") + `"}`))
		case "/admin/runtime-settings":
			if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodPut {
				bodyBytes, _ := io.ReadAll(r.Body)
				_, _ = w.Write([]byte(`{"ok":true,"settings":` + string(bodyBytes) + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"settings":{"max_concurrency":16,"tool_protocol":false,"rtk_compress_enabled":true}}`))
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), "notifications/initialized") {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"muse_chat"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\nadmin_url: https://configured-admin.example.net/admin\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	ok, regMgmt, errObj := decodeEnvelope(t, dispatch(rt, "management.register", []byte(`{}`), nil))
	if !ok || errObj != nil {
		t.Fatalf("management.register failed: %+v", errObj)
	}
	routes := regMgmt["routes"].([]any)
	resources := regMgmt["resources"].([]any)
	if len(routes) != 47 || len(resources) != 1 {
		t.Fatalf("unexpected routes/resources counts: routes=%d resources=%d", len(routes), len(resources))
	}

	// Verify every registered route path obeys CLIProxyAPI ABI v1 static canonical path rules
	// and never exposes excluded endpoints.
	seenRoute := map[string]bool{}
	excludedFragments := []string{"/media", "/tunnel", "/cli-tools", "/apikey", "/auth", "/upgrade", "/repo"}
	for _, rawRoute := range routes {
		rm := rawRoute.(map[string]any)
		method := rm["Method"].(string)
		routePath := rm["Path"].(string)
		key := method + " " + routePath
		if seenRoute[key] {
			t.Fatalf("duplicate route registered: %s", key)
		}
		seenRoute[key] = true
		if !strings.HasPrefix(routePath, "/v0/management/plugins/muse2api/") {
			t.Fatalf("route outside pluginMgmtBase: %s", routePath)
		}
		if strings.HasSuffix(routePath, "/") || strings.Contains(routePath, "//") || strings.Contains(routePath, "..") {
			t.Fatalf("non-canonical route path: %s", routePath)
		}
		for _, r := range routePath {
			if strings.ContainsRune(":*%\\;?#", r) || unicode.IsSpace(r) || unicode.IsControl(r) {
				t.Fatalf("forbidden character %q in static route path: %s", r, routePath)
			}
		}
		for _, ex := range excludedFragments {
			if strings.Contains(routePath, ex) {
				t.Fatalf("excluded route fragment %q found in %s", ex, routePath)
			}
		}
	}

	// 0. Models endpoint
	code, _, modelsBody := mgmtCall(t, rt, http.MethodGet, "/v0/management/plugins/muse2api/models", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(modelsBody), `"muse/muse-spark"`) || !strings.Contains(string(modelsBody), `"muse/muse-image-2.0"`) {
		t.Fatalf("unexpected /models response: code=%d body=%s", code, string(modelsBody))
	}

	// 1. Resource HTML page (must be strictly static; no config/runtime state leaked)
	code, headers, htmlBytes := mgmtCall(t, rt, http.MethodGet, "/v0/resource/plugins/muse2api/open", nil, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 for resource open, got %d", code)
	}
	htmlStr := string(htmlBytes)
	if !strings.Contains(htmlStr, "Muse2API") {
		t.Fatalf("expected Muse2API title in static HTML")
	}
	if strings.Contains(htmlStr, "https://configured-admin.example.net/admin") {
		t.Fatalf("resource HTML leaked configured admin_url!")
	}
	if strings.Contains(htmlStr, sidecarKey) || strings.Contains(htmlStr, srv.URL) {
		t.Fatalf("HTML leaked sidecar api_key or base_url!")
	}
	if headers["Cache-Control"].([]any)[0] != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %+v", headers)
	}

	// 2. Status proxy (enriched with ready, keepalive, non-secret flags; zero api_key/base_url leakage)
	code, _, statusBody := mgmtCall(t, rt, http.MethodGet, "/v0/management/plugins/muse2api/status", nil, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 for status, got %d", code)
	}
	var statusDoc map[string]any
	if err := json.Unmarshal(statusBody, &statusDoc); err != nil {
		t.Fatalf("unmarshal status JSON: %v", err)
	}
	if statusDoc["ok"] != true || statusDoc["sidecar_ok"] != true {
		t.Fatalf("expected ok=true and sidecar_ok=true, got: %s", string(statusBody))
	}
	if statusDoc["plugin_id"] != pluginID || statusDoc["version"] != pluginVersion {
		t.Fatalf("missing plugin_id/version: %s", string(statusBody))
	}
	if statusDoc["admin_url"] != "https://configured-admin.example.net/admin" || statusDoc["model_prefix"] != "muse" {
		t.Fatalf("unexpected admin_url/model_prefix: %s", string(statusBody))
	}
	if statusDoc["stateless_media"] != true || statusDoc["tool_protocol"] != true {
		t.Fatalf("expected stateless_media=true and tool_protocol=true: %s", string(statusBody))
	}
	if statusDoc["timeout_seconds"] != float64(defaultTimeoutSec) || statusDoc["video_timeout_seconds"] != float64(defaultVideoTimeout) {
		t.Fatalf("unexpected timeout flags: %s", string(statusBody))
	}
	if statusDoc["mcp_endpoint"] != "/v0/management/plugins/muse2api/mcp" {
		t.Fatalf("unexpected mcp_endpoint: %v", statusDoc["mcp_endpoint"])
	}
	if statusDoc["health"] == nil || statusDoc["status"] == nil || statusDoc["sidecar"] == nil || statusDoc["ready"] == nil || statusDoc["keepalive"] == nil {
		t.Fatalf("expected health, status, sidecar, ready, keepalive in /status: %s", string(statusBody))
	}
	if strings.Contains(string(statusBody), sidecarKey) || strings.Contains(string(statusBody), srv.URL) {
		t.Fatalf("status JSON leaked sidecar api_key or base_url: %s", string(statusBody))
	}

	// Best-effort readyz failure must not fail /status
	mu.Lock()
	failReadyz = true
	mu.Unlock()
	code, _, statusBody2 := mgmtCall(t, rt, http.MethodGet, "/v0/management/plugins/muse2api/status", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(statusBody2), `"sidecar_ok":true`) {
		t.Fatalf("best-effort readyz failure broke /status: %s", string(statusBody2))
	}
	if strings.Contains(string(statusBody2), `"ready":`) {
		t.Fatalf("failed readyz should be omitted from /status: %s", string(statusBody2))
	}

	// 3. Accounts import validation + proxy
	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/accounts/import", nil, nil, []byte("not-json"))
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid import JSON, got %d", code)
	}

	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/accounts/import", nil, nil, []byte(`{"cookies":{"hatch_sess":"abc"}}`))
	if code != http.StatusOK {
		t.Fatalf("expected 200 for valid import, got %d", code)
	}

	// 4. Cookie-Editor JSON array normalization
	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/accounts/import", nil, nil, []byte(`[{"name":"hatch_sess","value":"v1","expirationDate":1800630724.5}]`))
	if code != http.StatusOK {
		t.Fatalf("expected 200 for Cookie-Editor array import, got %d", code)
	}
	if ck, _ := lastImport["cookies"].(map[string]any); ck["hatch_sess"] != "v1" {
		t.Fatalf("expected normalized cookies.hatch_sess=v1, got %+v", lastImport)
	}
	if ex, _ := lastImport["expires"].(map[string]any); ex["hatch_sess"] != float64(1800630724) {
		t.Fatalf("expected normalized expires.hatch_sess=1800630724, got %+v", lastImport)
	}

	// 5. Wrapped Cookie-Editor array with label
	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/accounts/import", nil, nil, []byte(`{"label":"acct-1","cookies":[{"name":"hatch_sess","value":"v2"}]}`))
	if code != http.StatusOK || lastImport["label"] != "acct-1" || lastImport["cookies"].(map[string]any)["hatch_sess"] != "v2" {
		t.Fatalf("unexpected wrapped array normalization: code=%d doc=%+v", code, lastImport)
	}

	// 6. Wrapped raw Cookie header string
	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/accounts/import", nil, nil, []byte(`{"label":"acct-2","cookies":"hatch_sess=v3; dpr=2"}`))
	if code != http.StatusOK || lastImport["label"] != "acct-2" || lastImport["cookie_header"] != "hatch_sess=v3; dpr=2" {
		t.Fatalf("unexpected wrapped string normalization: code=%d doc=%+v", code, lastImport)
	}

	// 7. MCP proxy (200 JSON-RPC + 202 empty notification)
	code, _, mcpBody := mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/mcp", nil, nil, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	if code != http.StatusOK || !strings.Contains(string(mcpBody), `"muse_chat"`) {
		t.Fatalf("unexpected MCP proxy response: code=%d body=%s", code, string(mcpBody))
	}

	code, _, _ = mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/mcp", nil, nil, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 for MCP notification, got %d", code)
	}

	// 8. Live runtime settings GET & PUT proxy
	code, _, settingsBody := mgmtCall(t, rt, http.MethodGet, "/v0/management/plugins/muse2api/runtime-settings", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(settingsBody), `"rtk_compress_enabled":true`) {
		t.Fatalf("unexpected GET runtime-settings: code=%d body=%s", code, string(settingsBody))
	}

	code, _, putBody := mgmtCall(t, rt, http.MethodPut, "/v0/management/plugins/muse2api/runtime-settings", nil, nil, []byte(`{"max_concurrency":32,"rtk_compress_enabled":true}`))
	if code != http.StatusOK || !strings.Contains(string(putBody), `"max_concurrency":32`) {
		t.Fatalf("unexpected PUT runtime-settings: code=%d body=%s", code, string(putBody))
	}

	code, _, _ = mgmtCall(t, rt, http.MethodPut, "/v0/management/plugins/muse2api/runtime-settings", nil, nil, []byte(`["not-an-object"]`))
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid PUT runtime-settings, got %d", code)
	}

	// 9. Keepalive forwards optional ?force=true
	code, _, kaBody := mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/keepalive", url.Values{"force": {"true"}, "extra": {"drop"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(kaBody), `"force":"true"`) {
		t.Fatalf("expected force=true forwarded on /keepalive: code=%d body=%s", code, string(kaBody))
	}
}

func TestManagementAccountLifecycleAndInvites(t *testing.T) {
	const sidecarKey = "acct-secret"
	var (
		mu             sync.Mutex
		recorded       []string
		cookiesPayload map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		mu.Lock()
		recorded = append(recorded, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()

		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/admin/accounts/acc-1":
			_, _ = w.Write([]byte(`{"id":"acc-1","label":"renamed","enabled":false}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/accounts/acc-1":
			_, _ = w.Write([]byte(`{"deleted":true,"id":"acc-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/cookies":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(raw, &cookiesPayload)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"id":"acc-1","cookie_count":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/test":
			_, _ = w.Write([]byte(`{"ok":true,"synced":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/proxy/test":
			_, _ = w.Write([]byte(`{"ok":true,"exit_ip":"1.2.3.4"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/quota":
			_, _ = w.Write([]byte(`{"found":true,"weekly_used_pct":12}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/keepalive":
			_, _ = w.Write([]byte(`{"ok":true,"id":"acc-1","wake_ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/relogin":
			_, _ = w.Write([]byte(`{"ok":true,"id":"acc-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/relogin":
			_, _ = w.Write([]byte(`{"ok":true,"account":"lru-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/clear-cooldown":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/reset-vm":
			_, _ = w.Write([]byte(`{"ok":true,"new_vm_id":"vm-2"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/acc-1/invite":
			_, _ = w.Write([]byte(`{"ok":true,"force":"` + r.URL.Query().Get("force") + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/invites/refresh":
			_, _ = w.Write([]byte(`{"ok":true,"count":2,"eligible_count":1}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/invites/export":
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="muse2api-invites.csv"`)
			_, _ = w.Write([]byte("id,code\nacc-1,INV123\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	const base = "/v0/management/plugins/muse2api"

	code, _, body := mgmtCall(t, rt, http.MethodPatch, base+"/accounts", url.Values{"id": {"acc-1"}}, nil, []byte(`{"label":"renamed","enabled":false}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"renamed"`) {
		t.Fatalf("PATCH /accounts failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodDelete, base+"/accounts", url.Values{"id": {"acc-1"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"deleted":true`) {
		t.Fatalf("DELETE /accounts failed: %d %s", code, string(body))
	}

	// Cookie-Editor JSON array normalization on /accounts/cookies
	code, _, _ = mgmtCall(t, rt, http.MethodPost, base+"/accounts/cookies", url.Values{"id": {"acc-1"}}, nil, []byte(`[{"name":"hatch_sess","value":"fresh"}]`))
	if code != http.StatusOK || cookiesPayload["cookies"].(map[string]any)["hatch_sess"] != "fresh" {
		t.Fatalf("POST /accounts/cookies failed: %d %+v", code, cookiesPayload)
	}

	for _, tc := range []struct {
		path  string
		query url.Values
		body  []byte
		want  string
	}{
		{"/accounts/test", url.Values{"id": {"acc-1"}}, nil, `"synced":true`},
		{"/accounts/proxy-test", url.Values{"id": {"acc-1"}}, nil, `"exit_ip":"1.2.3.4"`},
		{"/accounts/proxy-test", url.Values{"id": {"acc-1"}}, []byte(`{"proxy_pool_id":"p-1"}`), `"exit_ip":"1.2.3.4"`},
		{"/accounts/quota", url.Values{"id": {"acc-1"}}, nil, `"weekly_used_pct":12`},
		{"/accounts/keepalive", url.Values{"id": {"acc-1"}}, nil, `"wake_ok":true`},
		{"/accounts/relogin", url.Values{"id": {"acc-1"}}, nil, `"id":"acc-1"`},
		{"/accounts/relogin", nil, nil, `"account":"lru-1"`},
		{"/accounts/clear-cooldown", url.Values{"id": {"acc-1"}}, nil, `"ok":true`},
		{"/accounts/reset-vm", url.Values{"id": {"acc-1"}}, []byte(`{}`), `"new_vm_id":"vm-2"`},
		{"/accounts/invite", url.Values{"id": {"acc-1"}, "force": {"true"}, "dropme": {"1"}}, nil, `"force":"true"`},
		{"/invites/refresh", url.Values{"force": {"true"}, "only_available": {"true"}, "dropme": {"1"}}, nil, `"eligible_count":1`},
	} {
		code, _, body = mgmtCall(t, rt, http.MethodPost, base+tc.path, tc.query, nil, tc.body)
		if code != http.StatusOK || !strings.Contains(string(body), tc.want) {
			t.Fatalf("POST %s failed: code=%d body=%s", tc.path, code, string(body))
		}
	}

	// Raw CSV export passthrough + query allowlist
	code, hdrs, csvBody := mgmtCall(t, rt, http.MethodGet, base+"/invites/export", url.Values{
		"format":         {"csv"},
		"only_available": {"true"},
		"refresh":        {"false"},
		"force":          {"false"},
		"account_id":     {"acc-1"},
		"ignored":        {"drop"},
	}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(csvBody), "acc-1,INV123") {
		t.Fatalf("GET /invites/export failed: code=%d body=%s", code, string(csvBody))
	}
	if ct := hdrs["Content-Type"].([]any)[0].(string); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("expected text/csv Content-Type, got %q", ct)
	}
	if cd := hdrs["Content-Disposition"].([]any)[0].(string); !strings.Contains(cd, "muse2api-invites.csv") {
		t.Fatalf("expected Content-Disposition passthrough, got %q", cd)
	}
	if cc := hdrs["Cache-Control"].([]any)[0].(string); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}

	// Verify disallowed query params were stripped
	for _, entry := range recorded {
		if strings.Contains(entry, "dropme") || strings.Contains(entry, "ignored") {
			t.Fatalf("disallowed query param leaked to sidecar: %s", entry)
		}
	}
}

func TestManagementAutoImportRoutes(t *testing.T) {
	const sidecarKey = "auto-secret"
	fakeJPEG := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/admin/auto-import/parse":
			_, _ = w.Write([]byte(`{"count":1,"items":[{"line":1,"email":"a@b.com","has_2fa":true}],"errors":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/auto-import/start":
			_, _ = w.Write([]byte(`{"job_id":"job-42","status":"running"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/auto-import/latest":
			_, _ = w.Write([]byte(`{"job":{"job_id":"job-42","status":"running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/auto-import/status/job-42":
			_, _ = w.Write([]byte(`{"job_id":"job-42","status":"running","current_index":0}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/auto-import/screenshot/job-42/0":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPEG)
		case r.Method == http.MethodPost && r.URL.Path == "/admin/auto-import/resume/job-42":
			_, _ = w.Write([]byte(`{"job_id":"job-42","status":"running"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/auto-import/skip/job-42":
			_, _ = w.Write([]byte(`{"job_id":"job-42","status":"running"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/auto-import/cancel/job-42":
			_, _ = w.Write([]byte(`{"job_id":"job-42","status":"cancelled"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	const base = "/v0/management/plugins/muse2api"

	code, _, body := mgmtCall(t, rt, http.MethodPost, base+"/auto-import/parse", nil, nil, []byte(`{"lines":"a@b.com|pw|JBSWY3DPEHPK3PXP"}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"a@b.com"`) {
		t.Fatalf("parse failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/auto-import/start", nil, nil, []byte(`{"lines":"a@b.com|pw|JBSWY3DPEHPK3PXP"}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"job-42"`) {
		t.Fatalf("start failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodGet, base+"/auto-import/latest", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"job-42"`) {
		t.Fatalf("latest failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodGet, base+"/auto-import/status", url.Values{"job_id": {"job-42"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"current_index":0`) {
		t.Fatalf("status failed: %d %s", code, string(body))
	}

	code, hdrs, jpegBytes := mgmtCall(t, rt, http.MethodGet, base+"/auto-import/screenshot", url.Values{"job_id": {"job-42"}, "index": {"0"}}, nil, nil)
	if code != http.StatusOK || !bytes.Equal(jpegBytes, fakeJPEG) {
		t.Fatalf("screenshot failed: code=%d bytes=%x", code, jpegBytes)
	}
	if hdrs["Content-Type"].([]any)[0] != "image/jpeg" || hdrs["Cache-Control"].([]any)[0] != "no-store" {
		t.Fatalf("unexpected screenshot headers: %+v", hdrs)
	}

	// Invalid screenshot indices must return 400
	for _, badIdx := range []string{"", "-1", "+0", "abc", "1.5", "0/1", " 0"} {
		code, _, _ = mgmtCall(t, rt, http.MethodGet, base+"/auto-import/screenshot", url.Values{"job_id": {"job-42"}, "index": {badIdx}}, nil, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad index %q, got %d", badIdx, code)
		}
	}

	for _, action := range []string{"resume", "skip", "cancel"} {
		code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/auto-import/"+action, url.Values{"job_id": {"job-42"}}, nil, nil)
		if code != http.StatusOK || !strings.Contains(string(body), `"job-42"`) {
			t.Fatalf("auto-import/%s failed: %d %s", action, code, string(body))
		}
	}
}

func TestManagementProxiesQueueTasksAndUpdate(t *testing.T) {
	const sidecarKey = "proxy-secret"
	var lastTasksQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/proxies":
			_, _ = w.Write([]byte(`{"proxies":[{"id":"p-1","kind":"wireguard"}],"wiremux_available":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/proxies":
			_, _ = w.Write([]byte(`{"added":[{"id":"p-2"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/proxies/wireguard":
			_, _ = w.Write([]byte(`{"added":[{"id":"p-wg1","kind":"wireguard"}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/admin/proxies/p-1":
			_, _ = w.Write([]byte(`{"id":"p-1","enabled":true}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/proxies/p-1":
			_, _ = w.Write([]byte(`{"deleted":true,"force":"` + r.URL.Query().Get("force") + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/proxies/p-1/test":
			_, _ = w.Write([]byte(`{"ok":true,"auto_disable":"` + r.URL.Query().Get("auto_disable") + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/proxies/test-all":
			_, _ = w.Write([]byte(`{"ok":true,"tested":2,"auto_disable":"` + r.URL.Query().Get("auto_disable") + `"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/admin/proxies/settings":
			_, _ = w.Write([]byte(`{"max_accounts_per_proxy":3}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/proxies/auto-assign":
			_, _ = w.Write([]byte(`{"ok":true,"assigned_count":2}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/generation-queue":
			_, _ = w.Write([]byte(`{"queue_timeout":3600}`))
		case r.Method == http.MethodPut && r.URL.Path == "/admin/generation-queue":
			_, _ = w.Write([]byte(`{"queue_timeout":1800}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/tasks":
			lastTasksQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"tasks":[{"id":"t-1","kind":"image","status":"done"}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/tasks/t-1":
			_, _ = w.Write([]byte(`{"deleted":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/tasks/clear":
			_, _ = w.Write([]byte(`{"removed":5}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/update/check":
			_, _ = w.Write([]byte(`{"current":"2.1.3","force":"` + r.URL.Query().Get("force") + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	const base = "/v0/management/plugins/muse2api"

	code, _, body := mgmtCall(t, rt, http.MethodGet, base+"/proxies", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"wiremux_available":true`) {
		t.Fatalf("GET /proxies failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/proxies", nil, nil, []byte(`{"server":"socks5://1.2.3.4:1080"}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"p-2"`) {
		t.Fatalf("POST /proxies failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/proxies/wireguard", nil, nil, []byte(`{"name":"us-1","config":"[Interface]\nPrivateKey=x"}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"p-wg1"`) {
		t.Fatalf("POST /proxies/wireguard failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPatch, base+"/proxies", url.Values{"id": {"p-1"}}, nil, []byte(`{"enabled":true}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"enabled":true`) {
		t.Fatalf("PATCH /proxies failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodDelete, base+"/proxies", url.Values{"id": {"p-1"}, "force": {"true"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"force":"true"`) {
		t.Fatalf("DELETE /proxies failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/proxies/test", url.Values{"id": {"p-1"}, "auto_disable": {"true"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"auto_disable":"true"`) {
		t.Fatalf("POST /proxies/test failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/proxies/test-all", url.Values{"auto_disable": {"false"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"auto_disable":"false"`) {
		t.Fatalf("POST /proxies/test-all failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPut, base+"/proxies/settings", nil, nil, []byte(`{"max_accounts_per_proxy":3}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"max_accounts_per_proxy":3`) {
		t.Fatalf("PUT /proxies/settings failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/proxies/auto-assign", nil, nil, []byte(`{"only_unassigned":true}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"assigned_count":2`) {
		t.Fatalf("POST /proxies/auto-assign failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodGet, base+"/generation-queue", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"queue_timeout":3600`) {
		t.Fatalf("GET /generation-queue failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPut, base+"/generation-queue", nil, nil, []byte(`{"queue_timeout":1800}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"queue_timeout":1800`) {
		t.Fatalf("PUT /generation-queue failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodGet, base+"/tasks", url.Values{"limit": {"25"}, "status": {"done"}, "kind": {"image"}, "extra": {"drop"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"t-1"`) {
		t.Fatalf("GET /tasks failed: %d %s", code, string(body))
	}
	if !strings.Contains(lastTasksQuery, "limit=25") || !strings.Contains(lastTasksQuery, "status=done") || !strings.Contains(lastTasksQuery, "kind=image") || strings.Contains(lastTasksQuery, "extra") {
		t.Fatalf("unexpected forwarded /tasks query: %q", lastTasksQuery)
	}

	code, _, body = mgmtCall(t, rt, http.MethodDelete, base+"/tasks", url.Values{"id": {"t-1"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"deleted":true`) {
		t.Fatalf("DELETE /tasks failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodPost, base+"/tasks/clear", nil, nil, []byte(`{"keep":0}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"removed":5`) {
		t.Fatalf("POST /tasks/clear failed: %d %s", code, string(body))
	}

	code, _, body = mgmtCall(t, rt, http.MethodGet, base+"/update/check", url.Values{"force": {"true"}}, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"force":"true"`) {
		t.Fatalf("GET /update/check failed: %d %s", code, string(body))
	}
}

func TestManagementStatelessTestBench(t *testing.T) {
	const sidecarKey = "bench-secret"
	var (
		mu             sync.Mutex
		lastChatReq    map[string]any
		lastChatToolTP string
		lastImgReq     map[string]any
		deletedMedia   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(raw, &lastChatReq)
			lastChatToolTP = r.Header.Get("X-Muse2api-Tool-Protocol")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
		case "/v1/images/generations":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(raw, &lastImgReq)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"created":1700000000,"data":[{"url":"http://muse2api:18610/v1/media/bench1.png","b64_json":"iVBORw0KGgo=","kind":"image"}]}`))
		case "/admin/media/bench1.png":
			if r.Method != http.MethodDelete {
				http.Error(w, `{"detail":"method not allowed"}`, http.StatusMethodNotAllowed)
				return
			}
			mu.Lock()
			deletedMedia = append(deletedMedia, "bench1.png")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\nmodel_prefix: muse\ntool_protocol: true\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	const base = "/v0/management/plugins/muse2api"

	// 1. Chat test bench: strips prefix, forces stream=false, defaults X-Muse2api-Tool-Protocol from cfg
	code, _, chatBody := mgmtCall(t, rt, http.MethodPost, base+"/test/chat", nil, nil, []byte(`{"model":"muse/muse-spark","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if code != http.StatusOK || !strings.Contains(string(chatBody), `"OK"`) {
		t.Fatalf("POST /test/chat failed: %d %s", code, string(chatBody))
	}
	if lastChatReq["model"] != "muse-spark" || lastChatReq["stream"] != false || lastChatToolTP != "1" {
		t.Fatalf("unexpected chat upstream request: req=%+v tool_protocol=%q", lastChatReq, lastChatToolTP)
	}

	// Explicit header override on X-Muse2api-Tool-Protocol
	code, _, _ = mgmtCall(t, rt, http.MethodPost, base+"/test/chat", nil, http.Header{"X-Muse2api-Tool-Protocol": {"0"}}, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	if code != http.StatusOK || lastChatToolTP != "0" || lastChatReq["model"] != "muse-spark" {
		t.Fatalf("expected X-Muse2api-Tool-Protocol override=0 and default model=muse-spark: code=%d tp=%q req=%+v", code, lastChatToolTP, lastChatReq)
	}

	// 2. Image test bench: strips prefix, forces response_format=b64_json & sync, strips url, deletes sidecar media immediately
	code, _, imgBody := mgmtCall(t, rt, http.MethodPost, base+"/test/image", nil, nil, []byte(`{"model":"muse/muse-image-2.0","prompt":"a cube","response_format":"url","async":true}`))
	if code != http.StatusOK {
		t.Fatalf("POST /test/image failed: %d %s", code, string(imgBody))
	}
	if lastImgReq["model"] != "muse-image-2.0" || lastImgReq["response_format"] != "b64_json" {
		t.Fatalf("unexpected image upstream request: %+v", lastImgReq)
	}
	if _, hasAsync := lastImgReq["async"]; hasAsync {
		t.Fatalf("expected async field stripped on /test/image, got %+v", lastImgReq)
	}
	if strings.Contains(string(imgBody), "/v1/media/") || strings.Contains(string(imgBody), `"url"`) {
		t.Fatalf("expected internal url stripped from stateless /test/image response, got: %s", string(imgBody))
	}
	if !strings.Contains(string(imgBody), `"b64_json":"iVBORw0KGgo="`) {
		t.Fatalf("expected b64_json preserved in /test/image response, got: %s", string(imgBody))
	}
	if len(deletedMedia) != 1 || deletedMedia[0] != "bench1.png" {
		t.Fatalf("expected immediate DELETE /admin/media/bench1.png, got %v", deletedMedia)
	}
}

func TestValidateResourceIDAndExcludedRoutes(t *testing.T) {
	badIDs := []string{
		"",
		".",
		"..",
		"a/../b",
		"a/b",
		`a\b`,
		"a b",
		" acc",
		"acc\t1",
		"acc\n1",
		"acc?x=1",
		"acc#frag",
		"acc%2fb",
		strings.Repeat("a", 257),
	}
	for _, id := range badIDs {
		if _, err := validateResourceID(id); err == nil {
			t.Fatalf("expected validateResourceID(%q) to fail", id)
		}
	}

	goodIDs := []string{"acc-1", "user_01.test", "550e8400-e29b-41d4-a716-446655440000"}
	for _, id := range goodIDs {
		if escaped, err := validateResourceID(id); err != nil || escaped == "" {
			t.Fatalf("expected validateResourceID(%q) to succeed, got %q err=%v", id, escaped, err)
		}
	}

	rt := newRuntime()
	defer rt.stop()
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: http://127.0.0.1:1\napi_key: super-secret\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	const base = "/v0/management/plugins/muse2api"

	// Invalid IDs on parameterized routes return 400 without hitting sidecar
	code, _, _ := mgmtCall(t, rt, http.MethodDelete, base+"/accounts", url.Values{"id": {"../etc"}}, nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal id, got %d", code)
	}

	// Unreachable sidecar status must never leak api_key or base_url
	code, _, statusBody := mgmtCall(t, rt, http.MethodGet, base+"/status", nil, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(statusBody), `"sidecar_ok":false`) {
		t.Fatalf("expected 200 with sidecar_ok=false when unreachable: %d %s", code, string(statusBody))
	}
	if strings.Contains(string(statusBody), "super-secret") || strings.Contains(string(statusBody), "127.0.0.1:1") {
		t.Fatalf("status error leaked api_key or base_url: %s", string(statusBody))
	}

	// Explicitly excluded routes must return 404
	excluded := []struct {
		method string
		path   string
	}{
		{http.MethodGet, base + "/media"},
		{http.MethodDelete, base + "/media"},
		{http.MethodGet, base + "/tunnel"},
		{http.MethodPost, base + "/tunnel/start"},
		{http.MethodGet, base + "/cli-tools"},
		{http.MethodGet, base + "/apikey"},
		{http.MethodPost, base + "/apikey/rotate"},
		{http.MethodPost, base + "/auth/login"},
		{http.MethodPost, base + "/update/upgrade"},
		{http.MethodPost, base + "/repo/pull"},
	}
	for _, tc := range excluded {
		code, _, _ = mgmtCall(t, rt, tc.method, tc.path, nil, nil, nil)
		if code != http.StatusNotFound {
			t.Fatalf("expected 404 for excluded route %s %s, got %d", tc.method, tc.path, code)
		}
	}
}

func TestManagementMCPInlineImageArtifactAndPublicURLRewrite(t *testing.T) {
	const sidecarKey = "mcp-secret"
	// Minimal valid 1x1 PNG header bytes and MP4 ftyp header bytes
	fakePNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	fakeMP4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}

	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), "muse_generate_image") {
				inner := `{"created":1700000000,"data":[{"url":"http://muse2api:18610/v1/media/gen1.png","kind":"image","bytes":12}]}`
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      10,
					"result": map[string]any{
						"content": []any{map[string]any{"type": "text", "text": inner}},
						"isError": false,
					},
				})
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(resp)
				return
			}
			if strings.Contains(string(b), "muse_generate_video") {
				inner := `{"url":"http://muse2api:18610/v1/media/clip1.mp4","filename":"clip1.mp4","kind":"video","duration":10,"bytes":12}`
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      11,
					"result": map[string]any{
						"content": []any{map[string]any{"type": "text", "text": inner}},
						"isError": false,
					},
				})
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(resp)
				return
			}
			http.NotFound(w, r)
		case "/v1/media/gen1.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(fakePNG)
		case "/v1/media/clip1.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(fakeMP4)
		case "/admin/media/gen1.png", "/admin/media/clip1.mp4":
			if r.Method != http.MethodDelete || r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/admin/media/"))
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	// Stateless mode (default: public_media_url is empty)
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)
	dispatch(rt, "management.register", []byte(`{}`), nil)

	// Verify mcpCallTimeout uses VideoTimeoutSeconds for muse_generate_video
	cfg := rt.getConfig()
	if got := mcpCallTimeout(cfg, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"muse_generate_video","arguments":{"prompt":"cat"}}}`)); got != 1200*time.Second {
		t.Fatalf("expected 1200s timeout for muse_generate_video, got %v", got)
	}
	if got := mcpCallTimeout(cfg, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_muse","arguments":{"prompt":"hi"}}}`)); got != 300*time.Second {
		t.Fatalf("expected 300s timeout for ask_muse, got %v", got)
	}

	// 1. Stateless image tool call -> strips internal URL, appends inline MCP image block, deletes sidecar media
	code, _, imgBody := mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/mcp", nil, nil, []byte(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"muse_generate_image","arguments":{"prompt":"a cat"}}}`))
	if code != http.StatusOK {
		t.Fatalf("MCP image call failed: code=%d", code)
	}
	var rpcImg struct {
		Result struct {
			Content []map[string]any `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(imgBody, &rpcImg); err != nil {
		t.Fatalf("failed to decode MCP image JSON: %v", err)
	}
	if len(rpcImg.Result.Content) != 2 {
		t.Fatalf("expected 2 content blocks (text + inline image), got %d: %s", len(rpcImg.Result.Content), string(imgBody))
	}
	if strings.Contains(rpcImg.Result.Content[0]["text"].(string), "/v1/media/") {
		t.Fatalf("expected internal media URL stripped in stateless mode, got: %v", rpcImg.Result.Content[0]["text"])
	}
	imgBlock := rpcImg.Result.Content[1]
	if imgBlock["type"] != "image" || imgBlock["mimeType"] != "image/png" || imgBlock["data"] != base64.StdEncoding.EncodeToString(fakePNG) {
		t.Fatalf("unexpected inline image block: %+v", imgBlock)
	}

	// 2. Stateless video tool call -> strips internal URL, appends inline MCP resource blob, deletes sidecar media
	code, _, vidBody := mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/mcp", nil, nil, []byte(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"muse_generate_video","arguments":{"prompt":"ocean waves"}}}`))
	if code != http.StatusOK {
		t.Fatalf("MCP video call failed: code=%d", code)
	}
	var rpcVid struct {
		Result struct {
			Content []map[string]any `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(vidBody, &rpcVid); err != nil {
		t.Fatalf("failed to decode MCP video JSON: %v", err)
	}
	if len(rpcVid.Result.Content) != 2 {
		t.Fatalf("expected 2 content blocks (text + inline video resource) in stateless mode, got %d: %s", len(rpcVid.Result.Content), string(vidBody))
	}
	if strings.Contains(rpcVid.Result.Content[0]["text"].(string), "/v1/media/") {
		t.Fatalf("expected internal video URL stripped in stateless mode, got: %v", rpcVid.Result.Content[0]["text"])
	}
	resBlock := rpcVid.Result.Content[1]
	resObj, _ := resBlock["resource"].(map[string]any)
	if resBlock["type"] != "resource" || resObj["mimeType"] != "video/mp4" || resObj["blob"] != base64.StdEncoding.EncodeToString(fakeMP4) {
		t.Fatalf("unexpected inline video resource block: %+v", resBlock)
	}
	if len(deleted) != 2 || deleted[0] != "gen1.png" || deleted[1] != "clip1.mp4" {
		t.Fatalf("expected sidecar media deleted immediately in stateless mode, got %v", deleted)
	}

	// 3. Opt-in public_media_url mode -> rewrites URL and preserves sidecar media (no DELETE)
	deleted = nil
	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + sidecarKey + "\npublic_media_url: https://media.example.com\n"),
	})
	dispatch(rt, "plugin.reconfigure", reconfReq, nil)
	code, _, vidPubBody := mgmtCall(t, rt, http.MethodPost, "/v0/management/plugins/muse2api/mcp", nil, nil, []byte(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"muse_generate_video","arguments":{"prompt":"ocean waves"}}}`))
	if code != http.StatusOK || !strings.Contains(string(vidPubBody), "https://media.example.com/v1/media/clip1.mp4") {
		t.Fatalf("expected rewritten public video URL: code=%d body=%s", code, string(vidPubBody))
	}
	if len(deleted) != 0 {
		t.Fatalf("expected no DELETE when public_media_url is configured, got %v", deleted)
	}
}
