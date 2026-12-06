package acp

import (
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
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
