package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type authParseRPCRequest struct {
	Provider string `json:"Provider"`
	Path     string `json:"Path"`
	FileName string `json:"FileName"`
	RawJSON  []byte `json:"RawJSON"`
}

type authRefreshRPCRequest struct {
	AuthID       string            `json:"AuthID"`
	AuthProvider string            `json:"AuthProvider"`
	StorageJSON  []byte            `json:"StorageJSON"`
	Metadata     map[string]any    `json:"Metadata"`
	Attributes   map[string]string `json:"Attributes"`
}

func (p *pluginRuntime) authIdentifier() map[string]any {
	return map[string]any{
		"identifier": providerID,
	}
}

func (p *pluginRuntime) parseAuth(req authParseRPCRequest) map[string]any {
	if len(req.RawJSON) == 0 {
		return map[string]any{"Handled": false}
	}

	var doc map[string]any
	if err := json.Unmarshal(req.RawJSON, &doc); err != nil || doc == nil {
		return map[string]any{"Handled": false}
	}

	rawType, _ := doc["type"].(string)
	rawProvider, _ := doc["provider"].(string)
	matched := strings.EqualFold(strings.TrimSpace(rawType), providerID) ||
		strings.EqualFold(strings.TrimSpace(rawProvider), providerID)
	if !matched {
		return map[string]any{"Handled": false}
	}

	label := stringField(doc, "label")
	if label == "" {
		label = "Muse2API Sidecar"
	}
	prefix := stringField(doc, "prefix")
	proxyURL := stringField(doc, "proxy_url")
	disabled := boolField(doc, "disabled")

	metadata := make(map[string]any, len(doc)+3)
	for k, v := range doc {
		metadata[k] = v
	}
	metadata["type"] = providerID
	metadata["auth_kind"] = "oauth"
	metadata["label"] = label

	attributes := map[string]string{
		"auth_kind": "oauth",
	}
	if prio, ok := doc["priority"]; ok && prio != nil {
		if prioStr := formatScalarString(prio); prioStr != "" {
			attributes["priority"] = prioStr
		}
	}

	return map[string]any{
		"Handled": true,
		"Auth": map[string]any{
			"Provider":    providerID,
			"FileName":    strings.TrimSpace(req.FileName),
			"Label":       label,
			"Prefix":      prefix,
			"ProxyURL":    proxyURL,
			"Disabled":    disabled,
			"StorageJSON": req.RawJSON,
			"Metadata":    metadata,
			"Attributes":  attributes,
		},
	}
}

func (p *pluginRuntime) startAuthLogin() (any, error) {
	return nil, failure(http.StatusBadRequest, "Muse2API uses the muse2api-sidecar.json credential; manage Muse.ai cookies in the Muse2API plugin admin page")
}

func (p *pluginRuntime) pollAuthLogin() map[string]any {
	return map[string]any{
		"Status":  "error",
		"Message": "interactive OAuth login is not used for muse2api",
	}
}

func (p *pluginRuntime) refreshAuth(req authRefreshRPCRequest) map[string]any {
	var storageDoc map[string]any
	if len(req.StorageJSON) > 0 {
		_ = json.Unmarshal(req.StorageJSON, &storageDoc)
	}

	metadata := make(map[string]any, len(req.Metadata)+2)
	for k, v := range req.Metadata {
		metadata[k] = v
	}
	metadata["type"] = providerID
	metadata["auth_kind"] = "oauth"

	label := stringField(metadata, "label")
	if label == "" {
		label = stringField(storageDoc, "label")
	}
	if label == "" {
		label = "Muse2API Sidecar"
	}
	metadata["label"] = label

	prefix := stringField(metadata, "prefix")
	if prefix == "" {
		prefix = stringField(storageDoc, "prefix")
	}
	proxyURL := stringField(metadata, "proxy_url")
	if proxyURL == "" {
		proxyURL = stringField(storageDoc, "proxy_url")
	}
	disabled := boolField(metadata, "disabled") || boolField(storageDoc, "disabled")

	attributes := make(map[string]string, len(req.Attributes)+1)
	for k, v := range req.Attributes {
		attributes[k] = v
	}
	attributes["auth_kind"] = "oauth"

	authOut := map[string]any{
		"Provider":    providerID,
		"ID":          strings.TrimSpace(req.AuthID),
		"Label":       label,
		"Prefix":      prefix,
		"ProxyURL":    proxyURL,
		"Disabled":    disabled,
		"StorageJSON": req.StorageJSON,
		"Metadata":    metadata,
		"Attributes":  attributes,
	}

	return map[string]any{
		"Auth":             authOut,
		"NextRefreshAfter": time.Now().UTC().Add(365 * 24 * time.Hour),
	}
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func formatScalarString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	case int:
		return fmt.Sprintf("%d", t)
	case int64:
		return fmt.Sprintf("%d", t)
	default:
		return ""
	}
}
