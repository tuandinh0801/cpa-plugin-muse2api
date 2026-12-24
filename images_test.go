package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestImagesJSONAndMultipartAndURLRewrite(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/generations":
			var doc map[string]any
			_ = json.NewDecoder(r.Body).Decode(&doc)
			if doc["model"] != "muse-image-2.0" {
				http.Error(w, "unexpected model", http.StatusBadRequest)
				return
			}
			if doc["response_format"] == "b64_json" {
				_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"AAAA"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"/v1/media/out.webp"}]}`))
		case "/v1/images/edits":
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/form-data") {
				_, params, _ := mime.ParseMediaType(ct)
				mr := multipart.NewReader(r.Body, params["boundary"])
				gotModel := ""
				gotFmt := ""
				gotFile := ""
				for {
					p, err := mr.NextPart()
					if err == io.EOF {
						break
					}
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					b, _ := io.ReadAll(p)
					switch p.FormName() {
					case "model":
						gotModel = string(b)
					case "response_format":
						gotFmt = string(b)
					case "image":
						gotFile = string(b)
					}
				}
				if gotModel != "muse-image" || gotFmt != "b64_json" || gotFile != "PNGDATA" {
					http.Error(w, "invalid multipart fields", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"created":2,"data":[{"b64_json":"BBBB"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"created":3,"data":[{"b64_json":"CCCC"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newRuntime()
	defer rt.stop()
	regReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\nmodel_prefix: muse\n"),
	})
	dispatch(rt, "plugin.register", regReq, nil)

	// 1. JSON generations -> forces b64_json when public_media_url is empty
	genReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-image-2.0",
		"Format":  "openai-image",
		"Payload": []byte(`{"model":"muse/muse-image-2.0","prompt":"a cat","response_format":"url"}`),
	})
	ok, res, errObj := decodeEnvelope(t, dispatch(rt, "executor.execute", genReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("image generation failed: %+v", errObj)
	}
	payloadBytes, _ := base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), `"AAAA"`) {
		t.Fatalf("unexpected image generation payload: %s", string(payloadBytes))
	}

	// 2. JSON edits routing when images field present
	editJSONReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-image",
		"Format":  "openai-image",
		"Payload": []byte(`{"model":"muse/muse-image","prompt":"edit","images":["data:image/png;base64,AAAA"]}`),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", editJSONReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("image json edit failed: %+v", errObj)
	}
	payloadBytes, _ = base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), `"CCCC"`) {
		t.Fatalf("unexpected image edit payload: %s", string(payloadBytes))
	}

	// 3. Multipart edits
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("model", "muse/muse-image")
	_ = mw.WriteField("prompt", "edit this")
	fw, _ := mw.CreateFormFile("image", "test.png")
	_, _ = fw.Write([]byte("PNGDATA"))
	_ = mw.Close()

	mpReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-image",
		"Format":  "openai-image",
		"Headers": http.Header{"Content-Type": {mw.FormDataContentType()}},
		"Payload": mpBuf.Bytes(),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", mpReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("multipart image edit failed: %+v", errObj)
	}
	payloadBytes, _ = base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), `"BBBB"`) {
		t.Fatalf("unexpected multipart image edit payload: %s", string(payloadBytes))
	}

	// 3b. Multipart edits with aliased model in body -> req.Model takes precedence
	var aliasMpBuf bytes.Buffer
	amw := multipart.NewWriter(&aliasMpBuf)
	_ = amw.WriteField("model", "my-custom-image-alias")
	_ = amw.WriteField("prompt", "edit this")
	afw, _ := amw.CreateFormFile("image", "test.png")
	_, _ = afw.Write([]byte("PNGDATA"))
	_ = amw.Close()

	aliasMpReq, _ := json.Marshal(map[string]any{
		"Model":   "muse/muse-image",
		"Format":  "openai-image",
		"Headers": http.Header{"Content-Type": {amw.FormDataContentType()}},
		"Payload": aliasMpBuf.Bytes(),
	})
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", aliasMpReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("aliased multipart image edit failed: %+v", errObj)
	}
	payloadBytes, _ = base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), `"BBBB"`) {
		t.Fatalf("unexpected aliased multipart image edit payload: %s", string(payloadBytes))
	}

	// 4. With public_media_url configured, relative /v1/media/* URLs are rewritten.
	reconfReq, _ := json.Marshal(map[string]any{
		"config_yaml": []byte("base_url: " + srv.URL + "\npublic_media_url: https://muse-admin.example.com/\n"),
	})
	dispatch(rt, "plugin.reconfigure", reconfReq, nil)
	ok, res, errObj = decodeEnvelope(t, dispatch(rt, "executor.execute", genReq, nil))
	if !ok || errObj != nil {
		t.Fatalf("image generation with public_media_url failed: %+v", errObj)
	}
	payloadBytes, _ = base64.StdEncoding.DecodeString(res["Payload"].(string))
	if !strings.Contains(string(payloadBytes), "https://muse-admin.example.com/v1/media/out.webp") {
		t.Fatalf("expected rewritten media url, got: %s", string(payloadBytes))
	}
}
