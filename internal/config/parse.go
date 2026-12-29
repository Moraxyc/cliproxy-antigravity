package config

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

func yamlNodeUnwrap(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func yamlNodeIsNullOrEmpty(n *yaml.Node) bool {
	n = yamlNodeUnwrap(n)
	if n == nil || n.Kind == 0 {
		return true
	}
	if n.Kind == yaml.ScalarNode {
		if n.Tag == "!!null" {
			return true
		}
		if strings.TrimSpace(n.Value) == "" {
			return true
		}
	}
	return false
}

func parseSensitiveWordsNode(val *yaml.Node) ([]string, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: sensitive_words must be a list of strings", val.Line)
	}
	out := make([]string, 0, len(val.Content))
	for _, item := range val.Content {
		item = yamlNodeUnwrap(item)
		if item == nil || item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
			continue
		}
		if s := strings.TrimSpace(item.Value); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func parseSensitiveWordsReplaceNode(val *yaml.Node) (map[string]string, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: sensitive_words_replace must be a string map", val.Line)
	}
	out := make(map[string]string, len(val.Content)/2)
	for i := 0; i+1 < len(val.Content); i += 2 {
		k := yamlNodeUnwrap(val.Content[i])
		v := yamlNodeUnwrap(val.Content[i+1])
		if k == nil || k.Kind != yaml.ScalarNode || strings.TrimSpace(k.Value) == "" {
			continue
		}
		if v == nil || v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: sensitive_words_replace value for %q must be a string", k.Line, k.Value)
		}
		if v.Tag == "!!null" {
			out[k.Value] = ""
			continue
		}
		out[k.Value] = v.Value
	}
	return out, nil
}

func parseSensitivePatternsReplaceNode(val *yaml.Node) ([]SensitivePatternRule, error) {
	val = yamlNodeUnwrap(val)
	if yamlNodeIsNullOrEmpty(val) {
		return nil, nil
	}
	if val.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: sensitive_patterns_replace must be a list of {pattern, replacement} objects", val.Line)
	}
	out := make([]SensitivePatternRule, 0, len(val.Content))
	for _, item := range val.Content {
		item = yamlNodeUnwrap(item)
		if item == nil || item.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: sensitive_patterns_replace entry must be a mapping", item.Line)
		}
		var rule SensitivePatternRule
		for i := 0; i+1 < len(item.Content); i += 2 {
			k := yamlNodeUnwrap(item.Content[i])
			v := yamlNodeUnwrap(item.Content[i+1])
			if k == nil || k.Kind != yaml.ScalarNode || v == nil || v.Kind != yaml.ScalarNode {
				continue
			}
			switch NormalizeKey(k.Value) {
			case "pattern":
				if v.Tag != "!!null" {
					rule.Pattern = v.Value
				}
			case "replacement":
				if v.Tag != "!!null" {
					rule.Replacement = v.Value
				}
			}
		}
		if strings.TrimSpace(rule.Pattern) != "" {
			out = append(out, rule)
		}
	}
	return out, nil
}

func applySensitiveConfigNode(cfg *Config, key string, val *yaml.Node) (bool, error) {
	switch key {
	case "sensitive_words":
		words, err := parseSensitiveWordsNode(val)
		if err != nil {
			return true, err
		}
		cfg.SensitiveWords = append(cfg.SensitiveWords, words...)
		return true, nil
	case "sensitive_words_replace":
		repl, err := parseSensitiveWordsReplaceNode(val)
		if err != nil {
			return true, err
		}
		if len(repl) > 0 {
			if cfg.SensitiveWordsReplace == nil {
				cfg.SensitiveWordsReplace = make(map[string]string, len(repl))
			}
			for k, v := range repl {
				cfg.SensitiveWordsReplace[k] = v
			}
		}
		return true, nil
	case "sensitive_patterns_replace":
		pats, err := parseSensitivePatternsReplaceNode(val)
		if err != nil {
			return true, err
		}
		cfg.SensitivePatternsReplace = append(cfg.SensitivePatternsReplace, pats...)
		return true, nil
	}
	return false, nil
}

func Parse(raw []byte) (Config, error) {
	cfg := Default()
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Config{}, fmt.Errorf("parse plugin config YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		return cfg, nil
	}
	root := yamlNodeUnwrap(doc.Content[0])
	if root == nil || root.Kind == 0 || (root.Kind == yaml.ScalarNode && root.Tag == "!!null") {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode {
		return Config{}, fmt.Errorf("line %d: plugin config must be a YAML mapping", root.Line)
	}

	var explicitSystemPromptAppend bool

	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := yamlNodeUnwrap(root.Content[i])
		valNode := yamlNodeUnwrap(root.Content[i+1])
		if keyNode == nil || keyNode.Kind != yaml.ScalarNode || valNode == nil {
			continue
		}
		key := NormalizeKey(keyNode.Value)
		lineNo := valNode.Line

		if handled, err := applySensitiveConfigNode(&cfg, key, valNode); handled {
			if err != nil {
				return Config{}, err
			}
			continue
		}
		if key == "antigravity" && valNode.Kind == yaml.MappingNode {
			for j := 0; j+1 < len(valNode.Content); j += 2 {
				subK := yamlNodeUnwrap(valNode.Content[j])
				subV := yamlNodeUnwrap(valNode.Content[j+1])
				if subK == nil || subK.Kind != yaml.ScalarNode || subV == nil {
					continue
				}
				subKey := NormalizeKey(subK.Value)
				if handled, err := applySensitiveConfigNode(&cfg, subKey, subV); handled {
					if err != nil {
						return Config{}, err
					}
					continue
				}
				if subKey == "system_prompt_append" && subV.Kind == yaml.ScalarNode && !yamlNodeIsNullOrEmpty(subV) {
					parsed, err := strconv.ParseBool(strings.TrimSpace(subV.Value))
					if err != nil {
						return Config{}, fmt.Errorf("line %d: system_prompt_append must be true or false", subV.Line)
					}
					cfg.DisableSystemPromptAppend = !parsed
					explicitSystemPromptAppend = true
				}

			}
			continue
		}

		if valNode.Kind != yaml.ScalarNode {
			continue
		}
		if yamlNodeIsNullOrEmpty(valNode) {
			continue
		}
		value := strings.TrimSpace(valNode.Value)

		switch key {
		case "binary_path":
			if value != "" {
				if err := ValidateBinaryPath(value); err != nil {
					return Config{}, fmt.Errorf("line %d: %w", lineNo, err)
				}
				cfg.BinaryPath = ExpandHome(value)
			}
		case "workdir":
			cleaned, err := ValidateWorkdir(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cfg.Workdir = cleaned
		case "acp_recovery_timeout", "acp_stream_grace_period", "acp_first_response_timeout", "acp_small_prompt_timeout", "acp_inactivity_timeout":
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return Config{}, fmt.Errorf("line %d: %s must be a non-negative duration", lineNo, key)
			}
			switch key {
			case "acp_recovery_timeout":
				cfg.ACPRecoveryTimeout = d
			case "acp_stream_grace_period":
				cfg.ACPStreamGracePeriod = d
			case "acp_small_prompt_timeout":
				cfg.ACPSmallPromptTimeout = d
			case "acp_first_response_timeout":
				cfg.ACPFirstResponseTimeout = d
			default:
				cfg.ACPInactivityTimeout = d
			}
		case "print_timeout":
			if _, err := time.ParseDuration(value); err != nil {
				return Config{}, fmt.Errorf("line %d: invalid print_timeout %q: %w", lineNo, value, err)
			}
			cfg.PrintTimeout = value
		case "image_generation_enabled":
			enabled, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: image_generation_enabled must be true or false", lineNo)
			}
			cfg.ImageGenerationEnabled = enabled
		case "image_max_concurrency":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || n > 16 {
				return Config{}, fmt.Errorf("line %d: image_max_concurrency must be 0 (default) or 1 to 16", lineNo)
			}
			if n == 0 {
				n = DefaultImageMaxConcurrency
			}
			cfg.ImageMaxConcurrency = n
		case "image_coordinator_model":
			cfg.ImageCoordinatorModel = value
		case "dangerously_skip_permissions":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: dangerously_skip_permissions must be true or false", lineNo)
			}
			cfg.DangerouslySkipPermissions = parsed
		case "sandbox":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: sandbox must be true or false", lineNo)
			}
			cfg.Sandbox = parsed
		case "deny_native_tools":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: deny_native_tools must be true or false", lineNo)
			}
			cfg.DenyNativeTools = parsed
		case "reasoning_effort", "effort":
			effort := NormalizeEffort(value)
			if effort == "" {
				return Config{}, fmt.Errorf("line %d: invalid reasoning_effort %q: must be low, medium, high, xhigh, or max", lineNo, value)
			}
			cfg.DefaultReasoningEffort = effort
		case "limits_tracking":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: limits_tracking must be true or false", lineNo)
			}
			cfg.LimitsTracking = parsed
		case "limits_refresh_interval":
			d, err := time.ParseDuration(value)
			if err != nil || d < 10*time.Second {
				return Config{}, fmt.Errorf("line %d: invalid limits_refresh_interval %q: must be a duration of at least 10s", lineNo, value)
			}
			cfg.LimitsRefreshInterval = value
		case "enforce_limits":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: enforce_limits must be true or false", lineNo)
			}
			cfg.EnforceLimits = parsed
		case "auto_disable_tos":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: auto_disable_tos must be true or false", lineNo)
			}
			cfg.AutoDisableTOS = parsed
		case "auto_disable_invalid_license":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: auto_disable_invalid_license must be true or false", lineNo)
			}
			cfg.AutoDisableInvalidLicense = parsed
		case "model_api_max_retries":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 {
				return Config{}, fmt.Errorf("line %d: model_api_max_retries must be a non-negative integer", lineNo)
			}
			cfg.ModelAPIMaxRetries = parsed
			cfg.ModelAPIMaxRetriesSet = true
		case "max_prompt_bytes":
			parsed, err := strconv.Atoi(value)
			if err != nil || (parsed != 0 && parsed < 16*1024) {
				return Config{}, fmt.Errorf("line %d: invalid max_prompt_bytes %q: must be 0 (disabled) or an integer >= 16384", lineNo, value)
			}
			cfg.MaxPromptBytes = parsed
		case "max_prompt_action":
			action := strings.ToLower(value)
			if action != PromptActionStage && action != PromptActionError && action != PromptActionTrim {
				return Config{}, fmt.Errorf("line %d: max_prompt_action must be stage, error, or trim", lineNo)
			}
			cfg.MaxPromptAction = action
		case "stream_keepalive_interval":
			d, err := time.ParseDuration(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: %w", lineNo, value, err)
			}
			if d == 0 {
				cfg.StreamKeepaliveInterval = ""
			} else if d < MinStreamKeepalive {
				return Config{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: must be at least 2s (or 0s to disable)", lineNo, value)
			} else {
				cfg.StreamKeepaliveInterval = value
			}
		case "acp_defer_stream_start":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: acp_defer_stream_start must be true or false", lineNo)
			}
			cfg.ACPDeferStreamStart = parsed
		case "mode":
			mode := strings.ToLower(value)
			switch mode {
			case ModePrint, ModeACP, ModeACPThin, ModeACPFat:
				cfg.Mode = mode
			default:
				return Config{}, fmt.Errorf("line %d: mode must be print, acp, acp-thin, or acp-fat", lineNo)
			}
		case "acp_tool_protocol":
			proto := strings.ToLower(value)
			switch proto {
			case ToolProtocolNative, ToolProtocolXML:
				cfg.ACPToolProtocol = proto
			default:
				return Config{}, fmt.Errorf("line %d: acp_tool_protocol must be native or xml", lineNo)
			}
		case "conv_debug_file":
			cfg.ConvDebugFile = ExpandHome(value)
		case "acp_cache_metrics_file":
			cfg.ACPCacheMetricsFile = ExpandHome(value)
		case "acp_repair_jsx_spaces":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: acp_repair_jsx_spaces must be true or false", lineNo)
			}
			cfg.ACPRepairJSXSpaces = parsed
		case "acp_repair_parameter_tags":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: acp_repair_parameter_tags must be true or false", lineNo)
			}
			cfg.ACPRepairParameterTags = parsed
		case "acp_reference_repeated_results":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: acp_reference_repeated_results must be true or false", lineNo)
			}
			cfg.ACPReferenceRepeatedResults = parsed
		case "acp_hybrid_staging":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: acp_hybrid_staging must be true or false", lineNo)
			}
			cfg.ACPHybridStaging = parsed
		case "strip_client_metadata":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: strip_client_metadata must be true or false", lineNo)
			}
			cfg.StripClientMetadata = parsed
		case "acp_session_idle_ttl", "acp_oneshot_session_ttl":
			d, err := time.ParseDuration(value)
			if err != nil || d < 10*time.Second || d > 7*24*time.Hour {
				return Config{}, fmt.Errorf("line %d: invalid %s %q: must be a duration from 10s to 168h", lineNo, key, value)
			}
			if key == "acp_session_idle_ttl" {
				cfg.ACPSessionIdleTTL = d
			} else {
				cfg.ACPOneShotSessionTTL = d
			}
		case "acp_session_cache_size":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 16 || parsed > 10000 {
				return Config{}, fmt.Errorf("line %d: invalid acp_session_cache_size %q: must be an integer from 16 to 10000", lineNo, value)
			}
			cfg.ACPSessionCacheSize = parsed
		case "tool_call_repair_attempts", "empty_response_repair_attempts":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 || parsed > 5 {
				return Config{}, fmt.Errorf("line %d: %s must be an integer from 0 to 5", lineNo, key)
			}
			if key == "empty_response_repair_attempts" {
				cfg.EmptyResponseRepairAttempts = parsed
			} else {
				cfg.ToolCallRepairAttempts = parsed
			}
		case "acp_max_workers":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 {
				return Config{}, fmt.Errorf("line %d: invalid acp_max_workers %q: must be 0 (unlimited) or a positive integer", lineNo, value)
			}
			cfg.ACPMaxWorkers = parsed
		case "accounts_dir":
			cleaned, err := ValidateWorkdir(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: invalid accounts_dir: %w", lineNo, err)
			}
			cfg.AccountsDir = cleaned
		case "system_prompt_append":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return Config{}, fmt.Errorf("line %d: system_prompt_append must be true or false", lineNo)
			}
			cfg.DisableSystemPromptAppend = !parsed
			explicitSystemPromptAppend = true
		}
	}

	if err := ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return Config{}, err
	}
	if _, err := buildSensitiveWordMatcher(cfg.SensitiveWords, cfg.SensitiveWordsReplace, cfg.SensitivePatternsReplace); err != nil {
		return Config{}, err
	}
	if cfg.IsACPThin() {
		var ignored []string
		if explicitSystemPromptAppend {
			ignored = append(ignored, "system_prompt_append")
		}
		if len(cfg.SensitiveWords) > 0 || len(cfg.SensitiveWordsReplace) > 0 || len(cfg.SensitivePatternsReplace) > 0 {
			ignored = append(ignored, "sensitive_*")
		}
		if len(ignored) > 0 {
			log.Printf("cliproxy-antigravity: mode %s ignores acp-fat-only settings: %s (use mode: acp-fat to enable them)", cfg.Mode, strings.Join(ignored, ", "))
		}
	}
	return cfg, nil
}

func NormalizeKey(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, "-", "_")
	return s
}
