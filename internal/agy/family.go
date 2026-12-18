package agy

import (
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// Bare Gemini family resolution mirrors CLIProxyAPI's Antigravity catalog rules
// (internal/antigravitycatalog): a bare family ID such as "gemini-4-neon" that
// the account catalog only exposes through suffixed variants is resolved to a
// concrete variant using the requested thinking level or a deterministic order.

var defaultBareGeminiVariantSuffixes = [...]string{"high", "medium", "xhigh", "low", "max", "minimal", "tiered"}

// canonicalThinkingLevelOrder lists Antigravity thinking levels from lowest to
// highest effort. "minimal" is only advertised when the agy catalog reports a
// matching variant, which confirms the installed CLI accepts it.
var canonicalThinkingLevelOrder = [...]string{"minimal", "low", "medium", "high", "xhigh", "max"}

func DefaultBareGeminiVariantSuffixes() []string {
	out := make([]string, len(defaultBareGeminiVariantSuffixes))
	copy(out, defaultBareGeminiVariantSuffixes[:])
	return out
}

func CanonicalThinkingLevelOrder() []string {
	out := make([]string, len(canonicalThinkingLevelOrder))
	copy(out, canonicalThinkingLevelOrder[:])
	return out
}

// NormalizeThinkingLevelString converts an Antigravity thinking level string
// (for example "THINKING_LEVEL_MAX", "EXTRA_HIGH", "xhigh") into its canonical
// lowercase form, or "" when the value is not a thinking level.
func NormalizeThinkingLevelString(raw string) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	upper = strings.TrimPrefix(upper, "THINKING_LEVEL_")
	switch upper {
	case "MINIMAL":
		return "minimal"
	case "LOW":
		return "low"
	case "MEDIUM":
		return "medium"
	case "HIGH":
		return "high"
	case "EXTRA_HIGH", "XHIGH":
		return "xhigh"
	case "MAX":
		return "max"
	default:
		return ""
	}
}

// BareGeminiVariantPriority returns the preference rank of a bare Gemini variant
// suffix (lower is higher priority), or -1 for an unsupported suffix.
func BareGeminiVariantPriority(suffix string) int {
	norm := strings.ToLower(strings.TrimSpace(suffix))
	for i, candidate := range defaultBareGeminiVariantSuffixes {
		if norm == candidate {
			return i
		}
	}
	return -1
}

// BareGeminiFamilyID splits a suffixed Antigravity Gemini model ID into its bare
// family ID and variant suffix ("gemini-4-neon-high" -> "gemini-4-neon", "high").
func BareGeminiFamilyID(modelID string) (family, variant string, ok bool) {
	norm := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.HasPrefix(norm, "gemini-") {
		return "", "", false
	}
	sep := strings.LastIndexByte(norm, '-')
	if sep <= len("gemini-") || sep >= len(norm)-1 {
		return "", "", false
	}
	stem := norm[:sep]
	suffix := norm[sep+1:]
	if strings.HasSuffix(stem, "-tiered") {
		return "", "", false
	}
	if suffix == "tiered" || NormalizeThinkingLevelString(suffix) == suffix {
		return stem, suffix, true
	}
	return "", "", false
}

// IsBareGeminiFamilyID reports whether modelID is a candidate bare Gemini family
// ID rather than a suffixed thinking or tiered variant.
func IsBareGeminiFamilyID(modelID string) bool {
	norm := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.HasPrefix(norm, "gemini-") || len(norm) <= len("gemini-") {
		return false
	}
	if sep := strings.LastIndexByte(norm, '-'); sep > len("gemini-") && sep < len(norm)-1 {
		suffix := norm[sep+1:]
		if suffix == "tiered" || NormalizeThinkingLevelString(suffix) == suffix {
			return false
		}
	}
	return true
}

// ResolveBareGeminiVariant picks a concrete suffixed variant for a bare Gemini
// family ID from the account catalog. The requested thinking level wins when a
// matching variant exists; otherwise the deterministic default variant order is
// used. The returned level is the canonical thinking level of the chosen variant,
// or "" for "tiered" variants that carry their own effort handling.
func ResolveBareGeminiVariant(family, level string, models []pluginabi.ModelInfo) (variant, resolvedLevel string, ok bool) {
	norm := strings.TrimPrefix(canonicalModelKey(family), "antigravity/")
	if !IsBareGeminiFamilyID(norm) {
		return "", "", false
	}
	variants := map[string]string{}
	tiered := ""
	for _, m := range models {
		id := canonicalModelKey(m.ID)
		if id == norm {
			continue
		}
		if stem, okTiered := strings.CutSuffix(id, "-tiered"); okTiered && stem == norm {
			if tiered == "" {
				tiered = id
			}
			continue
		}
		base, effort, _ := SplitEffortSuffix(id)
		if base == norm && effort != "" {
			if _, exists := variants[effort]; !exists {
				variants[effort] = id
			}
		}
	}
	if len(variants) == 0 && tiered == "" {
		return "", "", false
	}
	if requested := NormalizeThinkingLevelString(level); requested != "" {
		if id, found := variants[requested]; found {
			return id, requested, true
		}
	}
	for _, suffix := range defaultBareGeminiVariantSuffixes {
		if suffix == "tiered" {
			if tiered != "" {
				return tiered, "", true
			}
			continue
		}
		if id, found := variants[suffix]; found {
			return id, suffix, true
		}
	}
	return "", "", false
}
