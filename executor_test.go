package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestExecutorChatResponsesMessagesAndStream(t *testing.T) {
	const testKey = "muse-secret-key-123"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
			http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)

		switch r.URL.Path {
		case "/v1/chat/completions":
			if got := r.Header.Get("X-Session-Id"); got != "" && got != "sess-abc" {
				http.Error(w, `{"error":"bad session header"}`, http.StatusBadRequest)
				return
			}
			if got := r.Header.Get("X-Muse2api-Tool-Protocol"); got != "0" && got != "1" {
				http.Error(w, `{"error":"missing tool protocol header"}`, http.StatusBadRequest)
				return
			}
			if doc["model"] != "muse-spark" {
				http.Error(w, `{"error":"bad model"}`, http.StatusBadRequest)
				return
			}
			if doc["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n"))
				if fl != nil {
					fl.Flush()
				}
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Muse2api-Usage", "estimated")
			_, _ = w.Write([]byte(`{"id":"cmpl-1","choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
		case "/v1/responses":
			if doc["model"] != "muse-spark" {
				http.Error(w, `{"error":"bad model"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp-1","output_text":"OK"}`))
		case "/v1/messages":
			if r.Header.Get("anthropic-version") != "2023-06-01" {
				http.Error(w, `{"error":"missing anthropic-version"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg-1","type":"message","content":[{"type":"text","text":"OK"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + testKey + "\nmodel_prefix: muse\n"),
	})
	if ok, _, errObj := decodeEnvelope(t, dispatch(rt, "plugin.register", regReq, nil)); !ok {
		t.Fatalf("register failed: %+v", errObj)
	}

	// 1. Sync OpenAI chat completions (including session-affinity headers)
	chatReq, _ := json.Marshal(map[string]any{
		"Model":  "muse/muse-spark",
		"Format": "openai",
		"Headers": http.Header{
			"X-Session-Id":      {"sess-abc"},
			"X-Conversation-Id": {"conv-1"},
			"X-Thread-Id":       {"thread-1"},
		},
		"Payload": []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hi"}]}`),
	})
	ok, res, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute", chatReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("chat sync failed: %+v", errObj)
	}
	payloadBytes, _ := base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), `"OK"`) {
		t.Fatalf("unexpected chat payload: %s", string(payloadBytes))
	}

	// 2. OpenAI responses
	respReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "openai-response",
		"Payload": []byte(`{"model":"muse/muse-spark","input":"hi"}`),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", respReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("responses failed: %+v", errObj)
	}

	// 3. Anthropic messages
	msgReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "claude",
		"Payload": []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hi"}]}`),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", msgReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("claude messages failed: %+v", errObj)
	}

	// 4. Streaming SSE
	var mu sync.Mutex
	var emitted []string
	closedCh := make(chan struct{})
	host := func(method string, payload []byte) ([]byte, error) {
		switch method {
		case "host.stream.emit":
			var req struct {
				StreamID string `json:"stream_id"`
				Payload  []byte `json:"payload"`
			}
			_ = json.Unmarshal(payload, &req)
			mu.Lock()
			emitted = append(emitted, string(req.Payload))
			mu.Unlock()
			return []byte(`{}`), nil
		case "host.stream.close":
			close(closedCh)
			return []byte(`{}`), nil
		default:
			return []byte(`{}`), nil
		}
	}

	streamReq, _ := json.Marshal(map[string]any{
		"Model":     "muse/muse-spark",
		"Format":    "openai",
		"stream_id": "stream-1",
		"Payload":   []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hi"}]}`),
	})
	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute_stream", streamReq, host))
	if !ok || errObj != nil {
		t.Fatalf("execute_stream failed: %+v", errObj)
	}
	<-closedCh
	mu.Lock()
	defer mu.Unlock()
	if len(emitted) < 2 {
		t.Fatalf("expected >= 2 SSE chunks, got %d: %v", len(emitted), emitted)
	}
	if !strings.Contains(emitted[0], "Hello") || !strings.Contains(emitted[1], "[DONE]") {
		t.Fatalf("unexpected SSE chunks: %v", emitted)
	}
}

func TestExecutorUpstreamErrorsDoNotLeakSecret(t *testing.T) {
	const testKey = "super-secret-muse-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"rate limited for ` + testKey + `"}`))
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + testKey + "\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	chatReq, _ := json.Marshal(map[string]any{
		"Model":     "muse/muse-spark",
		"Format":    "openai",
		"stream_id": "stream-err",
		"Payload":   []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hi"}]}`),
	})
	ok, _, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute_stream", chatReq, func(string, []byte) ([]byte, error) {
		return []byte(`{}`), nil
	}))
	if ok || errObj == nil {
		t.Fatalf("expected error on 429")
	}
	if errObj.HTTPStatus != http.StatusTooManyRequests || !errObj.Retryable {
		t.Fatalf("expected 429 retryable error, got %+v", errObj)
	}
	if strings.Contains(errObj.Message, testKey) {
		t.Fatalf("error message leaked API key: %s", errObj.Message)
	}
}

func TestExecutorToolProtocolHeader(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("X-Muse2api-Tool-Protocol"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()

	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: k\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	chatReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "openai",
		"Payload": []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hi"}]}`),
	})
	if ok, _, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute", chatReq, nil)); !ok || errObj != nil {
		t.Fatalf("default execute failed: %+v", errObj)
	}

	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: k\ntool_protocol: false\n"),
	})
	dispatch(rt, "plugin.reconfigure", reconfReq, nil)
	if ok, _, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute", chatReq, nil)); !ok || errObj != nil {
		t.Fatalf("disabled execute failed: %+v", errObj)
	}

	if len(seen) != 2 || seen[0] != "1" || seen[1] != "0" {
		t.Fatalf("expected X-Muse2api-Tool-Protocol [1, 0], got %v", seen)
	}
}

func TestExecutorGeminiCompactAndCountTokens(t *testing.T) {
	const testKey = "muse-v213-key"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)

		switch r.URL.Path {
		case "/v1beta/models/muse-spark:generateContent":
			if _, hasModel := doc["model"]; hasModel {
				http.Error(w, `{"error":"unexpected model field in gemini payload"}`, http.StatusBadRequest)
				return
			}
			if _, hasContents := doc["contents"]; !hasContents {
				http.Error(w, `{"error":"missing contents"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Gemini OK"}]}}]}`))
		case "/v1beta/models/muse-spark:streamGenerateContent":
			if r.URL.Query().Get("alt") != "sse" {
				http.Error(w, `{"error":"expected alt=sse"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Hi\"}]}}]}\n\n"))
		case "/v1/responses/compact":
			if doc["model"] != "muse-spark" {
				http.Error(w, `{"error":"bad compact model"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_compact_1","object":"response.compaction","output":[]}`))
		case "/v1/messages/count_tokens":
			if doc["model"] != "muse-spark" {
				http.Error(w, `{"error":"bad count_tokens model"}`, http.StatusBadRequest)
				return
			}
			if r.Header.Get("anthropic-version") != "2023-06-01" {
				http.Error(w, `{"error":"missing anthropic-version"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\napi_key: " + testKey + "\nmodel_prefix: muse\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	// 1. Gemini sync (wrapped CLIProxyAPI envelope unwraps to {"contents": ...})
	gemReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "gemini",
		"Payload": []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	})
	ok, res, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute", gemReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("gemini sync failed: %+v", errObj)
	}
	gemBody, _ := base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(gemBody), `"Gemini OK"`) {
		t.Fatalf("unexpected gemini response: %s", string(gemBody))
	}

	// 2. Gemini streaming
	var mu sync.Mutex
	var emitted []string
	closedCh := make(chan struct{})
	host := func(method string, payload []byte) ([]byte, error) {
		switch method {
		case "host.stream.emit":
			var r struct {
				Payload []byte `json:"payload"`
			}
			_ = json.Unmarshal(payload, &r)
			mu.Lock()
			emitted = append(emitted, string(r.Payload))
			mu.Unlock()
		case "host.stream.close":
			close(closedCh)
		}
		return []byte(`{}`), nil
	}
	gemStreamReq, _ := json.Marshal(map[string]any{
		"Model":     "muse/muse-spark",
		"Format":    "gemini",
		"stream_id": "gem-stream-1",
		"Payload":   []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	})
	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute_stream", gemStreamReq, host))
	if !ok || errObj != nil {
		t.Fatalf("gemini stream failed: %+v", errObj)
	}
	<-closedCh
	mu.Lock()
	if len(emitted) == 0 || !strings.Contains(emitted[0], `"Hi"`) {
		t.Fatalf("unexpected gemini SSE chunks: %v", emitted)
	}
	mu.Unlock()

	// 3. Responses compact (sync succeeds, stream rejected)
	compactReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "openai-response",
		"Alt":     "responses/compact",
		"Payload": []byte(`{"model":"muse/muse-spark","input":[{"role":"user","content":"long chat"}]}`),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", compactReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("responses compact failed: %+v", errObj)
	}
	compactBody, _ := base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(compactBody), `"response.compaction"`) {
		t.Fatalf("unexpected compact response: %s", string(compactBody))
	}

	compactStreamReq, _ := json.Marshal(map[string]any{
		"Model":     "muse/muse-spark",
		"Format":    "openai-response",
		"Alt":       "responses/compact",
		"stream_id": "compact-stream",
		"Payload":   []byte(`{"model":"muse/muse-spark","input":"hi"}`),
	})
	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute_stream", compactStreamReq, host))
	if ok || errObj == nil || errObj.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 for streaming responses/compact, got ok=%v err=%+v", ok, errObj)
	}

	// 4. Anthropic count_tokens
	countReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "claude",
		"Payload": []byte(`{"model":"muse/muse-spark","messages":[{"role":"user","content":"hello"}]}`),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.count_tokens", countReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("claude count_tokens failed: %+v", errObj)
	}
	countBody, _ := base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(countBody), `"input_tokens":42`) {
		t.Fatalf("unexpected count_tokens response: %s", string(countBody))
	}

	// 5. Unsupported format count_tokens returns 501 non-retryable
	badCountReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-spark",
		"Format":  "gemini",
		"Payload": []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	})
	ok, _, errObj = decodeEnvelope(t, dispatch(rt, "executor.count_tokens", badCountReq, nil))
	if ok || errObj == nil || errObj.HTTPStatus != http.StatusNotImplemented || errObj.Retryable {
		t.Fatalf("expected 501 non-retryable for gemini count_tokens, got ok=%v err=%+v", ok, errObj)
	}
}
