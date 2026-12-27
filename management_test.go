package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestManagementRoutesAndAdminHTML(t *testing.T) {
	const sidecarKey = "sidecar-secret-xyz"

	var lastImport map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","warm_noise_conns":3}`))
		case "/admin/status":
			if r.Header.Get("Authorization") != "Bearer "+sidecarKey {
				http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"active_accounts":2,"total_accounts":4,"browser_running":false}`))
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
				lastImport = doc
				_, _ = w.Write([]byte(`{"status":"imported","id":"acc-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"accounts":[{"id":"acc-1","label":"main","status":"ready"}]}`))
		case "/admin/quota":
			_, _ = w.Write([]byte(`{"checked":2}`))
		case "/admin/accounts/keepalive":
			_, _ = w.Write([]byte(`{"renewed":2}`))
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
	if len(routes) != 9 || len(resources) != 1 {
		t.Fatalf("unexpected routes/resources counts: routes=%d resources=%d", len(routes), len(resources))
	}

	// 0. Models endpoint
	modelsReq, _ := json.Marshal(map[string]any{
		"Method": "GET",
		"Path":   "/v0/management/plugins/muse2api/models",
	})
	ok, modelsRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", modelsReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("models route failed: %+v", errObj)
	}
	modelsBody, _ := base64.StdEncoding.DecodeString(modelsRes["Body"].(string))
	if !strings.Contains(string(modelsBody), `"muse/muse-spark"`) || !strings.Contains(string(modelsBody), `"muse/muse-image-2.0"`) {
		t.Fatalf("expected muse models in /models response, got: %s", string(modelsBody))
	}

	// 1. Resource HTML page (must be strictly static; no config/runtime state leaked)
	htmlReq, _ := json.Marshal(map[string]any{
		"Method": "GET",
		"Path":   "/v0/resource/plugins/muse2api/open",
	})
	ok, htmlRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", htmlReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("resource open failed: %+v", errObj)
	}
	htmlBytes, _ := base64.StdEncoding.DecodeString(htmlRes["Body"].(string))
	htmlStr := string(htmlBytes)
	if !strings.Contains(htmlStr, "Muse2API") {
		t.Fatalf("expected Muse2API title in static HTML")
	}
	if strings.Contains(htmlStr, "https://configured-admin.example.net/admin") {
		t.Fatalf("resource HTML leaked configured admin_url!")
	}
	if strings.Contains(htmlStr, sidecarKey) {
		t.Fatalf("HTML leaked sidecar api_key!")
	}
	headers := htmlRes["Headers"].(map[string]any)
	if headers["Cache-Control"].([]any)[0] != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %+v", headers)
	}

	// 2. Status proxy (authenticated; includes admin_url and model_prefix)
	statusReq, _ := json.Marshal(map[string]any{
		"Method": "GET",
		"Path":   "/v0/management/plugins/muse2api/status",
	})
	ok, statusRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", statusReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("status route failed: %+v", errObj)
	}
	statusBody, _ := base64.StdEncoding.DecodeString(statusRes["Body"].(string))
	if !strings.Contains(string(statusBody), `"ok":true`) {
		t.Fatalf("expected ok:true in status JSON, got: %s", string(statusBody))
	}
	if !strings.Contains(string(statusBody), `"admin_url":"https://configured-admin.example.net/admin"`) {
		t.Fatalf("expected admin_url in authenticated status JSON, got: %s", string(statusBody))
	}
	if !strings.Contains(string(statusBody), `"model_prefix":"muse"`) {
		t.Fatalf("expected model_prefix in authenticated status JSON, got: %s", string(statusBody))
	}
	if strings.Contains(string(statusBody), sidecarKey) {
		t.Fatalf("status JSON leaked sidecar api_key!")
	}

	// 3. Accounts import validation + proxy
	badImport, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/accounts/import",
		"Body":   []byte("not-json"),
	})
	ok, badRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", badImport, nil))
	if !ok || int(badRes["StatusCode"].(float64)) != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid import JSON, got %+v", badRes)
	}

	goodImport, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/accounts/import",
		"Body":   []byte(`{"cookies":{"hatch_sess":"abc"}}`),
	})
	ok, goodRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", goodImport, nil))
	if !ok || int(goodRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for valid import, got %+v", goodRes)
	}

	// 4. Cookie-Editor JSON array normalization
	arrImport, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/accounts/import",
		"Body":   []byte(`[{"name":"hatch_sess","value":"v1","expirationDate":1800630724.5}]`),
	})
	ok, arrRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", arrImport, nil))
	if !ok || int(arrRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for Cookie-Editor array import, got %+v", arrRes)
	}
	if ck, _ := lastImport["cookies"].(map[string]any); ck["hatch_sess"] != "v1" {
		t.Fatalf("expected normalized cookies.hatch_sess=v1, got %+v", lastImport)
	}
	if ex, _ := lastImport["expires"].(map[string]any); ex["hatch_sess"] != float64(1800630724) {
		t.Fatalf("expected normalized expires.hatch_sess=1800630724, got %+v", lastImport)
	}

	// 5. Wrapped Cookie-Editor array with label
	wrappedArr, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/accounts/import",
		"Body":   []byte(`{"label":"acct-1","cookies":[{"name":"hatch_sess","value":"v2"}]}`),
	})
	ok, wArrRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", wrappedArr, nil))
	if !ok || int(wArrRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for wrapped array import, got %+v", wArrRes)
	}
	if lastImport["label"] != "acct-1" || lastImport["cookies"].(map[string]any)["hatch_sess"] != "v2" {
		t.Fatalf("unexpected wrapped array normalization: %+v", lastImport)
	}

	// 6. Wrapped raw Cookie header string
	wrappedStr, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/accounts/import",
		"Body":   []byte(`{"label":"acct-2","cookies":"hatch_sess=v3; dpr=2"}`),
	})
	ok, wStrRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", wrappedStr, nil))
	if !ok || int(wStrRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for wrapped cookie_header import, got %+v", wStrRes)
	}
	if lastImport["label"] != "acct-2" || lastImport["cookie_header"] != "hatch_sess=v3; dpr=2" {
		t.Fatalf("unexpected wrapped string normalization: %+v", lastImport)
	}

	// 7. MCP proxy (200 JSON-RPC + 202 empty notification)
	mcpReq, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/mcp",
		"Body":   []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`),
	})
	ok, mcpRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", mcpReq, nil))
	if !ok || errObj != nil || int(mcpRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for MCP proxy, got ok=%v err=%+v res=%+v", ok, errObj, mcpRes)
	}
	mcpBody, _ := base64.StdEncoding.DecodeString(mcpRes["Body"].(string))
	if !strings.Contains(string(mcpBody), `"muse_chat"`) {
		t.Fatalf("expected muse_chat in MCP response, got: %s", string(mcpBody))
	}

	mcpNotifReq, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/mcp",
		"Body":   []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`),
	})
	ok, mcpNotifRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", mcpNotifReq, nil))
	if !ok || errObj != nil || int(mcpNotifRes["StatusCode"].(float64)) != http.StatusAccepted {
		t.Fatalf("expected 202 for MCP notification, got ok=%v err=%+v res=%+v", ok, errObj, mcpNotifRes)
	}

	// 8. Live runtime settings GET & PUT proxy (muse2api v2.0.7+)
	getSettingsReq, _ := json.Marshal(map[string]any{
		"Method": "GET",
		"Path":   "/v0/management/plugins/muse2api/runtime-settings",
	})
	ok, getSettingsRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", getSettingsReq, nil))
	if !ok || errObj != nil || int(getSettingsRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for GET runtime-settings, got ok=%v err=%+v res=%+v", ok, errObj, getSettingsRes)
	}
	settingsBody, _ := base64.StdEncoding.DecodeString(getSettingsRes["Body"].(string))
	if !strings.Contains(string(settingsBody), `"rtk_compress_enabled":true`) {
		t.Fatalf("unexpected GET runtime-settings body: %s", string(settingsBody))
	}

	putSettingsReq, _ := json.Marshal(map[string]any{
		"Method": "PUT",
		"Path":   "/v0/management/plugins/muse2api/runtime-settings",
		"Body":   []byte(`{"max_concurrency":32,"rtk_compress_enabled":true}`),
	})
	ok, putSettingsRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", putSettingsReq, nil))
	if !ok || errObj != nil || int(putSettingsRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("expected 200 for PUT runtime-settings, got ok=%v err=%+v res=%+v", ok, errObj, putSettingsRes)
	}
	putBody, _ := base64.StdEncoding.DecodeString(putSettingsRes["Body"].(string))
	if !strings.Contains(string(putBody), `"max_concurrency":32`) {
		t.Fatalf("unexpected PUT runtime-settings body: %s", string(putBody))
	}

	badSettingsReq, _ := json.Marshal(map[string]any{
		"Method": "PUT",
		"Path":   "/v0/management/plugins/muse2api/runtime-settings",
		"Body":   []byte(`["not-an-object"]`),
	})
	ok, badSettingsRes, _ := decodeEnvelope(t, dispatch(rt, "management.handle", badSettingsReq, nil))
	if !ok || int(badSettingsRes["StatusCode"].(float64)) != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid PUT runtime-settings, got %+v", badSettingsRes)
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
	imgReq, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/mcp",
		"Body":   []byte(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"muse_generate_image","arguments":{"prompt":"a cat"}}}`),
	})
	ok, imgRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", imgReq, nil))
	if !ok || errObj != nil || int(imgRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("MCP image call failed: ok=%v err=%+v res=%+v", ok, errObj, imgRes)
	}
	imgBody, _ := base64.StdEncoding.DecodeString(imgRes["Body"].(string))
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
	vidReq, _ := json.Marshal(map[string]any{
		"Method": "POST",
		"Path":   "/v0/management/plugins/muse2api/mcp",
		"Body":   []byte(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"muse_generate_video","arguments":{"prompt":"ocean waves"}}}`),
	})
	ok, vidRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", vidReq, nil))
	if !ok || errObj != nil || int(vidRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("MCP video call failed: ok=%v err=%+v res=%+v", ok, errObj, vidRes)
	}
	vidBody, _ := base64.StdEncoding.DecodeString(vidRes["Body"].(string))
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
	ok, vidPubRes, errObj := decodeEnvelope(t, dispatch(rt, "management.handle", vidReq, nil))
	if !ok || errObj != nil || int(vidPubRes["StatusCode"].(float64)) != http.StatusOK {
		t.Fatalf("MCP public video call failed: ok=%v err=%+v res=%+v", ok, errObj, vidPubRes)
	}
	vidPubBody, _ := base64.StdEncoding.DecodeString(vidPubRes["Body"].(string))
	if !strings.Contains(string(vidPubBody), "https://media.example.com/v1/media/clip1.mp4") {
		t.Fatalf("expected rewritten public video URL, got: %s", string(vidPubBody))
	}
	if len(deleted) != 0 {
		t.Fatalf("expected no DELETE when public_media_url is configured, got %v", deleted)
	}
}
