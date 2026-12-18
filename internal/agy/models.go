package agy

import (
	"sort"
	"strings"
	"unicode"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type effortSuffixSpec struct {
	suffix    string
	canonical string
	label     string
}

// Ordered longest-suffix-first so multi-part suffixes like -extra-high and -x-high
// match before -high.
var effortDashSuffixes = []effortSuffixSpec{
	{suffix: "-extra-high", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-medium", canonical: "medium", label: " (Medium)"},
	{suffix: "-x-high", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-xhigh", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-high", canonical: "high", label: " (High)"},
	{suffix: "-low", canonical: "low", label: " (Low)"},
	{suffix: "-med", canonical: "medium", label: " (Medium)"},
	{suffix: "-max", canonical: "max", label: " (Max)"},
}

var effortParenLabels = []string{
	"(extra-high)", "(extra high)", "(x-high)", "(xhigh)",
	"(high)", "(medium)", "(med)", "(low)", "(max)", "(thinking)",
}

func StripEffortLabel(label string) string {
	cleaned := strings.TrimSpace(label)
	lower := strings.ToLower(cleaned)
	for _, suffix := range effortParenLabels {
		if strings.HasSuffix(lower, suffix) {
			return strings.TrimSpace(cleaned[:len(cleaned)-len(suffix)])
		}
	}
	return cleaned
}

func HumanizeModelName(slug string) string {
	raw := strings.TrimSpace(slug)
	if raw == "" {
		return ""
	}
	if raw == "default" {
		return "Antigravity CLI (default model)"
	}

	effortSuffix := ""
	clean := raw
	if base, _, label := SplitEffortSuffix(raw); label != "" {
		clean = base
		effortSuffix = label
	} else {
		lower := strings.ToLower(raw)
		for _, suffix := range []string{"-thinking", "-thought"} {
			if strings.HasSuffix(lower, suffix) {
				effortSuffix = " (Thinking)"
				clean = raw[:len(raw)-len(suffix)]
				break
			}
		}
	}

	parts := strings.Split(clean, "-")
	var formatted []string
	for i, part := range parts {
		pLower := strings.ToLower(part)
		switch pLower {
		case "gpt":
			formatted = append(formatted, "GPT")
		case "oss":
			formatted = append(formatted, "OSS")
		case "gemini":
			formatted = append(formatted, "Gemini")
		case "claude":
			formatted = append(formatted, "Claude")
		case "sonnet":
			formatted = append(formatted, "Sonnet")
		case "opus":
			formatted = append(formatted, "Opus")
		case "haiku":
			formatted = append(formatted, "Haiku")
		case "flash":
			formatted = append(formatted, "Flash")
		case "pro":
			formatted = append(formatted, "Pro")
		case "ultra":
			formatted = append(formatted, "Ultra")
		default:
			if len(pLower) > 1 && pLower[len(pLower)-1] == 'b' && isDigits(pLower[:len(pLower)-1]) {
				formatted = append(formatted, strings.ToUpper(part))
			} else if isDigits(part) && i > 0 && isDigits(parts[i-1]) && len(formatted) > 0 {
				formatted[len(formatted)-1] = formatted[len(formatted)-1] + "." + part
			} else {
				r := []rune(part)
				if len(r) > 0 {
					r[0] = unicode.ToUpper(r[0])
					formatted = append(formatted, string(r))
				}
			}
		}
	}

	res := strings.Join(formatted, " ")
	res = strings.ReplaceAll(res, "GPT OSS", "GPT-OSS")
	return res + effortSuffix
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func SplitEffortSuffix(model string) (base, effort, label string) {
	trimmed := strings.TrimSpace(model)
	lower := strings.ToLower(trimmed)
	for _, spec := range effortDashSuffixes {
		if strings.HasSuffix(lower, spec.suffix) && len(trimmed) > len(spec.suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(spec.suffix)]), spec.canonical, spec.label
		}
	}
	return trimmed, "", ""
}

func SplitColonEffortSuffix(model string) (base, effort string) {
	trimmed := strings.TrimSpace(model)
	colon := strings.LastIndexByte(trimmed, ':')
	if colon <= 0 {
		return trimmed, ""
	}
	candidate := trimmed[colon+1:]
	if strings.ContainsAny(candidate, " \t") {
		return trimmed, ""
	}
	if eff := config.NormalizeEffort(candidate); eff != "" {
		return strings.TrimSpace(trimmed[:colon]), eff
	}
	return trimmed, ""
}

func ExtractEffortSuffix(model string) string {
	_, effort, _ := SplitEffortSuffix(model)
	return effort
}

func StripEffortSuffix(model string) string {
	base, _, _ := SplitEffortSuffix(model)
	return base
}

func SupportsEffort(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	lower = strings.TrimPrefix(lower, "antigravity/")
	lower = strings.TrimPrefix(lower, "agy/")
	base := StripEffortSuffix(lower)
	if base == "" || base == "default" {
		return true
	}
	if strings.HasPrefix(base, "claude-") {
		// Claude 5.x models exposed by agy (e.g. claude-opus-5-5) support effort variants;
		// older 4.x models reject --effort.
		return strings.Contains(base, "-5-") || strings.HasSuffix(base, "-5")
	}
	// agy rejects --effort for the orchestrator models ("--effort is not supported").
	if strings.HasPrefix(base, "gemini-pro-orchestrator") {
		return false
	}
	return true
}

func DefaultEffortForModel(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	lower = strings.TrimPrefix(lower, "antigravity/")
	lower = strings.TrimPrefix(lower, "agy/")
	if strings.HasPrefix(lower, "gpt-oss-") {
		return "medium"
	}
	if strings.HasPrefix(lower, "gemini-") {
		return "high"
	}
	return ""
}

func isImageModelSlug(core string) bool {
	return strings.HasPrefix(core, "imagen-") || strings.HasSuffix(core, "-image") || strings.Contains(core, "-image-")
}

func claudeModelLimits(core string) (int64, int64) {
	switch {
	case strings.HasPrefix(core, "claude-3-"):
		return 128000, 8192
	case strings.HasPrefix(core, "claude-opus-4-1"), strings.HasPrefix(core, "claude-opus-4-2025"), core == "claude-opus-4":
		return 200000, 32000
	case strings.Contains(core, "-4-") || strings.HasSuffix(core, "-4"):
		return 200000, 64000
	default:
		return 1000000, 128000
	}
}

// ModelLimits mirrors the antigravity entries of CLIProxyAPI's static registry. Without them the
// host's Codex-format /v1/models falls back to a 272000-token template window for every agy model.
func ModelLimits(id string) (contextLength, maxCompletionTokens int64) {
	core := StripEffortSuffix(canonicalModelKey(id))
	switch {
	case isImageModelSlug(core):
		return 0, 0
	case strings.HasPrefix(core, "gemini-"):
		if strings.HasSuffix(core, "-flash-lite") || strings.Contains(core, "-flash-lite-") {
			return 1048576, 65535
		}
		return 1048576, 65536
	case strings.HasPrefix(core, "claude-"):
		return claudeModelLimits(core)
	case strings.HasPrefix(core, "gpt-oss-"):
		return 114000, 32768
	}
	return 0, 0
}

// ModelModalities mirrors CLIProxyAPI's static Antigravity modality declarations per model family.
func ModelModalities(id string) (input, output []string) {
	core := StripEffortSuffix(canonicalModelKey(id))
	switch {
	case strings.HasPrefix(core, "imagen-"):
		return []string{"text"}, []string{"image"}
	case isImageModelSlug(core):
		return []string{"text", "image"}, []string{"text", "image"}
	case strings.HasPrefix(core, "gemini-"):
		return []string{"text", "image", "audio", "video"}, []string{"text"}
	case strings.HasPrefix(core, "claude-"):
		return []string{"text", "image"}, []string{"text"}
	case strings.HasPrefix(core, "gpt-oss-"):
		return []string{"text"}, []string{"text"}
	default:
		return []string{"text", "image"}, []string{"text"}
	}
}

func LooksLikeModelSlug(s string) bool {
	if !strings.Contains(s, "-") || strings.ContainsAny(s, "()[]{}") {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func SlugifyModelLabel(label string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(label) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func ParseModelLines(output string) ([]pluginabi.ModelInfo, map[string]string) {
	byID := map[string]pluginabi.ModelInfo{}
	nativeByID := map[string]string{}

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		line = strings.TrimSpace(strings.TrimLeft(line, "*•-"))
		if line == "" {
			continue
		}

		native := ""
		label := ""
		slug := ""
		if parts := strings.SplitN(line, "\t", 2); len(parts) == 2 {
			slug = strings.TrimSpace(parts[0])
			label = strings.TrimSpace(parts[1])
			native = slug
		} else {
			fields := strings.Fields(line)
			if len(fields) >= 2 && LooksLikeModelSlug(fields[0]) {
				slug = fields[0]
				label = strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
				native = slug
			} else if len(fields) == 1 && LooksLikeModelSlug(fields[0]) {
				slug = fields[0]
				label = HumanizeModelName(slug)
				native = slug
			} else {
				label = line
				slug = SlugifyModelLabel(label)
				native = label
			}
		}
		if slug == "" || label == "" {
			continue
		}

		name := label
		if name == "" || name == slug || LooksLikeModelSlug(name) {
			name = HumanizeModelName(slug)
		}

		id := "agy/" + slug
		if _, exists := byID[id]; !exists {
			byID[id] = pluginabi.ModelInfo{
				ID:                         id,
				Object:                     "model",
				OwnedBy:                    "google-antigravity-cli",
				DisplayName:                name,
				Name:                       id,
				Description:                "Discovered from the installed official agy CLI.",
				SupportedGenerationMethods: []string{"chat"},
				UserDefined:                true,
			}
			nativeByID[id] = native
			nativeByID[name] = native
		}

	}

	// Synthesize bare family entries only after every directly listed model is
	// recorded, so a directly listed base model always wins over its variants.
	directIDs := make([]string, 0, len(byID))
	for id := range byID {
		directIDs = append(directIDs, id)
	}
	for _, id := range directIDs {
		slug := strings.TrimPrefix(id, "agy/")
		baseSlug := StripEffortSuffix(slug)
		if baseSlug == slug {
			continue
		}
		baseID := "agy/" + baseSlug
		if _, exists := byID[baseID]; exists {
			continue
		}
		baseName := StripEffortLabel(byID[id].DisplayName)
		if baseName == "" || baseName == baseSlug || LooksLikeModelSlug(baseName) {
			baseName = HumanizeModelName(baseSlug)
		}
		byID[baseID] = pluginabi.ModelInfo{
			ID:                         baseID,
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                baseName,
			Name:                       baseID,
			Description:                "Discovered from the installed official agy CLI with configurable reasoning effort.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		}
	}

	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	models := make([]pluginabi.ModelInfo, 0, len(ids))
	for _, id := range ids {
		m := byID[id]
		EnrichModelInfo(&m)
		models = append(models, m)
	}
	ApplyVariantEffortLevels(models)
	return models, nativeByID
}

func StandardBuiltinModels() []pluginabi.ModelInfo {
	models := []pluginabi.ModelInfo{
		{
			ID:                         "agy/default",
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                "Antigravity CLI (default model)",
			Name:                       "agy/default",
			Description:                "Uses the default model selected by the installed official agy CLI.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		},
		{
			ID:                         "gemini-3.8-flash",
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                "Gemini 3.8 Flash",
			Name:                       "gemini-3.8-flash",
			Description:                "Standard Gemini 3.8 Flash model with configurable reasoning effort.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		},
		{
			ID:                         "gemini-3.8-flash-high",
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                "Gemini 3.8 Flash (High)",
			Name:                       "gemini-3.8-flash-high",
			Description:                "Standard Gemini 3.8 Flash model with high thinking effort.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		},
		{
			ID:                         "gemini-3.8-flash-medium",
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                "Gemini 3.8 Flash (Medium)",
			Name:                       "gemini-3.8-flash-medium",
			Description:                "Standard Gemini 3.8 Flash model with medium thinking effort.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		},
		{
			ID:                         "gemini-3.8-flash-low",
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                "Gemini 3.8 Flash (Low)",
			Name:                       "gemini-3.8-flash-low",
			Description:                "Standard Gemini 3.8 Flash model with low thinking effort.",
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		},
	}
	for i := range models {
		EnrichModelInfo(&models[i])
	}
	ApplyVariantEffortLevels(models)
	return models
}

func BuiltinCatalog() ([]pluginabi.ModelInfo, map[string]string) {
	models := StandardBuiltinModels()
	nativeByID := map[string]string{
		"agy/default":                     "",
		"antigravity/default":             "",
		"default":                         "",
		"Antigravity CLI (default model)": "",
		"gemini-3.8-flash":                "gemini-3.8-flash",
		"Gemini 3.8 Flash":                "gemini-3.8-flash",
		"gemini-3.8-flash-high":           "gemini-3.8-flash-high",
		"Gemini 3.8 Flash (High)":         "gemini-3.8-flash-high",
		"gemini-3.8-flash-medium":         "gemini-3.8-flash-medium",
		"Gemini 3.8 Flash (Medium)":       "gemini-3.8-flash-medium",
		"gemini-3.8-flash-low":            "gemini-3.8-flash-low",
		"Gemini 3.8 Flash (Low)":          "gemini-3.8-flash-low",
	}
	return models, nativeByID
}

func ContainsFold(values []string, target string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}

func NormalizeCachedModelNames(models []pluginabi.ModelInfo) []pluginabi.ModelInfo {
	out := CloneModels(models)
	for i := range out {
		if out[i].ID != "" {
			out[i].Name = out[i].ID
		}
	}
	ApplyVariantEffortLevels(out)
	return out
}

var supportedThinkingLevels = []string{"low", "medium", "high", "xhigh", "max"}

// variantThinkingLevels adds "minimal" because a discovered -minimal variant is
// confirmation that the installed agy CLI accepts it.
var variantThinkingLevels = CanonicalThinkingLevelOrder()

// EnrichModelInfo fills context limits, token limits, modalities, and reasoning
// capability metadata so CLIProxyAPI's /v1/models and thinking pipeline see
// complete model capabilities.
func EnrichModelInfo(m *pluginabi.ModelInfo) {
	if m == nil {
		return
	}
	if m.ContextLength == 0 || m.MaxCompletionTokens == 0 {
		ctxLen, maxComp := ModelLimits(m.ID)
		if m.ContextLength == 0 {
			m.ContextLength = ctxLen
		}
		if m.MaxCompletionTokens == 0 {
			m.MaxCompletionTokens = maxComp
		}
	}
	if m.InputTokenLimit == 0 && m.ContextLength > 0 {
		m.InputTokenLimit = m.ContextLength
	}
	if m.OutputTokenLimit == 0 && m.MaxCompletionTokens > 0 {
		m.OutputTokenLimit = m.MaxCompletionTokens
	}
	inputMods, outputMods := ModelModalities(m.ID)
	if len(m.SupportedInputModalities) == 0 {
		m.SupportedInputModalities = inputMods
	}
	if len(m.SupportedOutputModalities) == 0 {
		m.SupportedOutputModalities = outputMods
	}
	if m.Thinking == nil && SupportsEffort(m.ID) && ExtractEffortSuffix(m.ID) == "" {
		m.Thinking = &pluginabi.ThinkingSupport{
			Levels: append([]string(nil), supportedThinkingLevels...),
		}
	}
	if m.Thinking != nil && len(m.SupportedParameters) == 0 {
		m.SupportedParameters = []string{"reasoning_effort"}
	}
}

func canonicalModelKey(id string) string {
	lower := strings.ToLower(strings.TrimSpace(id))
	lower = strings.TrimPrefix(lower, "antigravity/")
	lower = strings.TrimPrefix(lower, "agy/")
	return lower
}

func removeStringParam(params []string, target string) []string {
	if len(params) == 0 {
		return nil
	}
	out := make([]string, 0, len(params))
	for _, p := range params {
		if p != target {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ApplyVariantEffortLevels derives each base model's Thinking.Levels from the <base>-<effort>
// variants present in models and clears Thinking on effort-pinned variant entries.
func ApplyVariantEffortLevels(models []pluginabi.ModelInfo) {
	effortsByBase := map[string]map[string]bool{}
	for _, m := range models {
		key := canonicalModelKey(m.ID)
		if base, effort, _ := SplitEffortSuffix(key); effort != "" {
			if effortsByBase[base] == nil {
				effortsByBase[base] = map[string]bool{}
			}
			effortsByBase[base][effort] = true
		}
	}
	for i := range models {
		key := canonicalModelKey(models[i].ID)
		if _, effort, _ := SplitEffortSuffix(key); effort != "" {
			models[i].Thinking = nil
			models[i].SupportedParameters = removeStringParam(models[i].SupportedParameters, "reasoning_effort")
			continue
		}
		if found := effortsByBase[key]; len(found) > 0 {
			levels := make([]string, 0, len(found))
			for _, effort := range variantThinkingLevels {
				if found[effort] {
					levels = append(levels, effort)
				}
			}
			models[i].Thinking = &pluginabi.ThinkingSupport{Levels: levels}
			if !ContainsFold(models[i].SupportedParameters, "reasoning_effort") {
				models[i].SupportedParameters = append(models[i].SupportedParameters, "reasoning_effort")
			}
			continue
		}
		if !SupportsEffort(models[i].ID) {
			models[i].Thinking = nil
			models[i].SupportedParameters = removeStringParam(models[i].SupportedParameters, "reasoning_effort")
		}
	}
}

func CloneModels(in []pluginabi.ModelInfo) []pluginabi.ModelInfo {
	out := make([]pluginabi.ModelInfo, len(in))
	copy(out, in)
	for i := range out {
		out[i].SupportedGenerationMethods = append([]string(nil), out[i].SupportedGenerationMethods...)
		out[i].SupportedParameters = append([]string(nil), out[i].SupportedParameters...)
		out[i].SupportedInputModalities = append([]string(nil), out[i].SupportedInputModalities...)
		out[i].SupportedOutputModalities = append([]string(nil), out[i].SupportedOutputModalities...)
		if out[i].Thinking != nil {
			thinkingCopy := *out[i].Thinking
			thinkingCopy.Levels = append([]string(nil), out[i].Thinking.Levels...)
			out[i].Thinking = &thinkingCopy
		}
		EnrichModelInfo(&out[i])
	}
	return out
}
