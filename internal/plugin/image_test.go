package plugin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestImageModelRejectedOnChatAndCountTokensEndpoints(t *testing.T) {
	cfg := config.Default()
	cfg.ImageGenerationEnabled = true
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })

	chatPayload := []byte(`{"model":"nano-banana","messages":[{"role":"user","content":"hi"}]}`)
	cases := []struct {
		name   string
		method string
		model  string
	}{
		{"non_stream_chat", pluginabi.MethodExecutorExecute, "nano-banana"},
		{"stream_chat", pluginabi.MethodExecutorExecuteStream, "agy/" + "nano-banana"},
		{"count_tokens", pluginabi.MethodExecutorCountTokens, "nano-banana"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(pluginabi.ExecutorRequest{
				Model:   tc.model,
				Format:  "chat-completions",
				Payload: chatPayload,
			})
			_, err := HandleMethod(tc.method, raw)
			if err == nil {
				t.Fatalf("expected %s with %s to fail", tc.method, tc.model)
			}
			pe := pluginabi.AsError(err)
			if pe.Code != pluginabi.ErrorCodeRequestScoped || pe.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("got %s/%d, want %s/400", pe.Code, pe.HTTPStatus, pluginabi.ErrorCodeRequestScoped)
			}
			if !strings.Contains(pe.Message, "/v1/images/generations") {
				t.Fatalf("expected clear endpoint error message, got %q", pe.Message)
			}
		})
	}
}

func TestImageDisabledByDefaultRejectsEndpoints(t *testing.T) {
	t.Cleanup(func() { SetConfig(config.Default()) })
	SetConfig(config.Default())

	cases := []struct {
		name   string
		method string
		format string
		model  string
	}{
		{"execute_openai_image", pluginabi.MethodExecutorExecute, acp.ImageFormat, "nano-banana"},
		{"execute_chat_nano_banana", pluginabi.MethodExecutorExecute, "chat-completions", "nano-banana"},
		{"stream_openai_image", pluginabi.MethodExecutorExecuteStream, acp.ImageFormat, "nano-banana"},
		{"count_tokens_nano_banana", pluginabi.MethodExecutorCountTokens, "chat-completions", "nano-banana"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(pluginabi.ExecutorRequest{
				Model:   tc.model,
				Format:  tc.format,
				Payload: []byte(`{"model":"nano-banana","prompt":"test"}`),
			})
			_, err := HandleMethod(tc.method, raw)
			if err == nil {
				t.Fatalf("expected %s to fail when image_generation_enabled is false", tc.method)
			}
			pe := pluginabi.AsError(err)
			if pe.Code != pluginabi.ErrorCodeModelNotFound || pe.HTTPStatus != http.StatusNotFound {
				t.Fatalf("got %s/%d, want %s/404", pe.Code, pe.HTTPStatus, pluginabi.ErrorCodeModelNotFound)
			}
		})
	}
}

func TestImageUnknownModelRejectedWith404(t *testing.T) {
	t.Cleanup(func() { SetConfig(config.Default()) })
	cfg := config.Default()
	cfg.ImageGenerationEnabled = true
	cfg.Mode = config.ModeACP
	SetConfig(cfg)

	cases := []struct {
		name      string
		reqModel  string
		bodyModel string
	}{
		{"unknown_req_model", "gpt-image-1", ""},
		{"unknown_body_model", "nano-banana", "dall-e-3"},
		{"mismatched_req_model", "gpt-image-1", "nano-banana"},
		{"empty_both_models", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"model":  tc.bodyModel,
				"prompt": "a red apple",
			})
			_, err := acp.ExecuteImage(pluginabi.ExecutorRequest{
				Model:   tc.reqModel,
				Format:  acp.ImageFormat,
				Payload: body,
			})
			if err == nil {
				t.Fatalf("expected 404 model_not_found")
			}
			pe := pluginabi.AsError(err)
			if pe.Code != pluginabi.ErrorCodeModelNotFound || pe.HTTPStatus != http.StatusNotFound {
				t.Fatalf("got %s/%d, want %s/404", pe.Code, pe.HTTPStatus, pluginabi.ErrorCodeModelNotFound)
			}
		})
	}

	streamRaw, _ := json.Marshal(pluginabi.ExecutorRequest{
		Model:   "gpt-image-1",
		Format:  acp.ImageFormat,
		Payload: []byte(`{"model":"gpt-image-1","prompt":"a red apple"}`),
	})
	_, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, streamRaw)
	if err == nil {
		t.Fatalf("expected streaming unknown image model to fail")
	}
	pe := pluginabi.AsError(err)
	if pe.Code != pluginabi.ErrorCodeModelNotFound || pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("stream got %s/%d, want %s/404", pe.Code, pe.HTTPStatus, pluginabi.ErrorCodeModelNotFound)
	}
}

func TestImageCatalogAndStream(t *testing.T) {
	cfg := config.Default()
	cfg.ImageGenerationEnabled = true
	cfg.Mode = config.ModeACPThin
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(config.Default()) })
	stale := []pluginabi.ModelInfo{{ID: "nano-banana"}, {ID: "agy/nano-banana"}, {ID: "chat"}}
	for _, mode := range []string{config.ModePrint, config.ModeACPThin, config.ModeACPFat} {
		cfg.Mode = mode
		got := acp.ImageCatalog(cfg, stale)
		if len(got) == 0 || got[0].ID != "chat" || (cfg.IsACP() && (len(got) != 2 || got[1].Type != "openai-image")) || (!cfg.IsACP() && len(got) != 1) {
			t.Fatalf("%s: %+v", mode, got)
		}
	}
	req, _ := json.Marshal(pluginabi.ExecutorRequest{Model: "nano-banana", Format: "openai-image", OriginalRequest: []byte("--multipart"), Headers: http.Header{"Content-Type": {"multipart/form-data; boundary=multipart"}}})
	_, err := HandleMethod(pluginabi.MethodExecutorExecuteStream, req)
	if err == nil || pluginabi.AsError(err).Code != pluginabi.ErrorCodeRequestScoped || pluginabi.AsError(err).HTTPStatus != 400 {
		t.Fatalf("image stream: %v", err)
	}
}
