package acp

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

func audioPolicyPayload(t *testing.T, audio bool) []byte {
	t.Helper()
	content := `"Hello"`
	if audio {
		// Mono PCM, 8 kHz, 16 bits, two silent samples.
		wav := []byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\x00\x00\x00\x00")
		blocks, err := json.Marshal([]map[string]any{
			{"type": "text", "text": "Transcribe."},
			{"type": "input_audio", "input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(wav), "format": "wav"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		content = string(blocks)
	}
	return []byte(`{"messages":[{"role":"user","content":` + content + `}]}`)
}

func TestACPReusedAudioFollowUpGetsScopedMediaPolicy(t *testing.T) {
	cfg := config.Default()
	cfg.Mode = config.ModeACPThin
	cfg.Workdir, cfg.AccountHome = t.TempDir(), t.TempDir()
	chatReq, err := openai.DecodeRequest(audioPolicyPayload(t, true))
	if err != nil {
		t.Fatal(err)
	}
	plan := &thinPlan{cfg: cfg, chatReq: chatReq, messages: append([]openai.Message{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}}, chatReq.Messages...)}
	defer plan.Release()
	if err := plan.planFollowUp(&Conv{}, 0, "Follow-up note\n"); err != nil {
		t.Fatal(err)
	}
	paths := media.PathsFromBlocks(plan.follow)
	if len(paths) != 1 {
		t.Fatalf("got %d links", len(paths))
	}
	prompt, _ := plan.follow[0]["text"].(string)
	if !strings.Contains(prompt, openai.BridgeReadPolicyMedia) || strings.Contains(prompt, openai.BridgeReadPolicy) ||
		!strings.Contains(prompt, "Follow-up note") || !strings.Contains(prompt, "Staged attachments:") || !strings.Contains(prompt, paths[0]) {
		t.Fatalf("missing scoped media policy, link or note on follow-up: %s", prompt)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		t.Fatalf("staged audio missing: %v", err)
	}
}

func TestACPOversizedHandoffPolicy(t *testing.T) {
	for _, profile := range []string{"thin", "fat"} {
		for _, tc := range []struct {
			name          string
			reused, audio bool
		}{{"initial/audio", false, true}, {"reused/audio", true, true}, {"initial/text", false, false}, {"reused/text", true, false}} {
			t.Run(profile+"/"+tc.name, func(t *testing.T) {
				cfg := config.Default()
				cfg.Workdir, cfg.AccountHome = t.TempDir(), t.TempDir()
				cfg.MaxPromptBytes, cfg.MaxPromptAction = 1, config.PromptActionStage
				chatReq, err := openai.DecodeRequest(audioPolicyPayload(t, tc.audio))
				if err != nil {
					t.Fatal(err)
				}
				var blocks []media.PromptBlock
				var staged []string
				if profile == "thin" {
					cfg.Mode = config.ModeACPThin
					plan := &thinPlan{cfg: cfg, chatReq: chatReq}
					defer plan.Release()
					if tc.reused {
						plan.messages = append([]openai.Message{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}}, chatReq.Messages...)
						err = plan.planFollowUp(&Conv{}, 0, "")
						blocks = plan.follow
					} else {
						blocks, err = plan.ensureFull()
					}
					staged = plan.staged
				} else {
					cfg.Mode = config.ModeACPFat
					plan := &Plan{cfg: cfg, chatReq: chatReq}
					defer plan.Release()
					if tc.reused {
						plan.messages = append([]openai.Message{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}}, chatReq.Messages...)
						_, _ = openai.ParseToolChoice(chatReq.ToolChoice, chatReq.Tools)
						err = plan.planFollowUp(&Conv{}, "", 0, openai.ToolChoiceDirective{}, "")
						blocks = plan.follow
					} else {
						blocks, _, err = plan.ensureFullFor(false)
					}
					if tc.reused {
						staged = plan.stagedPaths
					} else if plan.fullStaged != "" {
						staged = []string{plan.fullStaged}
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(staged) != 1 || len(blocks) == 0 {
					t.Fatalf("expected one staged prompt and a handoff, got staged=%v blocks=%v", staged, blocks)
				}
				text, _ := blocks[0]["text"].(string)
				if !strings.Contains(text, staged[0]) {
					t.Fatal("missing request path")
				}
				paths := media.PathsFromBlocks(blocks)
				const heading = "Allowed attachment paths (and no others):"
				if tc.audio {
					if len(paths) != 1 || !strings.Contains(text, heading) || !strings.Contains(text, paths[0]) {
						t.Fatalf("missing attachment scope: %s", text)
					}
				} else if len(paths) != 0 || strings.Contains(text, heading) {
					t.Fatalf("expected request-only scope: %s", text)
				}
			})
		}
	}
}

func TestACPTextOnlyKeepsNoFileAccessPolicy(t *testing.T) {
	chatReq, err := openai.DecodeRequest(audioPolicyPayload(t, false))
	if err != nil {
		t.Fatal(err)
	}
	var attachments []media.PromptBlock
	prompt, err := openai.BuildChatPromptWithAttachments(chatReq, "", t.TempDir(), false, &attachments)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, openai.BridgeReadPolicy) || strings.Contains(prompt, "Staged attachments:") {
		t.Fatalf("text turn must keep the strict policy: %s", prompt)
	}
}
