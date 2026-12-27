package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

//go:embed assets/admin.html
var adminHTML string

var adminTemplate = template.Must(template.New("admin").Parse(adminHTML))

const (
	mgmtTimeout            = 10 * time.Second
	mediaFetchTimeout      = 60 * time.Second
	mediaDeleteTimeout     = 5 * time.Second
	maxImportBodyBytes     = 2 << 20
	maxMgmtResponseBytes   = 8 << 20
	maxMCPInlineImageBytes = 12 << 20
	maxMCPInlineTotalBytes = 36 << 20
	maxMCPInlineImages     = 4
)

func (p *pluginRuntime) registerManagement(req rpcRequest) any {
	base := strings.TrimRight(strings.TrimSpace(req.BasePath), "/")
	if base == "" {
		base = "/v0/management"
	}
	resource := strings.TrimRight(strings.TrimSpace(req.ResourceBasePath), "/")
	if resource == "" {
		resource = "/v0/resource/plugins/" + pluginID
	}

	p.mu.Lock()
	p.managementBase = base
	p.resourceBase = resource
	p.mu.Unlock()

	pluginMgmtBase := base + "/plugins/" + pluginID
	return map[string]any{
		"resources": []any{
			map[string]any{
				"Path":        resource + "/open",
				"Menu":        "Muse2API",
				"Description": "Muse2API Account Pool & Admin",
			},
		},
		"routes": []any{
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/status", "Description": "Muse2API sidecar health and pool status"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/models", "Description": "List Muse2API registered models"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/accounts", "Description": "List Muse2API accounts"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/import", "Description": "Import a Muse2API account cookie"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/quota/refresh", "Description": "Refresh Muse2API account quotas"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/keepalive", "Description": "Run Muse2API account keepalive"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/runtime-settings", "Description": "Read Muse2API live runtime settings"},
			map[string]any{"Method": http.MethodPut, "Path": pluginMgmtBase + "/runtime-settings", "Description": "Update Muse2API live runtime settings"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/mcp", "Description": "Proxy MCP Streamable HTTP JSON-RPC 2.0 requests to muse2api /mcp"},
		},
	}
}

func managementResponse(status int, contentType string, body []byte) map[string]any {
	return map[string]any{
		"StatusCode": status,
		"Headers": http.Header{
			"Content-Type":           {contentType},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
			"Referrer-Policy":        {"no-referrer"},
		},
		"Body": body,
	}
}

func managementJSON(status int, v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(`{"error":"failed to encode response"}`)
		status = http.StatusInternalServerError
	}
	return managementResponse(status, "application/json", raw)
}

func (p *pluginRuntime) handleManagement(req rpcRequest) (any, error) {
	p.mu.RLock()
	base, resource := p.managementBase, p.resourceBase
	p.mu.RUnlock()

	if base == "" || resource == "" {
		return nil, failure(http.StatusServiceUnavailable, "muse2api management routes are not registered")
	}

	cfg := p.getConfig()
	pluginMgmtBase := base + "/plugins/" + pluginID
	resourceOpenPath := resource + "/open"

	if req.Method == http.MethodGet && req.Path == resourceOpenPath {
		var body bytes.Buffer
		data := map[string]string{
			"StatusEndpoint":    pluginMgmtBase + "/status",
			"ModelsEndpoint":    pluginMgmtBase + "/models",
			"AccountsEndpoint":  pluginMgmtBase + "/accounts",
			"ImportEndpoint":    pluginMgmtBase + "/accounts/import",
			"QuotaEndpoint":     pluginMgmtBase + "/quota/refresh",
			"KeepaliveEndpoint": pluginMgmtBase + "/keepalive",
			"Version":           pluginVersion,
		}
		if err := adminTemplate.Execute(&body, data); err != nil {
			return nil, failure(http.StatusInternalServerError, "failed to render admin page: %v", err)
		}
		return managementResponse(http.StatusOK, "text/html; charset=utf-8", body.Bytes()), nil
	}

	switch {
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/status":
		return p.handleManagementStatus(cfg), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/models":
		return managementJSON(http.StatusOK, map[string]any{
			"provider":     providerID,
			"model_prefix": cfg.ModelPrefix,
			"models":       p.modelCatalog(),
		}), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/accounts":
		return p.proxyManagementJSON(cfg, http.MethodGet, "/admin/accounts", req.Query, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/import":
		if len(req.Body) > maxImportBodyBytes {
			return managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "Import payload too large"}), nil
		}
		normalizedBody, errNorm := normalizeAccountImportPayload(req.Body)
		if errNorm != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": errNorm.Error()}), nil
		}
		return p.proxyManagementJSON(cfg, http.MethodPost, "/admin/accounts", nil, normalizedBody), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/quota/refresh":
		return p.proxyManagementJSON(cfg, http.MethodPost, "/admin/quota", nil, req.Body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/keepalive":
		return p.proxyManagementJSON(cfg, http.MethodPost, "/admin/accounts/keepalive", nil, req.Body), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/runtime-settings":
		return p.proxyManagementJSON(cfg, http.MethodGet, "/admin/runtime-settings", nil, nil), nil
	case req.Method == http.MethodPut && req.Path == pluginMgmtBase+"/runtime-settings":
		if len(req.Body) > maxImportBodyBytes {
			return managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "Runtime settings payload too large"}), nil
		}
		trimmed := bytes.TrimSpace(req.Body)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": "Runtime settings body must be a valid JSON object"}), nil
		}
		return p.proxyManagementJSON(cfg, http.MethodPut, "/admin/runtime-settings", nil, trimmed), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/mcp":
		return p.proxyManagementMCP(cfg, req.Body), nil
	default:
		return managementJSON(http.StatusNotFound, map[string]any{"error": "Not found"}), nil
	}
}

func (p *pluginRuntime) handleManagementStatus(cfg pluginConfig) map[string]any {
	out := map[string]any{
		"ok":                  false,
		"base_url_configured": cfg.BaseURL != "",
		"admin_url":           cfg.AdminURL,
		"model_prefix":        cfg.ModelPrefix,
		"version":             pluginVersion,
	}

	healthCode, healthBody, healthErr := p.callSidecar(cfg, http.MethodGet, "/healthz", nil)
	if healthErr != nil {
		out["error"] = healthErr.Error()
		return managementJSON(http.StatusOK, out)
	}
	var healthJSON any
	if json.Unmarshal(healthBody, &healthJSON) == nil {
		out["health"] = healthJSON
	}
	if healthCode >= 400 {
		out["error"] = "Sidecar healthz returned HTTP " + httpStatusText(healthCode)
		return managementJSON(http.StatusOK, out)
	}

	statusCode, statusBody, statusErr := p.callSidecar(cfg, http.MethodGet, "/admin/status", nil)
	if statusErr != nil {
		out["error"] = statusErr.Error()
		return managementJSON(http.StatusOK, out)
	}
	var statusJSON any
	if json.Unmarshal(statusBody, &statusJSON) == nil {
		out["status"] = statusJSON
	}
	if statusCode >= 400 {
		out["error"] = extractUpstreamErrorMessage(statusBody)
		if out["error"] == "" {
			out["error"] = "Sidecar /admin/status returned HTTP " + httpStatusText(statusCode)
		}
		return managementJSON(http.StatusOK, out)
	}

	out["ok"] = true
	return managementJSON(http.StatusOK, out)
}

func (p *pluginRuntime) proxyManagementJSON(cfg pluginConfig, method, sidecarPath string, query url.Values, body []byte) map[string]any {
	targetPath := sidecarPath
	if len(query) > 0 {
		filtered := url.Values{}
		for _, k := range []string{"limit", "offset"} {
			if v := strings.TrimSpace(query.Get(k)); v != "" {
				filtered.Set(k, v)
			}
		}
		if encoded := filtered.Encode(); encoded != "" {
			targetPath += "?" + encoded
		}
	}

	code, respBody, err := p.callSidecar(cfg, method, targetPath, body)
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
	if len(bytes.TrimSpace(respBody)) == 0 || !json.Valid(respBody) {
		msg := extractUpstreamErrorMessage(respBody)
		if msg == "" {
			msg = "Sidecar returned non-JSON response"
		}
		return managementJSON(code, map[string]any{"error": msg})
	}
	return managementResponse(code, "application/json", respBody)
}

func (p *pluginRuntime) callSidecar(cfg pluginConfig, method, pathWithQuery string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(p.ctx, mgmtTimeout)
	defer cancel()

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.BaseURL+pathWithQuery, bodyReader)
	if err != nil {
		return 0, nil, failure(http.StatusBadRequest, "invalid sidecar request: %v", err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, nil, failure(http.StatusBadGateway, "failed to reach muse2api sidecar: %v", sanitizeErr(err, cfg.APIKey))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxMgmtResponseBytes+1))
	if err != nil {
		return 0, nil, failure(http.StatusBadGateway, "failed to read muse2api response: %v", sanitizeErr(err, cfg.APIKey))
	}
	if len(respBody) > maxMgmtResponseBytes {
		return 0, nil, failure(http.StatusBadGateway, "muse2api management response exceeded size limit")
	}
	return resp.StatusCode, respBody, nil
}

func mcpCallTimeout(cfg pluginConfig, body []byte) time.Duration {
	timeoutSec := cfg.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultTimeoutSec
	}
	var rpc struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &rpc) == nil && rpc.Method == "tools/call" && rpc.Params.Name == "muse_generate_video" {
		vSec := cfg.VideoTimeoutSeconds
		if vSec <= 0 {
			vSec = defaultVideoTimeout
		}
		if vSec > timeoutSec {
			timeoutSec = vSec
		}
	}
	return time.Duration(timeoutSec) * time.Second
}

func (p *pluginRuntime) proxyManagementMCP(cfg pluginConfig, body []byte) map[string]any {
	if len(body) > maxWireBytes {
		return managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "MCP request payload exceeds size limit"})
	}
	ctx, cancel := context.WithTimeout(p.ctx, mcpCallTimeout(cfg, body))
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/mcp", bytes.NewReader(body))
	if err != nil {
		return managementJSON(http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("invalid MCP request: %v", err)})
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("failed to reach muse2api sidecar: %v", sanitizeErr(err, cfg.APIKey))})
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("failed to read muse2api MCP response: %v", sanitizeErr(err, cfg.APIKey))})
	}
	if len(respBody) > maxWireBytes {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": "muse2api MCP response exceeded size limit"})
	}
	if resp.StatusCode == http.StatusAccepted && len(bytes.TrimSpace(respBody)) == 0 {
		return managementResponse(http.StatusAccepted, "application/json", nil)
	}
	if len(bytes.TrimSpace(respBody)) == 0 || !json.Valid(respBody) {
		msg := extractUpstreamErrorMessage(respBody)
		if msg == "" {
			msg = "Sidecar /mcp returned non-JSON response"
		}
		return managementJSON(resp.StatusCode, map[string]any{"error": msg})
	}
	if resp.StatusCode == http.StatusOK {
		respBody = p.enrichMCPMediaResponse(cfg, respBody)
	}
	return managementResponse(resp.StatusCode, "application/json", respBody)
}

func extractMediaFilename(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	mediaPath := ""
	if strings.HasPrefix(trimmed, "/v1/media/") {
		mediaPath = trimmed
	} else if u, err := url.Parse(trimmed); err == nil && strings.HasPrefix(u.Path, "/v1/media/") {
		mediaPath = u.Path
	}
	if mediaPath == "" {
		return ""
	}
	name := strings.TrimPrefix(mediaPath, "/v1/media/")
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return ""
	}
	return name
}

func isImageMediaFilename(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

func (p *pluginRuntime) fetchSidecarMediaInline(cfg pluginConfig, filename string, maxBytes int64, requireImage bool) (string, string, bool) {
	if maxBytes <= 0 {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(p.ctx, mediaFetchTimeout)
	defer cancel()

	target := cfg.BaseURL + "/v1/media/" + url.PathEscape(filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", "", false
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", false
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > maxBytes {
		return "", "", false
	}

	mimeType := ""
	if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err == nil {
			mimeType = strings.ToLower(strings.TrimSpace(mt))
		}
	}
	if mimeType == "" || mimeType == "application/octet-stream" {
		if extMime := strings.ToLower(mime.TypeByExtension(path.Ext(filename))); extMime != "" {
			if mt, _, err := mime.ParseMediaType(extMime); err == nil {
				mimeType = mt
			}
		}
	}
	if mimeType == "" || mimeType == "application/octet-stream" {
		detected := strings.ToLower(http.DetectContentType(raw))
		if mt, _, err := mime.ParseMediaType(detected); err == nil && mt != "" {
			mimeType = mt
		}
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if requireImage && !strings.HasPrefix(mimeType, "image/") {
		return "", "", false
	}

	return base64.StdEncoding.EncodeToString(raw), mimeType, true
}

func (p *pluginRuntime) deleteSidecarMedia(cfg pluginConfig, filename string) {
	if filename == "" {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, mediaDeleteTimeout)
	defer cancel()

	target := cfg.BaseURL + "/admin/media/" + url.PathEscape(filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (p *pluginRuntime) enrichMCPMediaResponse(cfg pluginConfig, respBody []byte) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(respBody, &envelope); err != nil || envelope == nil {
		return respBody
	}
	result, ok := envelope["result"].(map[string]any)
	if !ok || result == nil {
		return respBody
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return respBody
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		return respBody
	}

	stateless := cfg.PublicMediaURL == ""
	modified := false
	var extraBlocks []any
	var cleanupFiles []string
	inlinedImages := 0
	var remainingBytes int64 = maxMCPInlineTotalBytes

	for _, rawBlock := range content {
		block, ok := rawBlock.(map[string]any)
		if !ok || block["type"] != "text" {
			continue
		}
		text, _ := block["text"].(string)
		trimmed := strings.TrimSpace(text)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(trimmed), &doc); err != nil || doc == nil {
			continue
		}

		docChanged := false
		// Case 1: Image generation/edit response {"created": ..., "data": [{"url": ..., "kind": "image"}]}
		if items, ok := doc["data"].([]any); ok {
			for _, rawItem := range items {
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				u, _ := item["url"].(string)
				fname := extractMediaFilename(u)
				if fname == "" {
					continue
				}
				if stateless {
					delete(item, "url")
					docChanged = true
					cleanupFiles = append(cleanupFiles, fname)
				} else {
					rewritten := cfg.PublicMediaURL + "/v1/media/" + fname
					if rewritten != u {
						item["url"] = rewritten
						docChanged = true
					}
				}
				kind, _ := item["kind"].(string)
				if inlinedImages < maxMCPInlineImages && remainingBytes > 0 && (strings.EqualFold(kind, "image") || (kind == "" && isImageMediaFilename(fname))) {
					capBytes := int64(maxMCPInlineImageBytes)
					if remainingBytes < capBytes {
						capBytes = remainingBytes
					}
					if b64, mimeType, ok := p.fetchSidecarMediaInline(cfg, fname, capBytes, true); ok {
						extraBlocks = append(extraBlocks, map[string]any{
							"type":     "image",
							"data":     b64,
							"mimeType": mimeType,
						})
						inlinedImages++
						remainingBytes -= int64(len(b64) * 3 / 4)
					} else if stateless {
						item["inline_error"] = "failed to inline image artifact within size limit"
						docChanged = true
					}
				}
			}
		}

		// Case 2: Single media object response (e.g. muse_generate_video {"url": ..., "filename": ..., "kind": "video"})
		if u, ok := doc["url"].(string); ok {
			fname := extractMediaFilename(u)
			if fname == "" {
				if fn, ok := doc["filename"].(string); ok {
					fname = extractMediaFilename("/v1/media/" + strings.TrimSpace(fn))
				}
			}
			if fname != "" {
				if stateless {
					delete(doc, "url")
					docChanged = true
					cleanupFiles = append(cleanupFiles, fname)
					if remainingBytes > 0 {
						if b64, mimeType, ok := p.fetchSidecarMediaInline(cfg, fname, remainingBytes, false); ok {
							if strings.HasPrefix(mimeType, "image/") {
								extraBlocks = append(extraBlocks, map[string]any{
									"type":     "image",
									"data":     b64,
									"mimeType": mimeType,
								})
							} else {
								extraBlocks = append(extraBlocks, map[string]any{
									"type": "resource",
									"resource": map[string]any{
										"uri":      "muse2api://media/" + fname,
										"mimeType": mimeType,
										"blob":     b64,
									},
								})
							}
							remainingBytes -= int64(len(b64) * 3 / 4)
						} else {
							doc["inline_error"] = "artifact exceeded inline size limit or could not be read"
							docChanged = true
						}
					}
				} else {
					rewritten := cfg.PublicMediaURL + "/v1/media/" + fname
					if rewritten != u {
						doc["url"] = rewritten
						docChanged = true
					}
				}
			}
		}

		if docChanged {
			if updatedText, err := json.MarshalIndent(doc, "", "  "); err == nil {
				block["text"] = string(updatedText)
				modified = true
			}
		}
	}

	if stateless {
		seen := make(map[string]struct{}, len(cleanupFiles))
		for _, fname := range cleanupFiles {
			if _, dup := seen[fname]; dup {
				continue
			}
			seen[fname] = struct{}{}
			p.deleteSidecarMedia(cfg, fname)
		}
	}

	if len(extraBlocks) > 0 {
		result["content"] = append(content, extraBlocks...)
		modified = true
	}
	if !modified {
		return respBody
	}
	out, err := json.Marshal(envelope)
	if err != nil || len(out) > maxWireBytes {
		return respBody
	}
	return out
}

func httpStatusText(code int) string {
	text := http.StatusText(code)
	if text == "" {
		return "error"
	}
	return text
}

func extractCookieArray(arr []any) (map[string]string, map[string]int64) {
	cookies := make(map[string]string)
	expires := make(map[string]int64)
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		var valStr string
		switch v := m["value"].(type) {
		case string:
			valStr = v
		case float64:
			valStr = fmt.Sprintf("%v", v)
		case bool:
			valStr = fmt.Sprintf("%v", v)
		default:
			continue
		}
		cookies[name] = valStr
		for _, ek := range []string{"expirationDate", "expires"} {
			if exp, ok := m[ek].(float64); ok && !math.IsNaN(exp) && !math.IsInf(exp, 0) && exp > 0 {
				expires[name] = int64(exp)
				break
			}
		}
	}
	return cookies, expires
}

func normalizeAccountImportPayload(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, fmt.Errorf("Import body must be valid JSON")
	}

	if trimmed[0] == '[' {
		var arr []any
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, fmt.Errorf("Import body must be valid JSON")
		}
		cookies, expires := extractCookieArray(arr)
		if len(cookies) == 0 {
			return nil, fmt.Errorf("No valid cookies found in JSON array")
		}
		out := map[string]any{"cookies": cookies}
		if len(expires) > 0 {
			out["expires"] = expires
		}
		return json.Marshal(out)
	}

	if trimmed[0] != '{' {
		return nil, fmt.Errorf("Import body must be a JSON object or cookie array")
	}

	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("Import body must be valid JSON")
	}

	if rawCookies, hasCookies := doc["cookies"]; hasCookies {
		switch v := rawCookies.(type) {
		case []any:
			cookies, expires := extractCookieArray(v)
			if len(cookies) == 0 {
				return nil, fmt.Errorf("No valid cookies found in cookies array")
			}
			doc["cookies"] = cookies
			if len(expires) > 0 {
				merged := make(map[string]int64)
				if existing, ok := doc["expires"].(map[string]any); ok {
					for ek, ev := range existing {
						if ef, ok := ev.(float64); ok && !math.IsNaN(ef) && !math.IsInf(ef, 0) && ef > 0 {
							merged[ek] = int64(ef)
						}
					}
				}
				for ek, ef := range expires {
					if _, exists := merged[ek]; !exists {
						merged[ek] = ef
					}
				}
				doc["expires"] = merged
			}
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				delete(doc, "cookies")
			} else if (strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{")) && json.Valid([]byte(s)) {
				subBytes, err := normalizeAccountImportPayload([]byte(s))
				if err != nil {
					return nil, err
				}
				var subDoc map[string]any
				if err := json.Unmarshal(subBytes, &subDoc); err == nil {
					if sc, ok := subDoc["cookies"]; ok {
						doc["cookies"] = sc
					} else if sch, ok := subDoc["cookie_header"]; ok {
						delete(doc, "cookies")
						doc["cookie_header"] = sch
					}
					if se, ok := subDoc["expires"]; ok {
						if _, hasExp := doc["expires"]; !hasExp {
							doc["expires"] = se
						}
					}
				}
			} else {
				delete(doc, "cookies")
				if existingHeader, _ := doc["cookie_header"].(string); strings.TrimSpace(existingHeader) == "" {
					doc["cookie_header"] = s
				}
			}
		}
	} else {
		_, hasHeader := doc["cookie_header"]
		_, hasBatch := doc["batch"]
		if !hasHeader && !hasBatch && len(doc) > 0 {
			allStrings := true
			flat := make(map[string]string, len(doc))
			for k, val := range doc {
				s, ok := val.(string)
				if !ok {
					allStrings = false
					break
				}
				flat[k] = s
			}
			if allStrings {
				doc = map[string]any{"cookies": flat}
			}
		}
	}

	hasValidCookies := false
	if cm, ok := doc["cookies"].(map[string]any); ok && len(cm) > 0 {
		hasValidCookies = true
	} else if cmStr, ok := doc["cookies"].(map[string]string); ok && len(cmStr) > 0 {
		hasValidCookies = true
	}
	if ch, ok := doc["cookie_header"].(string); ok && strings.TrimSpace(ch) != "" {
		hasValidCookies = true
	}
	if b, ok := doc["batch"].(string); ok && strings.TrimSpace(b) != "" {
		hasValidCookies = true
	}
	if !hasValidCookies {
		return nil, fmt.Errorf("Import body must include cookies, cookie_header, or batch")
	}

	return json.Marshal(doc)
}
