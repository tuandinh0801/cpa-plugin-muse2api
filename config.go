package main

import (
	"fmt"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	pluginID            = "muse2api"
	providerID          = "muse2api"
	schemaVersion       = uint32(16)
	defaultBaseURL        = "http://muse2api:18610"
	defaultModelPrefix    = "muse"
	defaultTimeoutSec     = 300
	defaultVideoTimeout   = 1200
	defaultToolProtocol   = true
	minTimeoutSec         = 10
	maxTimeoutSec         = 1800
	defaultGitHubRepo     = "https://github.com/tuandinh0801/cpa-plugin-muse2api"
)

var pluginVersion = "0.3.0"

type pluginConfig struct {
	BaseURL             string
	APIKey              string
	AdminURL            string
	ModelPrefix         string
	PublicMediaURL      string
	TimeoutSeconds      int
	VideoTimeoutSeconds int
	ToolProtocol        bool
}

type rawPluginConfig struct {
	BaseURL             string  `yaml:"base_url"`
	APIKey              string  `yaml:"api_key"`
	AdminURL            string  `yaml:"admin_url"`
	ModelPrefix         *string `yaml:"model_prefix"`
	PublicMediaURL      string  `yaml:"public_media_url"`
	TimeoutSeconds      int     `yaml:"timeout_seconds"`
	VideoTimeoutSeconds int     `yaml:"video_timeout_seconds"`
	ToolProtocol        *bool   `yaml:"tool_protocol"`
}

func defaultPluginConfig() pluginConfig {
	return pluginConfig{
		BaseURL:             defaultBaseURL,
		ModelPrefix:         defaultModelPrefix,
		TimeoutSeconds:      defaultTimeoutSec,
		VideoTimeoutSeconds: defaultVideoTimeout,
		ToolProtocol:        defaultToolProtocol,
	}
}

func parseConfigYAML(raw []byte) (pluginConfig, error) {
	cfg := defaultPluginConfig()
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil
	}

	var parsed rawPluginConfig
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return cfg, fmt.Errorf("invalid plugin config YAML: %w", err)
	}

	if v := strings.TrimRight(strings.TrimSpace(parsed.BaseURL), "/"); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cfg, fmt.Errorf("invalid base_url: must be http:// or https:// URL")
		}
		cfg.BaseURL = v
	}

	cfg.APIKey = strings.TrimSpace(parsed.APIKey)

	if v := strings.TrimSpace(parsed.AdminURL); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cfg, fmt.Errorf("invalid admin_url: must be http:// or https:// URL")
		}
		cfg.AdminURL = v
	}

	if parsed.ModelPrefix != nil {
		cfg.ModelPrefix = strings.Trim(*parsed.ModelPrefix, "/ \t\r\n")
	}

	if v := strings.TrimRight(strings.TrimSpace(parsed.PublicMediaURL), "/"); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cfg, fmt.Errorf("invalid public_media_url: must be http:// or https:// URL")
		}
		cfg.PublicMediaURL = v
	}

	if parsed.TimeoutSeconds > 0 {
		t := parsed.TimeoutSeconds
		if t < minTimeoutSec {
			t = minTimeoutSec
		}
		if t > maxTimeoutSec {
			t = maxTimeoutSec
		}
		cfg.TimeoutSeconds = t
	}
	if parsed.VideoTimeoutSeconds > 0 {
		vt := parsed.VideoTimeoutSeconds
		if vt < minTimeoutSec {
			vt = minTimeoutSec
		}
		if vt > maxTimeoutSec {
			vt = maxTimeoutSec
		}
		cfg.VideoTimeoutSeconds = vt
	}
	if parsed.ToolProtocol != nil {
		cfg.ToolProtocol = *parsed.ToolProtocol
	}

	return cfg, nil
}

func pluginMetadata() map[string]any {
	return map[string]any{
		"Name":             pluginID,
		"Version":          pluginVersion,
		"Author":           "tuandinh0801",
		"GitHubRepository": defaultGitHubRepo,
		"Description":      "Bridge plugin for muse2api v2.1+ (Muse Spark OpenAI/Responses/Anthropic/Gemini chat with reasoning stream, thread cache, multimodal attachments, structured output, count_tokens, compaction, MCP proxy, live runtime settings, and Muse Image generation/editing).",
		"ConfigFields": []map[string]any{
			{
				"Name":        "base_url",
				"Type":        "string",
				"Default":     defaultBaseURL,
				"Description": "Internal base URL of the muse2api sidecar.",
			},
			{
				"Name":        "api_key",
				"Type":        "string",
				"Default":     "",
				"Description": "Bearer API key (MUSE2API_KEY) for authenticating requests to the muse2api sidecar.",
			},
			{
				"Name":        "admin_url",
				"Type":        "string",
				"Default":     "",
				"Description": "Browser-reachable URL for the full Muse2API admin UI (e.g. https://muse-admin.example.com/admin).",
			},
			{
				"Name":        "model_prefix",
				"Type":        "string",
				"Default":     defaultModelPrefix,
				"Description": "Model ID prefix registered in CLIProxyAPI (set empty string for unprefixed model IDs).",
			},
			{
				"Name":        "public_media_url",
				"Type":        "string",
				"Default":     "",
				"Description": "Optional public base URL for /v1/media/*; leave empty (stateless default) to force b64_json images, inline all MCP image/video artifacts directly to the calling agent, and immediately delete temporary sidecar media.",
			},
			{
				"Name":        "timeout_seconds",
				"Type":        "integer",
				"Default":     defaultTimeoutSec,
				"Description": "Request timeout in seconds for chat/image calls (clamped between 10 and 1800).",
			},
			{
				"Name":        "video_timeout_seconds",
				"Type":        "integer",
				"Default":     defaultVideoTimeout,
				"Description": "Timeout in seconds for long-running video generation calls via MCP muse_generate_video (clamped between 10 and 1800).",
			},
			{
				"Name":        "tool_protocol",
				"Type":        "boolean",
				"Default":     defaultToolProtocol,
				"Description": "Enable prompt-injected function calling / tool_calls adaptation on muse2api (X-Muse2api-Tool-Protocol).",
			},
		},
	}
}

func registrationResponse() map[string]any {
	return map[string]any{
		"schema_version": schemaVersion,
		"metadata":       pluginMetadata(),
		"capabilities": map[string]any{
			"auth_provider":           true,
			"model_provider":          true,
			"executor":                true,
			"executor_model_scope":    "oauth",
			"executor_input_formats":  []string{"openai", "openai-response", "claude", "gemini", "openai-image"},
			"executor_output_formats": []string{"openai", "openai-response", "claude", "gemini", "openai-image"},
			"management_api":          true,
		},
	}
}
