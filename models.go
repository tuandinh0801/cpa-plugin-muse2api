package main

import (
	"strings"
)

func prefixedModelID(base, prefix string) string {
	base = strings.TrimSpace(base)
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return base
	}
	return prefix + "/" + base
}

func stripModelPrefix(model, prefix string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return ""
	}
	lower := strings.ToLower(m)
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix != "" {
		p := strings.ToLower(prefix) + "/"
		if strings.HasPrefix(lower, p) {
			return m[len(p):]
		}
	}
	const fallbackPrefix = providerID + "/"
	if strings.HasPrefix(lower, fallbackPrefix) {
		return m[len(fallbackPrefix):]
	}
	return m
}

func (p *pluginRuntime) modelCatalog() []map[string]any {
	cfg := p.getConfig()
	prefix := cfg.ModelPrefix

	return []map[string]any{
		{
			"ID":                         prefixedModelID("muse-spark", prefix),
			"Object":                     "model",
			"OwnedBy":                    "muse",
			"Type":                       "openai",
			"DisplayName":                "Muse Spark",
			"Name":                       "muse-spark",
			"Description":                "Muse Spark text & multimodal chat (image/audio/video/file), reasoning stream, tool calling, and structured output via muse2api",
			"SupportedInputModalities":   []string{"text", "image", "audio", "video", "file"},
			"SupportedOutputModalities":  []string{"text"},
			"SupportedGenerationMethods": []string{"chat.completions", "responses", "messages", "generateContent", "streamGenerateContent"},
		},
		{
			"ID":                         prefixedModelID("muse-image", prefix),
			"Object":                     "model",
			"OwnedBy":                    "muse",
			"Type":                       "openai-image",
			"DisplayName":                "Muse Image",
			"Name":                       "muse-image",
			"Description":                "Muse Image text-to-image & image editing via muse2api",
			"SupportedInputModalities":   []string{"text", "image"},
			"SupportedOutputModalities":  []string{"image"},
			"SupportedGenerationMethods": []string{"images.generations", "images.edits"},
		},
		{
			"ID":                         prefixedModelID("muse-image-2.0", prefix),
			"Object":                     "model",
			"OwnedBy":                    "muse",
			"Type":                       "openai-image",
			"DisplayName":                "Muse Image 2.0",
			"Name":                       "muse-image-2.0",
			"Description":                "Muse Image 2.0 text-to-image & multi-reference image editing via muse2api",
			"SupportedInputModalities":   []string{"text", "image"},
			"SupportedOutputModalities":  []string{"image"},
			"SupportedGenerationMethods": []string{"images.generations", "images.edits"},
		},
	}
}

func (p *pluginRuntime) registerModels() map[string]any {
	return map[string]any{
		"Provider": providerID,
		"Models":   p.modelCatalog(),
	}
}

func (p *pluginRuntime) staticModels() map[string]any {
	return map[string]any{
		"Provider": providerID,
		"Models":   p.modelCatalog(),
	}
}

func (p *pluginRuntime) modelsForAuth() map[string]any {
	return map[string]any{
		"Provider": providerID,
		"Models":   p.modelCatalog(),
	}
}

func (p *pluginRuntime) routeModel(req rpcRequest) map[string]any {
	cfg := p.getConfig()
	requested := strings.ToLower(strings.TrimSpace(req.RequestedModel))
	srcFmt := strings.ToLower(strings.TrimSpace(req.SourceFormat))

	sparkID := strings.ToLower(prefixedModelID("muse-spark", cfg.ModelPrefix))
	img1ID := strings.ToLower(prefixedModelID("muse-image", cfg.ModelPrefix))
	img2ID := strings.ToLower(prefixedModelID("muse-image-2.0", cfg.ModelPrefix))

	if requested == sparkID {
		if srcFmt == "" {
			return map[string]any{"Handled": true, "TargetKind": "self", "Reason": "muse2api chat model"}
		}
		if norm, _, err := normalizeExecutorFormat(srcFmt); err == nil && (norm == "openai" || norm == "openai-response" || norm == "claude" || norm == "gemini") {
			return map[string]any{"Handled": true, "TargetKind": "self", "Reason": "muse2api chat model"}
		}
	}

	if requested == img1ID || requested == img2ID {
		if srcFmt == "" || srcFmt == "openai-image" {
			return map[string]any{"Handled": true, "TargetKind": "self", "Reason": "muse2api image model"}
		}
	}

	return map[string]any{"Handled": false}
}
