package config

import (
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
	cfg, err := Parse([]byte(yamlCfg))
	if err != nil {
		t.Fatalf("Parse: %v", err)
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

	got := cfg.SanitizeSystemPrompt(in)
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
	cfg, err := Parse([]byte(`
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
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.DisableSystemPromptAppend {
		t.Fatal("expected DisableSystemPromptAppend=true")
	}
	if v, ok := cfg.SensitiveWordsReplace["drop me"]; !ok || v != "" {
		t.Fatalf("empty deletion replacement lost: %#v", cfg.SensitiveWordsReplace)
	}
	if got := cfg.SanitizeSystemPrompt("Hello World drop me system-directive"); got != "hi  s\u034Fystem-d\u034Firective" {
		t.Fatalf("SanitizeSystemPrompt = %q", got)
	}
}

func TestParsePluginConfigRejectsInvalidSensitivePattern(t *testing.T) {
	_, err := Parse([]byte(`
sensitive-patterns-replace:
  - pattern: "[unclosed"
    replacement: ""
`))
	if err == nil || !strings.Contains(err.Error(), "invalid regex") {
		t.Fatalf("expected invalid regex error, got %v", err)
	}
}
