package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const maxWireBytes = 64 << 20

type hostCaller func(string, []byte) ([]byte, error)

type rpcError struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	HTTPStatus        int    `json:"http_status,omitempty"`
	Retryable         bool   `json:"retryable,omitempty"`
	RetryAfterSeconds int64  `json:"retry_after_seconds,omitempty"`
}

type statusError struct {
	status    int
	code      string
	message   string
	retryable bool
}

func (e *statusError) Error() string { return e.message }

func failure(status int, format string, args ...any) error {
	return &statusError{
		status:    status,
		code:      "muse2api_error",
		message:   fmt.Sprintf(format, args...),
		retryable: status == http.StatusTooManyRequests || status >= http.StatusInternalServerError,
	}
}

func failureWithCode(status int, code, msg string, retryable bool) error {
	if code == "" {
		code = "muse2api_error"
	}
	return &statusError{
		status:    status,
		code:      code,
		message:   msg,
		retryable: retryable,
	}
}

func errorStatus(err error) int {
	var se *statusError
	if errors.As(err, &se) && se != nil && se.status > 0 {
		return se.status
	}
	if errors.Is(err, context.Canceled) {
		return 499
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func okEnvelope(value any) []byte {
	var raw json.RawMessage
	if value == nil {
		raw = json.RawMessage(`{}`)
	} else {
		b, err := json.Marshal(value)
		if err != nil {
			return errorEnvelope(failure(http.StatusInternalServerError, "failed to encode plugin response: %v", err))
		}
		raw = b
	}
	out, _ := json.Marshal(map[string]any{
		"ok":     true,
		"result": raw,
	})
	return out
}

func errorEnvelope(err error) []byte {
	rpcErr := &rpcError{
		Code:       "muse2api_error",
		Message:    err.Error(),
		HTTPStatus: errorStatus(err),
	}
	var se *statusError
	if errors.As(err, &se) && se != nil {
		if se.code != "" {
			rpcErr.Code = se.code
		}
		rpcErr.Retryable = se.retryable
	}
	out, _ := json.Marshal(map[string]any{
		"ok":    false,
		"error": rpcErr,
	})
	return out
}

type rpcRequest struct {
	ConfigYAML []byte `json:"config_yaml"`

	BasePath         string
	ResourceBasePath string
	Method           string
	Path             string
	Headers          http.Header
	Query            url.Values
	Body             []byte

	Model          string
	RequestedModel string
	SourceFormat   string
	Format         string
	Alt            string
	Payload        []byte
	Metadata       map[string]any
	StreamID       string `json:"stream_id"`
	HostCallbackID string `json:"host_callback_id"`
}

func parseRPCRequest(raw []byte) (rpcRequest, error) {
	if len(raw) == 0 {
		return rpcRequest{}, nil
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcRequest{}, failure(http.StatusBadRequest, "invalid plugin request JSON: %v", err)
	}
	return req, nil
}

type pluginRuntime struct {
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.RWMutex
	closed         bool
	cfg            pluginConfig
	managementBase string
	resourceBase   string
	httpClient     *http.Client
}

func newRuntime() *pluginRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &pluginRuntime{
		ctx:    ctx,
		cancel: cancel,
		cfg:    defaultPluginConfig(),
		httpClient: &http.Client{
			Transport: transport,
		},
	}
}

func (p *pluginRuntime) stop() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
}

func (p *pluginRuntime) isClosed() bool {
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	return closed
}

func (p *pluginRuntime) getConfig() pluginConfig {
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	return cfg
}

func (p *pluginRuntime) setConfig(cfg pluginConfig) {
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
}

func dispatch(p *pluginRuntime, method string, raw json.RawMessage, host hostCaller) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			out = errorEnvelope(failure(http.StatusInternalServerError, "muse2api plugin panic: %v", r))
		}
	}()

	if p == nil {
		return errorEnvelope(failure(http.StatusInternalServerError, "muse2api plugin runtime is nil"))
	}

	req, err := parseRPCRequest(raw)
	if err != nil {
		return errorEnvelope(err)
	}

	if method == "plugin.shutdown" {
		p.stop()
		return okEnvelope(map[string]any{})
	}
	if method == "plugin.quiesce" {
		return okEnvelope(map[string]any{})
	}

	if p.isClosed() {
		return errorEnvelope(failure(http.StatusServiceUnavailable, "muse2api plugin is shut down"))
	}

	switch method {
	case "plugin.register", "plugin.reconfigure":
		cfg, err := parseConfigYAML(req.ConfigYAML)
		if err != nil {
			return errorEnvelope(failure(http.StatusBadRequest, "%v", err))
		}
		p.setConfig(cfg)
		return okEnvelope(registrationResponse())
	case "auth.identifier":
		return okEnvelope(p.authIdentifier())
	case "auth.parse":
		var parseReq authParseRPCRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &parseReq); err != nil {
				return errorEnvelope(failure(http.StatusBadRequest, "invalid auth.parse request JSON: %v", err))
			}
		}
		return okEnvelope(p.parseAuth(parseReq))
	case "auth.login.start":
		res, err := p.startAuthLogin()
		if err != nil {
			return errorEnvelope(err)
		}
		return okEnvelope(res)
	case "auth.login.poll":
		return okEnvelope(p.pollAuthLogin())
	case "auth.refresh":
		var refreshReq authRefreshRPCRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &refreshReq); err != nil {
				return errorEnvelope(failure(http.StatusBadRequest, "invalid auth.refresh request JSON: %v", err))
			}
		}
		return okEnvelope(p.refreshAuth(refreshReq))
	case "model.static":
		return okEnvelope(p.staticModels())
	case "model.for_auth":
		return okEnvelope(p.modelsForAuth())
	case "model.register":
		return okEnvelope(p.registerModels())
	case "model.route":
		return okEnvelope(p.routeModel(req))
	case "executor.identifier":
		return okEnvelope(map[string]any{"identifier": providerID})
	case "executor.execute":
		res, err := p.execute(req, false, host)
		if err != nil {
			return errorEnvelope(err)
		}
		return okEnvelope(res)
	case "executor.execute_stream":
		res, err := p.execute(req, true, host)
		if err != nil {
			return errorEnvelope(err)
		}
		return okEnvelope(res)
	case "executor.count_tokens":
		res, err := p.countTokens(req)
		if err != nil {
			return errorEnvelope(err)
		}
		return okEnvelope(res)
	case "management.register":
		return okEnvelope(p.registerManagement(req))
	case "management.handle":
		res, err := p.handleManagement(req)
		if err != nil {
			return errorEnvelope(err)
		}
		return okEnvelope(res)
	default:
		return errorEnvelope(failureWithCode(http.StatusBadRequest, "unknown_method", "unknown method: "+method, false))
	}
}
