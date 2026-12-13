package acp

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

func TestUseACPRoutesVideoToPrintAndKeepsAudioFileOnACP(t *testing.T) {
	cfg := config.Default()
	cfg.Mode = config.ModeACPFat

	if UseACP(cfg, agytypes.Options{HasVideo: true}) {
		t.Fatal("video requests must route to print mode")
	}
	if !UseACP(cfg, agytypes.Options{}) {
		t.Fatal("non-video ACP requests must stay on ACP")
	}

	makeReq := func(block string) pluginabi.ExecutorRequest {
		return pluginabi.ExecutorRequest{
			Model:   "agy/gemini-4-hydrogen",
			Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":[{"type":"text","text":"inspect"},` + block + `]}]}`),
		}
	}

	for _, videoBlock := range []string{
		`{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AA=="}}`,
		`{"type":"input_video","url":"data:video/mp4;base64,AA=="}`,
	} {
		opts, _ := agy.ParseExecutionOptions(makeReq(videoBlock), cfg)
		if !opts.HasVideo || UseACP(cfg, opts) {
			t.Fatalf("expected video block %s to set HasVideo=true and route to print", videoBlock)
		}
	}

	for _, acpBlock := range []string{
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}`,
		`{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}`,
		`{"type":"file","file":{"filename":"doc.pdf","file_data":"AA=="}}`,
	} {
		opts, _ := agy.ParseExecutionOptions(makeReq(acpBlock), cfg)
		if opts.HasVideo || !UseACP(cfg, opts) {
			t.Fatalf("expected non-video block %s to stay on ACP, opts=%+v", acpBlock, opts)
		}
	}
}

func TestCurrentTurnVideoRouting(t *testing.T) {
	for _, tc := range []struct {
		name, assistant string
		hasVideo        bool
	}{
		{"completed", `{"role":" Assistant ","tool_calls":[ ],"content":"done"}`, false},
		{"null calls", `{"role":"assistant","tool_calls":null,"content":"done"}`, false},
		{"tool continuation", `{"role":"assistant","tool_calls":[{"id":"call1","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"result"}`, true},
		{"malformed calls", `{"role":"assistant","tool_calls":{}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
				cfg := config.Default()
				cfg.Mode = mode
				payload := []byte(`{"messages":[{"role":"user","content":[{"type":"input_video","input_video":{"data":"AA=="}}]},` + tc.assistant + `,{"role":"user","content":"next"}]}`)
				opts, _ := agy.ParseExecutionOptions(pluginabi.ExecutorRequest{Payload: payload}, cfg)
				if opts.HasVideo != tc.hasVideo || UseACP(cfg, opts) == tc.hasVideo {
					t.Fatalf("mode=%s HasVideo=%v UseACP=%v", mode, opts.HasVideo, UseACP(cfg, opts))
				}
			}
		})
	}
}

func refuseHistoricalFetches(t *testing.T) {
	t.Helper()
	previous := media.RemoteFetchClientOverride
	media.RemoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected historical media fetch: %s", r.URL)
		return nil, fmt.Errorf("expired attachment")
	})}
	t.Cleanup(func() { media.RemoteFetchClientOverride = previous })
}

func TestColdACPReplaysHistoricalInlineMedia(t *testing.T) {
	refuseHistoricalFetches(t)
	payload := []byte(`{"messages":[
		{"role":"system","content":"system instruction"},
		{"role":"user","content":[
			{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRgAAAABXQVZFZm10IA==","format":"wav"}},
			{"type":"input_video","input_video":{"data":"AA=="}},
			{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}},
			{"type":"image_url","url":"data:image/png;base64,AA=="},
			{"type":"file","file":{"file_url":"https://example.com/old.pdf"}},
			{"type":"input_video","input_video":{"url":"HTTPS://example.com/old.mp4"}},
			{"type":"image_url","url":"https://example.com/old.png"},
			{"type":"image_url","url":"data:image/png;base64,!!"},
			{"type":"input_audio","input_audio":{"data":"!!"}}]},
		{"role":"assistant","content":"noted"},
		{"role":"user","content":[{"type":"text","text":"follow-up"},{"type":"input_file","file_id":"unresolved"}]}
	]}`)
	for _, mode := range []string{config.ModeACPThin, config.ModeACPFat} {
		for _, split := range []bool{false, true} {
			if mode == config.ModeACPThin && split {
				continue
			}
			t.Run(fmt.Sprintf("%s/split=%t", mode, split), func(t *testing.T) {
				cfg := config.Default()
				cfg.Mode, cfg.Workdir = mode, t.TempDir()
				request := pluginabi.ExecutorRequest{Payload: payload}
				opts, _ := agy.ParseExecutionOptions(request, cfg)
				if !UseACP(cfg, opts) {
					t.Fatal("historical video sent replay to print")
				}
				var blocks []media.PromptBlock
				var refs []string
				var system string
				var err error
				if mode == config.ModeACPThin {
					plan, planErr := planThinRequest(request, opts, cfg)
					if planErr != nil {
						t.Fatal(planErr)
					}
					defer plan.Release()
					blocks, err = plan.ensureFull()
					refs = media.PathsFromBlocks(blocks)
				} else {
					chatReq, decodeErr := openai.DecodeRequest(payload)
					if decodeErr != nil {
						t.Fatal(decodeErr)
					}
					blocks, system, refs, _, err = BuildBlocksFor(chatReq, opts, cfg, split)
					defer media.ReleaseRefs(refs)
				}
				if err != nil || len(refs) != 3 || len(blocks) != 5 {
					t.Fatalf("blocks=%v refs=%v err=%v", blocks, refs, err)
				}
				if split && !strings.Contains(system, strings.TrimSpace(openai.BridgeReadPolicyHybridMedia)) {
					t.Errorf("system prompt missing hybrid media policy: %s", system)
				}
				prompt, _ := blocks[0]["text"].(string)
				for _, want := range []string{"[Attached audio]", "[Attached video]", "[Attached file]", "[Attached image]", "[Earlier video attachment not reloaded]", "[Earlier file attachment not reloaded]", "[Earlier audio attachment not reloaded]", "follow-up"} {
					if !strings.Contains(prompt, want) {
						t.Errorf("replay missing %q: %s", want, prompt)
					}
				}
				if strings.Count(prompt, "[Earlier image not reloaded]") != 2 || strings.Contains(prompt, "unresolved") {
					t.Errorf("historical images or unresolved file ID mishandled: %s", prompt)
				}
			})
		}
	}
}

func TestTrimMiddleKeepsHistoricalMediaBoundary(t *testing.T) {
	refuseHistoricalFetches(t)
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%t", split), func(t *testing.T) {
			cfg := config.Default()
			cfg.Workdir = t.TempDir()
			chatReq, err := openai.DecodeRequest([]byte(`{"messages":[
				{"role":"user","content":[{"type":"text","text":"first request"},{"type":"input_video","url":"https://example.com/old.mp4"}]},
				{"role":"assistant","content":"` + strings.Repeat("x", 2400) + `"},
				{"role":"user","content":"follow-up"}
			]}`))
			if err != nil {
				t.Fatal(err)
			}
			_, prompt, dropped, err := trimMiddleForACP(chatReq, agytypes.Options{}, cfg, 1200, split)
			if err != nil || dropped != 1 {
				t.Fatalf("dropped=%d prompt=%q err=%v", dropped, prompt, err)
			}
			for _, want := range []string{"first request", "[Earlier video attachment not reloaded]", "omitted", "follow-up"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("trimmed prompt missing %q: %s", want, prompt)
				}
			}
		})
	}
}
