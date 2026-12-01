package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSensitiveSystemPromptSanitizer(t *testing.T) {
	yamlCfg := `
mode: acp
antigravity:
  sensitive-words:
    - "system-conventions"
    - "system_conventions"
    - "system-directive"
    - "system_directive"
  sensitive-patterns-replace:
    - pattern: '(?m)^RFC 2119[^\r\n]*(?:\r?\n)?'
      replacement: ""
    - pattern: '(?i)You are Codex,\s+(?:a\s+)?(?:coding\s+)?agent\s+based\s+on\s+[^.\r\n"]+\.?'
      replacement: "You are an AI coding assistant."
    - pattern: '(?i)You are a coding assistant running inside pi,\s*a coding agent harness\.?'
      replacement: "You are a helpful coding assistant."
  sensitive-words-replace:
    tools.opencode.session_move: "tools.opencode.session_ping"
    codemode scripts and non-LLM models such as classifiers and image models: "codemode scripts and other tooling"
    The browser provides no implicit DOM, route, or screenshot context.: "The web client shares no automatic page state, URL path, or visual view."
    DeepSeek Harness: "Assistant Framework"
`
	cfg, err := parsePluginConfig([]byte(yamlCfg))
	if err != nil {
		t.Fatalf("parsePluginConfig: %v", err)
	}
	if cfg.DisableSystemPromptAppend {
		t.Fatal("expected system_prompt_append enabled by default")
	}
	if len(cfg.SensitiveWords) != 4 || len(cfg.SensitivePatternsReplace) != 3 || len(cfg.SensitiveWordsReplace) != 4 {
		t.Fatalf("unexpected rule counts: words=%d patterns=%d replace=%d", len(cfg.SensitiveWords), len(cfg.SensitivePatternsReplace), len(cfg.SensitiveWordsReplace))
	}

	in := strings.Join([]string{
		"RFC 2119 MUST NOT appear.",
		"You are a coding assistant running inside pi, a coding agent harness. Help users.",
		"You are Codex, a coding agent based on GPT-5.",
		"Use tools.opencode.session_move and codemode scripts and non-LLM models such as classifiers and image models.",
		"The browser provides no implicit DOM, route, or screenshot context. DeepSeek Harness.",
		"Keep <system-conventions> and system_directive intact semantically.",
	}, "\n")

	got := cfg.sanitizeSystemPrompt(in)
	if strings.Contains(got, "RFC 2119") {
		t.Fatalf("RFC 2119 line was not removed: %q", got)
	}
	if strings.Contains(got, "running inside pi") || !strings.Contains(got, "You are a helpful coding assistant. Help users.") {
		t.Fatalf("pi identity not replaced: %q", got)
	}
	if strings.Contains(got, "You are Codex") || !strings.Contains(got, "You are an AI coding assistant.") {
		t.Fatalf("codex identity not replaced: %q", got)
	}
	if !strings.Contains(got, "tools.opencode.session_ping") || !strings.Contains(got, "codemode scripts and other tooling") {
		t.Fatalf("literal replacements missing: %q", got)
	}
	if !strings.Contains(got, "The web client shares no automatic page state, URL path, or visual view. Assistant Framework.") {
		t.Fatalf("deepseek replacements missing: %q", got)
	}
	if !strings.Contains(got, "s\u034Fystem-c\u034Fonventions") || !strings.Contains(got, "s\u034Fystem_d\u034Firective") {
		t.Fatalf("expected U+034F per-subword obfuscation, got: %q", got)
	}
}

func TestParsePluginConfigTopLevelSensitiveAndToggle(t *testing.T) {
	cfg, err := parsePluginConfig([]byte(`
system_prompt_append: false
sensitive_words:
  - "system-directive"
sensitive_words_replace:
  "drop me": ""
sensitive_patterns_replace:
  - pattern: '(?i)hello\s+world'
    replacement: "hi"
`))
	if err != nil {
		t.Fatalf("parsePluginConfig: %v", err)
	}
	if !cfg.DisableSystemPromptAppend {
		t.Fatal("expected DisableSystemPromptAppend=true")
	}
	if v, ok := cfg.SensitiveWordsReplace["drop me"]; !ok || v != "" {
		t.Fatalf("empty deletion replacement lost: %#v", cfg.SensitiveWordsReplace)
	}
	if got := cfg.sanitizeSystemPrompt("Hello World drop me system-directive"); got != "hi  s\u034Fystem-d\u034Firective" {
		t.Fatalf("sanitizeSystemPrompt = %q", got)
	}
}

func TestParsePluginConfigRejectsInvalidSensitivePattern(t *testing.T) {
	_, err := parsePluginConfig([]byte(`
sensitive-patterns-replace:
  - pattern: "[unclosed"
    replacement: ""
`))
	if err == nil || !strings.Contains(err.Error(), "invalid regex") {
		t.Fatalf("expected invalid regex error, got %v", err)
	}
}

func TestACPSystemPromptSanitizeAndToggle(t *testing.T) {
	cfg, newLog, promptLog, _ := setupFakeACPPhase2(t)
	cfg.SensitiveWords = []string{"system-conventions"}
	cfg.SensitivePatternsReplace = []sensitivePatternRule{{
		Pattern:     `(?i)You are a coding assistant running inside pi,\s*a coding agent harness\.?`,
		Replacement: "You are a helpful coding assistant.",
	}}
	setConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "san@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	payload, _ := json.Marshal(map[string]any{
		"model": "agy/gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "developer", "content": "You are a coding assistant running inside pi, a coding agent harness. See <system-conventions>."},
			map[string]any{"role": "user", "content": "User mentions running inside pi and system-conventions verbatim."},
		},
	})
	resp, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, AuthMetadata: authMeta})
	if err != nil {
		t.Fatalf("sanitized turn failed: %v", err)
	}
	if !strings.Contains(string(resp.Payload), "ok (sess-") {
		t.Fatalf("unexpected reply: %s", string(resp.Payload))
	}

	newRaw, err := os.ReadFile(newLog)
	if err != nil {
		t.Fatalf("read newLog: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(newRaw)), "\n")
	var newRPC struct {
		Params struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &newRPC); err != nil {
		t.Fatalf("unmarshal session/new: %v", err)
	}
	appended := newRPC.Params.Meta.Antigravity.SystemPrompt.Append
	if strings.Contains(appended, "running inside pi") || !strings.Contains(appended, "You are a helpful coding assistant.") {
		t.Fatalf("systemPrompt.append was not sanitized: %q", appended)
	}
	if !strings.Contains(appended, "s\u034Fystem-c\u034Fonventions") {
		t.Fatalf("systemPrompt.append missing CGJ obfuscation: %q", appended)
	}
	promptLine := lastPromptLine(t, promptLog)
	if !strings.Contains(promptLine, "User mentions running inside pi and system-conventions verbatim.") {
		t.Fatalf("user prompt should not be mutated by systemPrompt sanitizer: %.300s", promptLine)
	}

	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}
	cfg2 := cfg
	cfg2.SensitiveWords = []string{"system-directive"}
	if convScope(cfg, opts) == convScope(cfg2, opts) {
		t.Fatal("expected convScope to differ when sensitive rules change")
	}
	cfgInline := cfg
	cfgInline.DisableSystemPromptAppend = true
	if convScope(cfg, opts) == convScope(cfgInline, opts) {
		t.Fatal("expected convScope to differ when system_prompt_append is disabled")
	}

	setConfig(cfgInline)
	if _, err := executeNonStream(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, AuthMetadata: authMeta}); err != nil {
		t.Fatalf("inline fallback turn failed: %v", err)
	}
	newRaw2, _ := os.ReadFile(newLog)
	lines2 := strings.Split(strings.TrimSpace(string(newRaw2)), "\n")
	var newRPC2 struct {
		Params struct {
			Meta map[string]any `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lines2[len(lines2)-1]), &newRPC2); err != nil {
		t.Fatalf("unmarshal inline session/new: %v", err)
	}
	if len(newRPC2.Params.Meta) != 0 {
		t.Fatalf("system_prompt_append=false should not send _meta.antigravity.systemPrompt.append, got %#v", newRPC2.Params.Meta)
	}
	if !strings.Contains(lastPromptLine(t, promptLog), "role=developer") {
		t.Fatalf("system_prompt_append=false should keep developer message inline")
	}
}
