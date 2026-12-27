package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

//go:embed assets/admin.html
var adminHTML string

var adminTemplate = template.Must(template.New("admin").Parse(adminHTML))

const (
	mgmtFastTimeout        = 15 * time.Second
	mgmtMediumTimeout      = 60 * time.Second
	mgmtActionTimeout      = 120 * time.Second
	mediaFetchTimeout      = 60 * time.Second
	mediaDeleteTimeout     = 5 * time.Second
	maxImportBodyBytes     = 2 << 20
	maxMgmtResponseBytes   = 8 << 20
	maxMCPInlineImageBytes = 12 << 20
	maxMCPInlineTotalBytes = 36 << 20
	maxMCPInlineImages     = 4
)

func mgmtGenTimeout(cfg pluginConfig) time.Duration {
	sec := cfg.TimeoutSeconds
	if sec <= 0 {
		sec = defaultTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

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
			// Status & models
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/status", "Description": "Muse2API sidecar health, readiness, keepalive, and pool status"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/models", "Description": "List Muse2API registered models"},

			// Account pool lifecycle
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/accounts", "Description": "List Muse2API accounts"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/import", "Description": "Import a Muse2API account cookie"},
			map[string]any{"Method": http.MethodPatch, "Path": pluginMgmtBase + "/accounts", "Description": "Update a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodDelete, "Path": pluginMgmtBase + "/accounts", "Description": "Delete a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/cookies", "Description": "Update cookies for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/test", "Description": "Test a Muse2API account session (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/proxy-test", "Description": "Test proxy connectivity for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/quota", "Description": "Fetch quota for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/keepalive", "Description": "Run keepalive for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/relogin", "Description": "Relogin a Muse2API account (optional ?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/clear-cooldown", "Description": "Clear video cooldown for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/reset-vm", "Description": "Reset VM for a Muse2API account (?id=)"},

			// Invites, global quota & keepalive
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/accounts/invite", "Description": "Fetch invite status for a Muse2API account (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/invites/refresh", "Description": "Refresh invite codes across Muse2API accounts"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/invites/export", "Description": "Export Muse2API invite codes (json, csv, txt, codes)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/quota/refresh", "Description": "Refresh Muse2API account quotas"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/keepalive", "Description": "Run Muse2API account keepalive"},

			// Auto-Import (Email + Password + 2FA)
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/auto-import/parse", "Description": "Validate and parse bulk auto-import lines"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/auto-import/start", "Description": "Start a bulk email+password+2FA auto-import job"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/auto-import/latest", "Description": "Get the latest auto-import job state"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/auto-import/status", "Description": "Get auto-import job status (?job_id=)"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/auto-import/screenshot", "Description": "Fetch auto-import challenge screenshot (?job_id=&index=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/auto-import/resume", "Description": "Resume a paused auto-import job (?job_id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/auto-import/skip", "Description": "Skip active row in an auto-import job (?job_id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/auto-import/cancel", "Description": "Cancel an auto-import job (?job_id=)"},

			// Proxies & WireGuard
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/proxies", "Description": "List Muse2API proxy and WireGuard pool"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/proxies", "Description": "Add HTTP/SOCKS5 proxies to Muse2API"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/proxies/wireguard", "Description": "Add WireGuard tunnel configs to Muse2API"},
			map[string]any{"Method": http.MethodPatch, "Path": pluginMgmtBase + "/proxies", "Description": "Update a Muse2API proxy entry (?id=)"},
			map[string]any{"Method": http.MethodDelete, "Path": pluginMgmtBase + "/proxies", "Description": "Delete a Muse2API proxy entry (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/proxies/test", "Description": "Run 4-layer quality test on a proxy (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/proxies/test-all", "Description": "Run 4-layer quality test on all enabled proxies"},
			map[string]any{"Method": http.MethodPut, "Path": pluginMgmtBase + "/proxies/settings", "Description": "Update proxy pool settings"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/proxies/auto-assign", "Description": "Balanced auto-assignment of proxies to accounts"},

			// Settings & queue
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/runtime-settings", "Description": "Read Muse2API live runtime settings"},
			map[string]any{"Method": http.MethodPut, "Path": pluginMgmtBase + "/runtime-settings", "Description": "Update Muse2API live runtime settings"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/generation-queue", "Description": "Read Muse2API generation queue settings"},
			map[string]any{"Method": http.MethodPut, "Path": pluginMgmtBase + "/generation-queue", "Description": "Update Muse2API generation queue settings"},

			// Tasks & read-only version check
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/tasks", "Description": "List recent Muse2API tasks"},
			map[string]any{"Method": http.MethodDelete, "Path": pluginMgmtBase + "/tasks", "Description": "Delete a Muse2API task (?id=)"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/tasks/clear", "Description": "Clear Muse2API task history"},
			map[string]any{"Method": http.MethodGet, "Path": pluginMgmtBase + "/update/check", "Description": "Check Muse2API sidecar version/update status (read-only)"},

			// Stateless test bench & MCP
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/test/chat", "Description": "Stateless synchronous chat completion test bench"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/test/image", "Description": "Stateless inline b64_json image generation test bench"},
			map[string]any{"Method": http.MethodPost, "Path": pluginMgmtBase + "/mcp", "Description": "Proxy MCP Streamable HTTP JSON-RPC 2.0 requests to muse2api /mcp"},
		},
	}
}

func managementResponseWithHeaders(status int, contentType string, extra http.Header, body []byte) map[string]any {
	hdrs := http.Header{
		"Content-Type":           {contentType},
		"Cache-Control":          {"no-store"},
		"X-Content-Type-Options": {"nosniff"},
		"Referrer-Policy":        {"no-referrer"},
	}
	for k, vals := range extra {
		if len(vals) > 0 {
			hdrs[k] = append([]string(nil), vals...)
		}
	}
	return map[string]any{
		"StatusCode": status,
		"Headers":    hdrs,
		"Body":       body,
	}
}

func managementResponse(status int, contentType string, body []byte) map[string]any {
	return managementResponseWithHeaders(status, contentType, nil, body)
}

func managementJSON(status int, v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(`{"error":"failed to encode response"}`)
		status = http.StatusInternalServerError
	}
	return managementResponse(status, "application/json", raw)
}

func validateResourceID(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("missing required resource id")
	}
	if len(id) > 256 {
		return "", fmt.Errorf("resource id exceeds maximum length")
	}
	if id == "." || strings.Contains(id, "..") {
		return "", fmt.Errorf("invalid resource id")
	}
	for _, r := range id {
		if r == '/' || r == '\\' || r == '?' || r == '#' || r == '%' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("invalid resource id")
		}
	}
	return url.PathEscape(id), nil
}

func validateNonNegativeIndex(raw string) (string, error) {
	if raw == "" || len(raw) > 10 {
		return "", fmt.Errorf("invalid index: must be a non-negative integer")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return "", fmt.Errorf("invalid index: must be a non-negative integer")
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return "", fmt.Errorf("invalid index: must be a non-negative integer")
	}
	return strconv.Itoa(n), nil
}

func buildAllowedQuery(query url.Values, allowed ...string) string {
	if len(query) == 0 || len(allowed) == 0 {
		return ""
	}
	filtered := url.Values{}
	for _, k := range allowed {
		if v := strings.TrimSpace(query.Get(k)); v != "" {
			filtered.Set(k, v)
		}
	}
	return filtered.Encode()
}

func appendAllowedQuery(sidecarPath string, query url.Values, allowed ...string) string {
	if encoded := buildAllowedQuery(query, allowed...); encoded != "" {
		return sidecarPath + "?" + encoded
	}
	return sidecarPath
}

func validateJSONObjectBody(body []byte, required bool, maxBytes int, label string) ([]byte, map[string]any) {
	if len(body) > maxBytes {
		return nil, managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": label + " payload too large"})
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if required {
			return nil, managementJSON(http.StatusBadRequest, map[string]any{"error": label + " body must be a valid JSON object"})
		}
		return nil, nil
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, managementJSON(http.StatusBadRequest, map[string]any{"error": label + " body must be a valid JSON object"})
	}
	return trimmed, nil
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
			"ManagementBase":    pluginMgmtBase,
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
	// Status & models
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/status":
		return p.handleManagementStatus(cfg, pluginMgmtBase), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/models":
		return managementJSON(http.StatusOK, map[string]any{
			"provider":     providerID,
			"model_prefix": cfg.ModelPrefix,
			"models":       p.modelCatalog(),
		}), nil

	// Account pool lifecycle
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/accounts":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/accounts", req.Query, []string{"limit", "offset"}, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/import":
		if len(req.Body) > maxImportBodyBytes {
			return managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "Import payload too large"}), nil
		}
		normalizedBody, errNorm := normalizeAccountImportPayload(req.Body)
		if errNorm != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": errNorm.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/accounts", nil, nil, normalizedBody), nil
	case req.Method == http.MethodPatch && req.Path == pluginMgmtBase+"/accounts":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Account update")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPatch, "/admin/accounts/"+aid, nil, nil, body), nil
	case req.Method == http.MethodDelete && req.Path == pluginMgmtBase+"/accounts":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodDelete, "/admin/accounts/"+aid, nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/cookies":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		if len(req.Body) > maxImportBodyBytes {
			return managementJSON(http.StatusRequestEntityTooLarge, map[string]any{"error": "Cookies payload too large"}), nil
		}
		normalizedBody, errNorm := normalizeAccountImportPayload(req.Body)
		if errNorm != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": errNorm.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/accounts/"+aid+"/cookies", nil, nil, normalizedBody), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/test":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/accounts/"+aid+"/test", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/proxy-test":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		body, errResp := validateJSONObjectBody(req.Body, false, maxImportBodyBytes, "Account proxy test")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/accounts/"+aid+"/proxy/test", nil, nil, body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/quota":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/accounts/"+aid+"/quota", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/keepalive":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/accounts/"+aid+"/keepalive", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/relogin":
		if rawID := req.Query.Get("id"); rawID != "" {
			aid, err := validateResourceID(rawID)
			if err != nil {
				return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
			}
			return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/accounts/"+aid+"/relogin", nil, nil, nil), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/relogin", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/clear-cooldown":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/accounts/"+aid+"/clear-cooldown", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/reset-vm":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		body, errResp := validateJSONObjectBody(req.Body, false, maxImportBodyBytes, "Reset VM")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/accounts/"+aid+"/reset-vm", nil, nil, body), nil

	// Invites, global quota & keepalive
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/accounts/invite":
		aid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/accounts/"+aid+"/invite", req.Query, []string{"force"}, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/invites/refresh":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/invites/refresh", req.Query, []string{"force", "only_available"}, nil), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/invites/export":
		if rawAccID := req.Query.Get("account_id"); rawAccID != "" {
			if _, err := validateResourceID(rawAccID); err != nil {
				return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
			}
		}
		return p.proxyManagementRaw(cfg, mgmtActionTimeout, http.MethodGet, "/admin/invites/export", req.Query, []string{"format", "only_available", "refresh", "force", "account_id"}, "text/plain; charset=utf-8", true), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/quota/refresh":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/quota", nil, nil, req.Body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/keepalive":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/accounts/keepalive", req.Query, []string{"force"}, req.Body), nil

	// Auto-Import (Email + Password + 2FA)
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/auto-import/parse":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Auto-import parse")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/auto-import/parse", nil, nil, body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/auto-import/start":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Auto-import start")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/auto-import/start", nil, nil, body), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/auto-import/latest":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/auto-import/latest", nil, nil, nil), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/auto-import/status":
		jobID, err := validateResourceID(req.Query.Get("job_id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/auto-import/status/"+jobID, nil, nil, nil), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/auto-import/screenshot":
		jobID, err := validateResourceID(req.Query.Get("job_id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		idx, err := validateNonNegativeIndex(req.Query.Get("index"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementRaw(cfg, mgmtFastTimeout, http.MethodGet, "/admin/auto-import/screenshot/"+jobID+"/"+idx, nil, nil, "image/jpeg", false), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/auto-import/resume":
		jobID, err := validateResourceID(req.Query.Get("job_id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/auto-import/resume/"+jobID, nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/auto-import/skip":
		jobID, err := validateResourceID(req.Query.Get("job_id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/auto-import/skip/"+jobID, nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/auto-import/cancel":
		jobID, err := validateResourceID(req.Query.Get("job_id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/auto-import/cancel/"+jobID, nil, nil, nil), nil

	// Proxies & WireGuard
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/proxies":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/proxies", nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/proxies":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Proxy create")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/proxies", nil, nil, body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/proxies/wireguard":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "WireGuard proxy create")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/proxies/wireguard", nil, nil, body), nil
	case req.Method == http.MethodPatch && req.Path == pluginMgmtBase+"/proxies":
		pid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Proxy update")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPatch, "/admin/proxies/"+pid, nil, nil, body), nil
	case req.Method == http.MethodDelete && req.Path == pluginMgmtBase+"/proxies":
		pid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodDelete, "/admin/proxies/"+pid, req.Query, []string{"force"}, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/proxies/test":
		pid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtMediumTimeout, http.MethodPost, "/admin/proxies/"+pid+"/test", req.Query, []string{"auto_disable"}, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/proxies/test-all":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtActionTimeout, http.MethodPost, "/admin/proxies/test-all", req.Query, []string{"auto_disable"}, nil), nil
	case req.Method == http.MethodPut && req.Path == pluginMgmtBase+"/proxies/settings":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Proxy settings")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPut, "/admin/proxies/settings", nil, nil, body), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/proxies/auto-assign":
		body, errResp := validateJSONObjectBody(req.Body, false, maxImportBodyBytes, "Proxy auto-assign")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/proxies/auto-assign", nil, nil, body), nil

	// Settings & generation queue
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/runtime-settings":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/runtime-settings", nil, nil, nil), nil
	case req.Method == http.MethodPut && req.Path == pluginMgmtBase+"/runtime-settings":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Runtime settings")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPut, "/admin/runtime-settings", nil, nil, body), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/generation-queue":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/generation-queue", nil, nil, nil), nil
	case req.Method == http.MethodPut && req.Path == pluginMgmtBase+"/generation-queue":
		body, errResp := validateJSONObjectBody(req.Body, true, maxImportBodyBytes, "Generation queue")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPut, "/admin/generation-queue", nil, nil, body), nil

	// Tasks & read-only version check
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/tasks":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/tasks", req.Query, []string{"limit", "status", "kind"}, nil), nil
	case req.Method == http.MethodDelete && req.Path == pluginMgmtBase+"/tasks":
		tid, err := validateResourceID(req.Query.Get("id"))
		if err != nil {
			return managementJSON(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodDelete, "/admin/tasks/"+tid, nil, nil, nil), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/tasks/clear":
		body, errResp := validateJSONObjectBody(req.Body, false, maxImportBodyBytes, "Tasks clear")
		if errResp != nil {
			return errResp, nil
		}
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodPost, "/admin/tasks/clear", nil, nil, body), nil
	case req.Method == http.MethodGet && req.Path == pluginMgmtBase+"/update/check":
		return p.proxyManagementJSONWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/update/check", req.Query, []string{"force"}, nil), nil

	// Stateless test bench & MCP
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/test/chat":
		return p.handleTestChat(cfg, req), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/test/image":
		return p.handleTestImage(cfg, req), nil
	case req.Method == http.MethodPost && req.Path == pluginMgmtBase+"/mcp":
		return p.proxyManagementMCP(cfg, req.Body), nil
	default:
		return managementJSON(http.StatusNotFound, map[string]any{"error": "Not found"}), nil
	}
}

func (p *pluginRuntime) handleManagementStatus(cfg pluginConfig, pluginMgmtBase string) map[string]any {
	out := map[string]any{
		"plugin_id":             pluginID,
		"version":               pluginVersion,
		"model_prefix":          cfg.ModelPrefix,
		"admin_url":             cfg.AdminURL,
		"base_url_configured":   cfg.BaseURL != "",
		"ok":                    false,
		"sidecar_ok":            false,
		"stateless_media":       cfg.PublicMediaURL == "",
		"tool_protocol":         cfg.ToolProtocol,
		"timeout_seconds":       cfg.TimeoutSeconds,
		"video_timeout_seconds": cfg.VideoTimeoutSeconds,
		"mcp_endpoint":          pluginMgmtBase + "/mcp",
	}

	setErr := func(msg string) {
		out["error"] = msg
		out["sidecar_error"] = msg
	}

	healthCode, healthBody, healthErr := p.callSidecarWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/healthz", nil)
	if healthErr != nil {
		setErr(healthErr.Error())
		return managementJSON(http.StatusOK, out)
	}
	var healthJSON any
	if json.Unmarshal(healthBody, &healthJSON) == nil {
		out["health"] = healthJSON
	}
	if healthCode >= 400 {
		setErr("Sidecar healthz returned HTTP " + httpStatusText(healthCode))
		return managementJSON(http.StatusOK, out)
	}

	statusCode, statusBody, statusErr := p.callSidecarWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/status", nil)
	if statusErr != nil {
		setErr(statusErr.Error())
		return managementJSON(http.StatusOK, out)
	}
	var statusJSON any
	if json.Unmarshal(statusBody, &statusJSON) == nil {
		out["status"] = statusJSON
		out["sidecar"] = statusJSON
	}
	if statusCode >= 400 {
		msg := extractUpstreamErrorMessage(statusBody)
		if msg == "" {
			msg = "Sidecar /admin/status returned HTTP " + httpStatusText(statusCode)
		}
		setErr(msg)
		return managementJSON(http.StatusOK, out)
	}

	out["ok"] = true
	out["sidecar_ok"] = true

	// Best-effort readiness & keepalive daemon snapshots.
	if readyCode, readyBody, readyErr := p.callSidecarWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/readyz", nil); readyErr == nil && readyCode < 400 {
		var readyJSON any
		if json.Unmarshal(readyBody, &readyJSON) == nil {
			out["ready"] = readyJSON
		}
	}
	if kaCode, kaBody, kaErr := p.callSidecarWithTimeout(cfg, mgmtFastTimeout, http.MethodGet, "/admin/keepalive/status", nil); kaErr == nil && kaCode < 400 {
		var kaJSON any
		if json.Unmarshal(kaBody, &kaJSON) == nil {
			out["keepalive"] = kaJSON
		}
	}

	return managementJSON(http.StatusOK, out)
}

func (p *pluginRuntime) proxyManagementJSONWithTimeout(
	cfg pluginConfig,
	timeout time.Duration,
	method string,
	sidecarPath string,
	query url.Values,
	allowedQuery []string,
	body []byte,
) map[string]any {
	targetPath := appendAllowedQuery(sidecarPath, query, allowedQuery...)
	code, respBody, err := p.callSidecarWithTimeout(cfg, timeout, method, targetPath, body)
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

func (p *pluginRuntime) proxyManagementRaw(
	cfg pluginConfig,
	timeout time.Duration,
	method string,
	sidecarPath string,
	query url.Values,
	allowedQuery []string,
	defaultContentType string,
	passContentDisposition bool,
) map[string]any {
	targetPath := appendAllowedQuery(sidecarPath, query, allowedQuery...)
	code, respHeaders, respBody, err := p.callSidecarRaw(cfg, timeout, maxMgmtResponseBytes, method, targetPath, nil, nil)
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
	if code >= 400 {
		if len(bytes.TrimSpace(respBody)) > 0 && json.Valid(respBody) {
			return managementResponse(code, "application/json", respBody)
		}
		msg := extractUpstreamErrorMessage(respBody)
		if msg == "" {
			msg = "Sidecar returned HTTP " + httpStatusText(code)
		}
		return managementJSON(code, map[string]any{"error": msg})
	}
	ct := strings.TrimSpace(respHeaders.Get("Content-Type"))
	if ct == "" {
		ct = defaultContentType
	}
	var extra http.Header
	if passContentDisposition {
		if cd := strings.TrimSpace(respHeaders.Get("Content-Disposition")); cd != "" && !strings.ContainsAny(cd, "\r\n") {
			extra = http.Header{"Content-Disposition": {cd}}
		}
	}
	return managementResponseWithHeaders(code, ct, extra, respBody)
}

func sanitizeSidecarErr(err error, cfg pluginConfig) error {
	err = sanitizeErr(err, cfg.APIKey)
	if err == nil || cfg.BaseURL == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), cfg.BaseURL, "[sidecar]")
	if u, parseErr := url.Parse(cfg.BaseURL); parseErr == nil && u.Host != "" {
		msg = strings.ReplaceAll(msg, u.Host, "[sidecar]")
	}
	return errors.New(msg)
}

func (p *pluginRuntime) callSidecarRaw(
	cfg pluginConfig,
	timeout time.Duration,
	maxBytes int64,
	method string,
	pathWithQuery string,
	body []byte,
	extraHeaders http.Header,
) (int, http.Header, []byte, error) {
	if timeout <= 0 {
		timeout = mgmtFastTimeout
	}
	if maxBytes <= 0 {
		maxBytes = maxMgmtResponseBytes
	}
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.BaseURL+pathWithQuery, bodyReader)
	if err != nil {
		return 0, nil, nil, failure(http.StatusBadRequest, "invalid sidecar request: %v", sanitizeSidecarErr(err, cfg))
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			req.Header.Set(k, v)
		}
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, failure(http.StatusBadGateway, "failed to reach muse2api sidecar: %v", sanitizeSidecarErr(err, cfg))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return 0, nil, nil, failure(http.StatusBadGateway, "failed to read muse2api response: %v", sanitizeSidecarErr(err, cfg))
	}
	if int64(len(respBody)) > maxBytes {
		return 0, nil, nil, failure(http.StatusBadGateway, "muse2api management response exceeded size limit")
	}
	return resp.StatusCode, resp.Header.Clone(), respBody, nil
}

func (p *pluginRuntime) callSidecarWithTimeout(cfg pluginConfig, timeout time.Duration, method, pathWithQuery string, body []byte) (int, []byte, error) {
	code, _, respBody, err := p.callSidecarRaw(cfg, timeout, maxMgmtResponseBytes, method, pathWithQuery, body, nil)
	return code, respBody, err
}

func (p *pluginRuntime) handleTestChat(cfg pluginConfig, req rpcRequest) map[string]any {
	trimmed, errResp := validateJSONObjectBody(req.Body, true, maxWireBytes, "Chat test")
	if errResp != nil {
		return errResp
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		return managementJSON(http.StatusBadRequest, map[string]any{"error": "Chat test body must be a valid JSON object"})
	}

	targetModel := ""
	if rawModel, ok := doc["model"]; ok {
		var m string
		if json.Unmarshal(rawModel, &m) == nil {
			targetModel = stripModelPrefix(m, cfg.ModelPrefix)
		}
	}
	if targetModel == "" {
		targetModel = "muse-spark"
	}
	if rawModel, err := json.Marshal(targetModel); err == nil {
		doc["model"] = rawModel
	}
	doc["stream"] = json.RawMessage("false")

	outBody, err := json.Marshal(doc)
	if err != nil {
		return managementJSON(http.StatusInternalServerError, map[string]any{"error": "failed to encode chat test request"})
	}

	extraHeaders := http.Header{}
	if req.Headers != nil {
		if tp := strings.TrimSpace(req.Headers.Get("X-Muse2api-Tool-Protocol")); tp != "" {
			extraHeaders.Set("X-Muse2api-Tool-Protocol", tp)
		}
	}
	if extraHeaders.Get("X-Muse2api-Tool-Protocol") == "" {
		if cfg.ToolProtocol {
			extraHeaders.Set("X-Muse2api-Tool-Protocol", "1")
		} else {
			extraHeaders.Set("X-Muse2api-Tool-Protocol", "0")
		}
	}

	code, _, respBody, err := p.callSidecarRaw(cfg, mgmtGenTimeout(cfg), maxWireBytes, http.MethodPost, "/v1/chat/completions", outBody, extraHeaders)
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

func (p *pluginRuntime) handleTestImage(cfg pluginConfig, req rpcRequest) map[string]any {
	trimmed, errResp := validateJSONObjectBody(req.Body, true, maxWireBytes, "Image test")
	if errResp != nil {
		return errResp
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		return managementJSON(http.StatusBadRequest, map[string]any{"error": "Image test body must be a valid JSON object"})
	}

	targetModel := ""
	if rawModel, ok := doc["model"]; ok {
		var m string
		if json.Unmarshal(rawModel, &m) == nil {
			targetModel = stripModelPrefix(m, cfg.ModelPrefix)
		}
	}
	if targetModel == "" {
		targetModel = "muse-image"
	}
	if rawModel, err := json.Marshal(targetModel); err == nil {
		doc["model"] = rawModel
	}
	doc["response_format"] = json.RawMessage(`"b64_json"`)
	delete(doc, "async")

	outBody, err := json.Marshal(doc)
	if err != nil {
		return managementJSON(http.StatusInternalServerError, map[string]any{"error": "failed to encode image test request"})
	}

	code, _, respBody, err := p.callSidecarRaw(cfg, mgmtGenTimeout(cfg), maxWireBytes, http.MethodPost, "/v1/images/generations", outBody, nil)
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
	if code >= 200 && code < 300 {
		respBody = p.sanitizeStatelessTestImageResponse(cfg, respBody)
	}
	return managementResponse(code, "application/json", respBody)
}

func (p *pluginRuntime) sanitizeStatelessTestImageResponse(cfg pluginConfig, respBody []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(respBody, &doc); err != nil || doc == nil {
		return respBody
	}

	var cleanupFiles []string
	modified := false

	collectMedia := func(m map[string]any) {
		if rawURL, hasURL := m["url"]; hasURL {
			if u, ok := rawURL.(string); ok {
				if fname := extractMediaFilename(u); fname != "" {
					cleanupFiles = append(cleanupFiles, fname)
				}
			}
			delete(m, "url")
			modified = true
		}
		if fn, ok := m["filename"].(string); ok {
			if fname := extractMediaFilename("/v1/media/" + strings.TrimSpace(fn)); fname != "" {
				cleanupFiles = append(cleanupFiles, fname)
			}
		}
	}

	collectMedia(doc)
	if items, ok := doc["data"].([]any); ok {
		for _, rawItem := range items {
			if item, ok := rawItem.(map[string]any); ok && item != nil {
				collectMedia(item)
			}
		}
	}

	seen := make(map[string]struct{}, len(cleanupFiles))
	for _, fname := range cleanupFiles {
		if _, dup := seen[fname]; dup {
			continue
		}
		seen[fname] = struct{}{}
		p.deleteSidecarMedia(cfg, fname)
	}

	if !modified {
		return respBody
	}
	out, err := json.Marshal(doc)
	if err != nil || len(out) > maxWireBytes {
		return respBody
	}
	return out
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
		return managementJSON(http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("invalid MCP request: %v", sanitizeSidecarErr(err, cfg))})
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("failed to reach muse2api sidecar: %v", sanitizeSidecarErr(err, cfg))})
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return managementJSON(http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("failed to read muse2api MCP response: %v", sanitizeSidecarErr(err, cfg))})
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
