package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func normalizeExecutorFormat(format string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "openai", "chat-completions", "chat_completions", "openai-chat-completions", "openai_chat_completions":
		return "openai", "/v1/chat/completions", nil
	case "openai-response", "openai-responses", "responses":
		return "openai-response", "/v1/responses", nil
	case "claude", "anthropic", "messages":
		return "claude", "/v1/messages", nil
	case "openai-image":
		return "openai-image", "", nil
	default:
		return "", "", failure(http.StatusBadRequest, "unsupported executor format %q", format)
	}
}

func rewriteJSONModel(payload []byte, targetModel string, forceStream *bool) ([]byte, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, failure(http.StatusBadRequest, "request payload is empty")
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil || doc == nil {
		return nil, failure(http.StatusBadRequest, "request payload must be a JSON object")
	}
	if targetModel != "" {
		rawModel, err := json.Marshal(targetModel)
		if err != nil {
			return nil, failure(http.StatusBadRequest, "invalid model name")
		}
		doc["model"] = rawModel
	}
	if forceStream != nil {
		if *forceStream {
			doc["stream"] = json.RawMessage("true")
		} else {
			doc["stream"] = json.RawMessage("false")
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, failure(http.StatusInternalServerError, "failed to encode request payload")
	}
	return out, nil
}

func (p *pluginRuntime) execute(req rpcRequest, stream bool, host hostCaller) (any, error) {
	if len(req.Payload) > maxWireBytes {
		return nil, failure(http.StatusRequestEntityTooLarge, "request payload exceeds size limit")
	}

	rawFormat := req.Format
	if strings.TrimSpace(rawFormat) == "" && strings.TrimSpace(req.SourceFormat) != "" {
		rawFormat = req.SourceFormat
	}
	normFormat, endpointPath, err := normalizeExecutorFormat(rawFormat)
	if err != nil {
		return nil, err
	}
	if normFormat == "openai-image" {
		return p.executeImage(req, stream)
	}

	if stream {
		if strings.TrimSpace(req.StreamID) == "" {
			return nil, failure(http.StatusBadRequest, "host stream_id is required for streaming execution")
		}
		if host == nil {
			return nil, failure(http.StatusInternalServerError, "host callback is unavailable for streaming execution")
		}
	}

	cfg := p.getConfig()
	targetModel := stripModelPrefix(req.Model, cfg.ModelPrefix)
	if targetModel == "" {
		// Fall back to model inside payload if req.Model was omitted.
		var probe struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(req.Payload, &probe)
		targetModel = stripModelPrefix(probe.Model, cfg.ModelPrefix)
	}
	if targetModel == "" {
		targetModel = "muse-spark"
	}

	var forceStream *bool
	if stream {
		t := true
		forceStream = &t
	}
	bodyBytes, err := rewriteJSONModel(req.Payload, targetModel, forceStream)
	if err != nil {
		return nil, err
	}

	upstreamURL := cfg.BaseURL + endpointPath
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if stream {
		// Streaming responses may stay open for the full generation; use runtime ctx + transport dial/TLS timeouts.
		ctx, cancel := context.WithTimeout(p.ctx, timeout+60*time.Second)
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
		if err != nil {
			cancel()
			return nil, failure(http.StatusBadRequest, "invalid upstream request: %v", err)
		}
		applyUpstreamHeaders(httpReq, req.Headers, cfg, normFormat)

		resp, err := p.httpClient.Do(httpReq)
		if err != nil {
			cancel()
			return nil, failure(http.StatusBadGateway, "failed to reach muse2api sidecar: %v", sanitizeErr(err, cfg.APIKey))
		}
		if resp.StatusCode >= 400 {
			defer resp.Body.Close()
			defer cancel()
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return nil, upstreamError(resp.StatusCode, errBody, cfg.APIKey)
		}

		go func() {
			defer cancel()
			streamUpstreamSSE(ctx, host, req.StreamID, resp.Body)
		}()

		respHeaders := http.Header{
			"Content-Type":  {"text/event-stream"},
			"Cache-Control": {"no-cache"},
		}
		if usageHdr := resp.Header.Get("X-Muse2api-Usage"); usageHdr != "" {
			respHeaders.Set("X-Muse2api-Usage", usageHdr)
		}
		return map[string]any{
			"headers": respHeaders,
		}, nil
	}

	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, failure(http.StatusBadRequest, "invalid upstream request: %v", err)
	}
	applyUpstreamHeaders(httpReq, req.Headers, cfg, normFormat)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, failure(http.StatusBadGateway, "failed to reach muse2api sidecar: %v", sanitizeErr(err, cfg.APIKey))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return nil, failure(http.StatusBadGateway, "failed to read muse2api response: %v", sanitizeErr(err, cfg.APIKey))
	}
	if len(respBody) > maxWireBytes {
		return nil, failure(http.StatusBadGateway, "muse2api response exceeded size limit")
	}
	if resp.StatusCode >= 400 {
		return nil, upstreamError(resp.StatusCode, respBody, cfg.APIKey)
	}

	respHeaders := filterUpstreamHeaders(resp.Header)
	return map[string]any{
		"Payload": respBody,
		"Headers": respHeaders,
	}, nil
}

func applyUpstreamHeaders(httpReq *http.Request, inbound http.Header, cfg pluginConfig, normFormat string) {
	httpReq.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	if cfg.ToolProtocol {
		httpReq.Header.Set("X-Muse2api-Tool-Protocol", "1")
	} else {
		httpReq.Header.Set("X-Muse2api-Tool-Protocol", "0")
	}
	if inbound != nil {
		if accept := strings.TrimSpace(inbound.Get("Accept")); accept != "" {
			httpReq.Header.Set("Accept", accept)
		}
		if normFormat == "claude" {
			if ver := strings.TrimSpace(inbound.Get("Anthropic-Version")); ver != "" {
				httpReq.Header.Set("anthropic-version", ver)
			}
		}
		if sid := strings.TrimSpace(inbound.Get("X-Session-Id")); sid != "" {
			httpReq.Header.Set("X-Session-Id", sid)
		} else if sid := strings.TrimSpace(inbound.Get("Session-Id")); sid != "" {
			httpReq.Header.Set("X-Session-Id", sid)
		} else if sid := strings.TrimSpace(inbound.Get("Session_id")); sid != "" {
			httpReq.Header.Set("X-Session-Id", sid)
		}
		if cid := strings.TrimSpace(inbound.Get("X-Conversation-Id")); cid != "" {
			httpReq.Header.Set("X-Conversation-Id", cid)
		}
		if tid := strings.TrimSpace(inbound.Get("X-Thread-Id")); tid != "" {
			httpReq.Header.Set("X-Thread-Id", tid)
		}
	}
	if normFormat == "claude" && httpReq.Header.Get("anthropic-version") == "" {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	}
}

func filterUpstreamHeaders(src http.Header) http.Header {
	out := http.Header{}
	ct := strings.TrimSpace(src.Get("Content-Type"))
	if ct == "" {
		ct = "application/json"
	}
	out.Set("Content-Type", ct)
	if usage := strings.TrimSpace(src.Get("X-Muse2api-Usage")); usage != "" {
		out.Set("X-Muse2api-Usage", usage)
	}
	return out
}

func streamUpstreamSSE(ctx context.Context, host hostCaller, streamID string, body io.ReadCloser) {
	defer body.Close()

	var streamErr error
	defer func() {
		closePayload := map[string]any{
			"stream_id": streamID,
		}
		if streamErr != nil {
			closePayload["error"] = streamErr.Error()
			closePayload["error_detail"] = &rpcError{
				Code:       "muse2api_stream_error",
				Message:    streamErr.Error(),
				HTTPStatus: errorStatus(streamErr),
				Retryable:  false,
			}
		}
		rawClose, _ := json.Marshal(closePayload)
		_, _ = host("host.stream.close", rawClose)
	}()

	reader := bufio.NewReaderSize(body, 64*1024)
	var eventBuf bytes.Buffer

	emitEvent := func() bool {
		if eventBuf.Len() == 0 {
			return true
		}
		payloadBytes := append([]byte(nil), eventBuf.Bytes()...)
		eventBuf.Reset()

		emitReq, err := json.Marshal(map[string]any{
			"stream_id": streamID,
			"payload":   payloadBytes,
		})
		if err != nil {
			streamErr = err
			return false
		}
		if _, err := host("host.stream.emit", emitReq); err != nil {
			// Host closed or client disconnected; stop reading upstream.
			return false
		}
		return true
	}

	for {
		if ctx.Err() != nil {
			streamErr = ctx.Err()
			return
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			eventBuf.Write(line)
			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				if !emitEvent() {
					return
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if eventBuf.Len() > 0 {
					eventBuf.WriteString("\n\n")
					_ = emitEvent()
				}
				return
			}
			streamErr = failure(http.StatusBadGateway, "upstream SSE stream interrupted: %v", err)
			return
		}
	}
}

func upstreamError(status int, body []byte, secret string) error {
	msg := extractUpstreamErrorMessage(body)
	if msg == "" {
		msg = fmt.Sprintf("muse2api returned HTTP %d", status)
	}
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[redacted]")
	}
	code := "muse2api_upstream_error"
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		code = "muse2api_auth_error"
	case http.StatusTooManyRequests:
		code = "muse2api_rate_limited"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		code = "muse2api_invalid_request"
	}
	return failureWithCode(status, code, msg, status == http.StatusTooManyRequests || status >= http.StatusInternalServerError)
}

func extractUpstreamErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var parsed struct {
		Detail any `json:"detail"`
		Error  any `json:"error"`
	}
	if json.Unmarshal(trimmed, &parsed) == nil {
		switch v := parsed.Error.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		case map[string]any:
			if m, ok := v["message"].(string); ok && strings.TrimSpace(m) != "" {
				return strings.TrimSpace(m)
			}
		}
		if s, ok := parsed.Detail.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if arr, ok := parsed.Detail.([]any); ok && len(arr) > 0 {
			if first, ok := arr[0].(map[string]any); ok {
				if m, ok := first["msg"].(string); ok && strings.TrimSpace(m) != "" {
					return strings.TrimSpace(m)
				}
			}
		}
	}
	s := string(trimmed)
	if len(s) > 400 {
		s = s[:400] + "..."
	}
	return s
}

func sanitizeErr(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), secret, "[redacted]")
	return errors.New(msg)
}
