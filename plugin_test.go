package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func decodeEnvelope(t *testing.T, raw []byte) (bool, map[string]any, *rpcError) {
	t.Helper()
	var env struct {
		OK     bool            `json:"ok"`
		Result map[string]any  `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("failed to unmarshal envelope: %v (raw=%s)", err, string(raw))
	}
	return env.OK, env.Result, env.Error
}

func TestPluginRegisterAndModelPrefix(t *testing.T) {
	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: http://127.0.0.1:18610/\napi_key: secret-key\n"),
	})
	ok, res, errObj := decodeEnvelope(t, dispatch(rt, "plugin.register", regReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("plugin.register failed: %+v", errObj)
	}
	if got := uint32(res["schema_version"].(float64)); got != schemaVersion {
		t.Fatalf("expected schema_version %d, got %d", schemaVersion, got)
	}
	caps := res["capabilities"].(map[string]any)
	if caps["auth_provider"] != true || caps["model_provider"] != true || caps["executor"] != true || caps["executor_model_scope"] != "oauth" {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if _, hasRouter := caps["model_router"]; hasRouter {
		t.Fatalf("model_router should not be declared in capabilities: %+v", caps)
	}
	inFmts := caps["executor_input_formats"].([]any)
	hasGemini := false
	for _, f := range inFmts {
		if f == "gemini" {
			hasGemini = true
		}
	}
	if !hasGemini {
		t.Fatalf("expected gemini in executor_input_formats, got %+v", inFmts)
	}

	ok, modelsRes, errObj := decodeEnvelope(t, dispatch(rt, "model.static", nil, nil))
	if !ok || errObj != nil {
		t.Fatalf("model.static failed: %+v", errObj)
	}
	if modelsRes["Provider"] != providerID {
		t.Fatalf("expected provider %q, got %v", providerID, modelsRes["Provider"])
	}
	models := modelsRes["Models"].([]any)
	if len(models) != 3 {
		t.Fatalf("expected 3 models, got %d", len(models))
	}
	first := models[0].(map[string]any)
	if first["ID"] != "muse/muse-spark" {
		t.Fatalf("expected default prefixed model muse/muse-spark, got %v", first["ID"])
	}
	mods := first["SupportedInputModalities"].([]any)
	modSet := map[string]bool{}
	for _, m := range mods {
		modSet[m.(string)] = true
	}
	for _, want := range []string{"text", "image", "audio", "video", "file"} {
		if !modSet[want] {
			t.Fatalf("expected muse-spark SupportedInputModalities to include %q, got %v", want, mods)
		}
	}

	ok, forAuthRes, errObj := decodeEnvelope(t, dispatch(rt, "model.for_auth", nil, nil))
	if !ok || errObj != nil {
		t.Fatalf("model.for_auth failed: %+v", errObj)
	}
	if len(forAuthRes["Models"].([]any)) != 3 {
		t.Fatalf("expected 3 models from model.for_auth")
	}

	// Default ToolProtocol is true, VideoTimeoutSeconds is 1200
	if !rt.getConfig().ToolProtocol {
		t.Fatalf("expected default ToolProtocol=true")
	}
	if rt.getConfig().VideoTimeoutSeconds != defaultVideoTimeout {
		t.Fatalf("expected default VideoTimeoutSeconds=%d, got %d", defaultVideoTimeout, rt.getConfig().VideoTimeoutSeconds)
	}

	// Reconfigure with explicit empty model_prefix -> unprefixed IDs, and disable tool_protocol.
	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("model_prefix: \"\"\ntimeout_seconds: 5\nvideo_timeout_seconds: 9999\ntool_protocol: false\n"),
	})
	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "plugin.reconfigure", reconfReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("plugin.reconfigure failed: %+v", errObj)
	}
	if rt.getConfig().TimeoutSeconds != minTimeoutSec {
		t.Fatalf("expected timeout clamped to %d, got %d", minTimeoutSec, rt.getConfig().TimeoutSeconds)
	}
	if rt.getConfig().VideoTimeoutSeconds != maxTimeoutSec {
		t.Fatalf("expected video_timeout clamped to %d, got %d", maxTimeoutSec, rt.getConfig().VideoTimeoutSeconds)
	}
	if rt.getConfig().ToolProtocol {
		t.Fatalf("expected ToolProtocol=false after reconfigure")
	}

	ok, modelsRes, _ = decodeEnvelope(t, dispatch(rt, "model.register", nil, nil))
	models = modelsRes["Models"].([]any)
	if models[0].(map[string]any)["ID"] != "muse-spark" {
		t.Fatalf("expected unprefixed model muse-spark, got %v", models[0].(map[string]any)["ID"])
	}
}

func TestExecutorIdentifierAndShutdownAndUnknownMethod(t *testing.T) {
	rt := newRuntime()
	ok, res, _ := decodeEnvelope(t, dispatch(rt, "executor.identifier", nil, nil))
	if !ok || res["identifier"] != providerID {
		t.Fatalf("unexpected executor.identifier result: %+v", res)
	}

	ok, _, errObj := decodeEnvelope(t, dispatch(rt, "unknown.method", nil, nil))
	if ok || errObj == nil || errObj.Code != "unknown_method" || errObj.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected unknown_method 400 error, got ok=%v err=%+v", ok, errObj)
	}

	ok, _, _ = decodeEnvelope(t, dispatch(rt, "plugin.shutdown", nil, nil))
	if !ok {
		t.Fatalf("plugin.shutdown should succeed")
	}

	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "model.register", nil, nil))
	if ok || errObj == nil || errObj.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after shutdown, got ok=%v err=%+v", ok, errObj)
	}
}

func TestInvalidConfigRejected(t *testing.T) {
	rt := newRuntime()
	defer rt.stop()

	badReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("admin_url: ftp://invalid.example.com\n"),
	})
	ok, _, errObj := decodeEnvelope(t, dispatch(rt, "plugin.register", badReq, nil))
	if ok || errObj == nil || errObj.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin_url, got ok=%v err=%+v", ok, errObj)
	}
}

func TestModelRoute(t *testing.T) {
	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: http://127.0.0.1:18610\nmodel_prefix: muse\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	cases := []struct {
		name    string
		model   string
		format  string
		handled bool
	}{
		{"spark openai", "muse/muse-spark", "openai", true},
		{"spark responses", "muse/muse-spark", "openai-response", true},
		{"spark claude", "muse/muse-spark", "claude", true},
		{"spark gemini", "muse/muse-spark", "gemini", true},
		{"image1 openai-image", "muse/muse-image", "openai-image", true},
		{"image2 openai-image", "muse/muse-image-2.0", "openai-image", true},
		{"image wrong format", "muse/muse-image", "claude", false},
		{"unrelated model", "cc/claude-haiku-5-5", "openai", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawReq, _ := json.Marshal(map[string]any{
				"RequestedModel": tc.model,
				"SourceFormat":   tc.format,
			})
			ok, res, errObj := decodeEnvelope(t, dispatch(rt, "model.route", rawReq, nil))
			if !ok || errObj != nil {
				t.Fatalf("model.route failed: %+v", errObj)
			}
			if res["Handled"] != tc.handled {
				t.Fatalf("model.route(%s, %s) Handled=%v, want %v", tc.model, tc.format, res["Handled"], tc.handled)
			}
			if tc.handled && res["TargetKind"] != "self" {
				t.Fatalf("expected TargetKind=self, got %v", res["TargetKind"])
			}
		})
	}
}

func TestAuthProviderParseAndRefresh(t *testing.T) {
	rt := newRuntime()
	defer rt.stop()

	ok, idRes, errObj := decodeEnvelope(t, dispatch(rt, "auth.identifier", nil, nil))
	if !ok || errObj != nil || idRes["identifier"] != providerID {
		t.Fatalf("unexpected auth.identifier: ok=%v res=%+v err=%+v", ok, idRes, errObj)
	}

	// Valid muse2api credential JSON
	goodRaw := []byte(`{"type":"muse2api","label":"My Muse","prefix":"custom","disabled":false,"priority":5}`)
	parseReq, _ := json.Marshal(map[string]any{
		"Provider": "muse2api",
		"FileName": "muse2api-sidecar.json",
		"RawJSON":  goodRaw,
	})
	ok, parseRes, errObj := decodeEnvelope(t, dispatch(rt, "auth.parse", parseReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("auth.parse failed: %+v", errObj)
	}
	if parseRes["Handled"] != true {
		t.Fatalf("expected Handled=true, got %+v", parseRes)
	}
	authObj := parseRes["Auth"].(map[string]any)
	if authObj["Provider"] != providerID || authObj["Label"] != "My Muse" || authObj["Prefix"] != "custom" {
		t.Fatalf("unexpected parsed auth: %+v", authObj)
	}
	attrs := authObj["Attributes"].(map[string]any)
	if attrs["auth_kind"] != "oauth" || attrs["priority"] != "5" {
		t.Fatalf("unexpected parsed attributes: %+v", attrs)
	}

	// Other providers must NOT be claimed
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"claude", []byte(`{"type":"claude","access_token":"tok"}`)},
		{"cursor", []byte(`{"type":"cursor","cursor_auth":{"accessToken":"tok"}}`)},
		{"malformed", []byte(`{not-json`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := json.Marshal(map[string]any{
				"FileName": tc.name + ".json",
				"RawJSON":  tc.raw,
			})
			ok, res, errObj := decodeEnvelope(t, dispatch(rt, "auth.parse", req, nil))
			if !ok || errObj != nil {
				t.Fatalf("auth.parse(%s) errored: %+v", tc.name, errObj)
			}
			if res["Handled"] != false {
				t.Fatalf("auth.parse(%s) must return Handled=false, got %+v", tc.name, res)
			}
		})
	}

	// auth.refresh preserves storage & metadata and returns future NextRefreshAfter
	refreshReq, _ := json.Marshal(map[string]any{
		"AuthID":       "muse2api-sidecar.json",
		"AuthProvider": providerID,
		"StorageJSON":  goodRaw,
		"Metadata":     map[string]any{"label": "My Muse"},
		"Attributes":   map[string]string{"auth_kind": "oauth"},
	})
	ok, refRes, errObj := decodeEnvelope(t, dispatch(rt, "auth.refresh", refreshReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("auth.refresh failed: %+v", errObj)
	}
	refAuth := refRes["Auth"].(map[string]any)
	if refAuth["Provider"] != providerID || refRes["NextRefreshAfter"] == "" {
		t.Fatalf("unexpected auth.refresh result: %+v", refRes)
	}
}
