package plugin

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/acp"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestExecutorRejectsUnsupportedSearchLimits(t *testing.T) {
	for field, original := range map[string]string{
		"allowed_domains":         `{"tools":[{"type":"web_search_20250305","allowed_domains":["example.org"]}]}`,
		"blocked_domains":         `{"request":{"tools":[{"type":"web_search_20250305","blocked_domains":["example.org"]}]}}`,
		"max_uses":                `{"tools":[{"type":"web_search"},{"type":"web_search_20250305","max_uses":5}]}`,
		"filters":                 `{"tools":[{"type":"web_search","filters":["example.org"]}]}`,
		"filters.allowed_domains": `{"tools":[{"type":"web_search","filters":{"allowed_domains":["example.org"]}}]}`,
		"filters.blocked_domains": `{"request":{"tools":[{"type":"web_search","filters":{"blocked_domains":["example.org"]}}]}}`,
	} {
		body, err := json.Marshal(pluginabi.ExecutorRequest{
			OriginalRequest: []byte(original),
			StreamID:        "test",
			Payload:         []byte(`{"model":"agy/m","messages":[{"role":"user","content":"news?"}]}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream, pluginabi.MethodExecutorCountTokens} {
			_, err := HandleMethod(method, body)
			var pe *pluginabi.Error
			if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusBadRequest || pe.Code != pluginabi.ErrorCodeRequestScoped || pe.Message != "agy web search cannot enforce "+field {
				t.Errorf("%s with %s: expected request-scoped 400 naming the limit, got %v", method, field, err)
			}
		}
	}
}

func TestResolvedExecutorWebSearchSeparatesACPScope(t *testing.T) {
	for name, original := range map[string]string{
		"OpenAI":    `{"tools":[{"type":"web_search_preview"}]}`,
		"Anthropic": `{"tools":[{"type":"web_search_20250305"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			plain := pluginabi.ExecutorRequest{
				Model:   "agy/m",
				Payload: []byte(`{"model":"agy/m","messages":[{"role":"user","content":"news?"}]}`),
			}
			input := plain
			input.OriginalRequest = []byte(original)
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req, err := decodeExecutorRequest(raw)
			if err != nil {
				t.Fatal(err)
			}
			if !req.WebSearchResolved || !req.WebSearch {
				t.Fatal("executor did not resolve web search")
			}
			req.OriginalRequest = nil
			chat, err := openai.DecodeExecutorRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			if !chat.WebSearch {
				t.Fatal("chat prompt lost resolved web search")
			}
			for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
				cfg := config.Default()
				cfg.Mode = mode
				plainOpts, _ := agy.ParseExecutionOptions(plain, cfg)
				searchOpts, _ := agy.ParseExecutionOptions(req, cfg)
				if !searchOpts.WebSearch || acp.ConvScope(cfg, searchOpts) == acp.ConvScope(cfg, plainOpts) {
					t.Errorf("%s: resolved web search must change ACP scope", mode)
				}
			}
		})
	}
}
