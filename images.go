package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

func (p *pluginRuntime) executeImage(req rpcRequest, stream bool) (any, error) {
	if stream {
		return nil, failure(http.StatusBadRequest, "streaming image generation is not supported by muse2api")
	}

	cfg := p.getConfig()
	contentType := ""
	if req.Headers != nil {
		contentType = strings.TrimSpace(req.Headers.Get("Content-Type"))
	}

	mediaType, params, _ := mime.ParseMediaType(contentType)
	var (
		endpointPath string
		outBody      []byte
		outCT        string
		err          error
	)

	if strings.EqualFold(mediaType, "multipart/form-data") {
		boundary := params["boundary"]
		if boundary == "" {
			return nil, failure(http.StatusBadRequest, "multipart boundary is missing")
		}
		endpointPath = "/v1/images/edits"
		outBody, outCT, err = rebuildImageMultipart(req.Payload, boundary, req.Model, cfg)
		if err != nil {
			return nil, err
		}
	} else {
		endpointPath, outBody, err = rebuildImageJSON(req.Payload, req.Model, cfg)
		if err != nil {
			return nil, err
		}
		outCT = "application/json"
	}

	ctx, cancel := context.WithTimeout(p.ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+endpointPath, bytes.NewReader(outBody))
	if err != nil {
		return nil, failure(http.StatusBadRequest, "invalid image request: %v", err)
	}
	httpReq.Header.Set("Content-Type", outCT)
	if cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, failure(http.StatusBadGateway, "failed to reach muse2api sidecar: %v", sanitizeErr(err, cfg.APIKey))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return nil, failure(http.StatusBadGateway, "failed to read muse2api image response: %v", sanitizeErr(err, cfg.APIKey))
	}
	if len(respBody) > maxWireBytes {
		return nil, failure(http.StatusBadGateway, "muse2api image response exceeded size limit")
	}
	if resp.StatusCode >= 400 {
		return nil, upstreamError(resp.StatusCode, respBody, cfg.APIKey)
	}

	if cfg.PublicMediaURL != "" {
		respBody = rewriteImageResponseURLs(respBody, cfg.PublicMediaURL)
	}

	return map[string]any{
		"Payload": respBody,
		"Headers": http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func rebuildImageJSON(payload []byte, reqModel string, cfg pluginConfig) (string, []byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil || doc == nil {
		return "", nil, failure(http.StatusBadRequest, "image request body must be valid JSON")
	}

	targetModel := stripModelPrefix(reqModel, cfg.ModelPrefix)
	if targetModel == "" {
		if rawModel, ok := doc["model"]; ok {
			var m string
			if json.Unmarshal(rawModel, &m) == nil {
				targetModel = stripModelPrefix(m, cfg.ModelPrefix)
			}
		}
	}
	if targetModel == "" {
		targetModel = "muse-image"
	}
	if rawModel, err := json.Marshal(targetModel); err == nil {
		doc["model"] = rawModel
	}

	if cfg.PublicMediaURL == "" {
		doc["response_format"] = json.RawMessage(`"b64_json"`)
	}

	endpoint := "/v1/images/generations"
	for _, key := range []string{"image", "images", "reference_image", "reference_images", "mask"} {
		if rawVal, ok := doc[key]; ok {
			trimmed := bytes.TrimSpace(rawVal)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("[]")) && !bytes.Equal(trimmed, []byte(`""`)) {
				endpoint = "/v1/images/edits"
				break
			}
		}
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return "", nil, failure(http.StatusInternalServerError, "failed to encode image request JSON")
	}
	return endpoint, out, nil
}

func rebuildImageMultipart(payload []byte, boundary, reqModel string, cfg pluginConfig) ([]byte, string, error) {
	mr := multipart.NewReader(bytes.NewReader(payload), boundary)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	seenModel := false
	seenRespFmt := false

	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", failure(http.StatusBadRequest, "invalid multipart image request: %v", err)
		}

		name := part.FormName()
		if name == "model" && part.FileName() == "" {
			valBytes, err := io.ReadAll(io.LimitReader(part, 4096))
			_ = part.Close()
			if err != nil {
				return nil, "", failure(http.StatusBadRequest, "failed to read model field: %v", err)
			}
			targetModel := stripModelPrefix(reqModel, cfg.ModelPrefix)
			if targetModel == "" {
				targetModel = stripModelPrefix(string(valBytes), cfg.ModelPrefix)
			}
			if targetModel == "" {
				targetModel = "muse-image"
			}
			if err := mw.WriteField("model", targetModel); err != nil {
				return nil, "", failure(http.StatusInternalServerError, "failed to write model field: %v", err)
			}
			seenModel = true
			continue
		}

		if name == "response_format" && part.FileName() == "" && cfg.PublicMediaURL == "" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			if err := mw.WriteField("response_format", "b64_json"); err != nil {
				return nil, "", failure(http.StatusInternalServerError, "failed to write response_format field: %v", err)
			}
			seenRespFmt = true
			continue
		}

		dst, err := mw.CreatePart(part.Header)
		if err != nil {
			_ = part.Close()
			return nil, "", failure(http.StatusInternalServerError, "failed to create multipart part: %v", err)
		}
		if _, err := io.Copy(dst, part); err != nil {
			_ = part.Close()
			return nil, "", failure(http.StatusBadRequest, "failed to copy multipart part: %v", err)
		}
		_ = part.Close()
	}

	if !seenModel {
		targetModel := stripModelPrefix(reqModel, cfg.ModelPrefix)
		if targetModel == "" {
			targetModel = "muse-image"
		}
		_ = mw.WriteField("model", targetModel)
	}
	if !seenRespFmt && cfg.PublicMediaURL == "" {
		_ = mw.WriteField("response_format", "b64_json")
	}

	if err := mw.Close(); err != nil {
		return nil, "", failure(http.StatusInternalServerError, "failed to finalize multipart body: %v", err)
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func rewriteImageResponseURLs(respBody []byte, publicMediaURL string) []byte {
	var doc map[string]any
	if err := json.Unmarshal(respBody, &doc); err != nil || doc == nil {
		return respBody
	}
	items, ok := doc["data"].([]any)
	if !ok || len(items) == 0 {
		return respBody
	}
	changed := false
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		if u, ok := item["url"].(string); ok && strings.HasPrefix(u, "/v1/media/") {
			item["url"] = publicMediaURL + u
			changed = true
		}
	}
	if !changed {
		return respBody
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return respBody
	}
	return out
}
