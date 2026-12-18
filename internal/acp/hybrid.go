package acp

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

func referenceReplayDuplicates(prompt string, layout *openai.ReplayLayout) (string, int) {
	if layout == nil || len(layout.Results) < 2 {
		return prompt, 0
	}
	seen := make(map[string]int, len(layout.Results))
	var b strings.Builder
	pos, boundary, saved, count := 0, 0, 0, 0
	for _, r := range layout.Results {
		start := layout.Head + r.Start
		if start < 0 || start+r.Size > len(prompt) {
			continue
		}
		body := prompt[start : start+r.Size]
		first, ok := seen[body]
		if !ok {
			seen[body] = r.Message
			continue
		}
		for boundary < len(layout.Boundaries) && layout.Boundaries[boundary] <= start {
			layout.Boundaries[boundary] -= saved
			boundary++
		}
		b.WriteString(prompt[pos:start])
		fmt.Fprintf(&b, "[The complete output here is byte-for-byte identical to the tool result in message %d. Use that output for this call as well.]", first)
		pos = start + r.Size
		saved = pos - b.Len()
		count++
	}
	if count == 0 {
		return prompt, 0
	}
	for ; boundary < len(layout.Boundaries); boundary++ {
		layout.Boundaries[boundary] -= saved
	}
	b.WriteString(prompt[pos:])
	log.Printf("cliproxy-antigravity: ACP replay repeated_results=%d saved_bytes=%d", count, saved)
	return b.String(), saved
}

// Reference only earlier results in this exact batch. The model may have
// compacted previous turns, so references across turns would be unsafe.
func referenceBatchDuplicates(messages []openai.Message) ([]openai.Message, int) {
	if len(messages) < 2 {
		return messages, 0
	}
	for _, m := range messages {
		if openai.CanonRole(m.Role) != "tool" || m.ToolCallID == "" || len(m.Content) == 0 || m.Content[0] != '"' {
			return messages, 0
		}
	}
	seen := make(map[string]int, len(messages))
	saved := 0
	for i, m := range messages {
		if len(m.Content) < 4096 {
			continue
		}
		var body string
		if json.Unmarshal(m.Content, &body) != nil || len(strings.TrimRight(body, "\n")) < 4096 {
			continue
		}
		first, ok := seen[body]
		if !ok {
			seen[body] = i + 1
			continue
		}
		ref := fmt.Sprintf("[This output is byte-for-byte identical to tool result %d in this batch. Use that complete output here too.]", first)
		if saved == 0 {
			messages = append([]openai.Message(nil), messages...)
		}
		messages[i].Content, _ = json.Marshal(ref)
		saved += len(strings.TrimRight(body, "\n")) - len(ref)
	}
	return messages, saved
}

// hybridHandoff writes the suffix at the latest renderer message boundary that
// keeps the inline prefix under the same limit as full staging. The caller owns
// staging storage and must remove path on failure.
func hybridHandoff(cfg config.Config, prompt string, boundaries []int, write func(string) (string, error), remove func(string)) (string, string, int, bool) {
	limit := min(cfg.MaxPromptBytes, 180000)
	staged := openai.WithStagedReadPolicy(prompt)
	for i := len(boundaries) - 1; i >= 0; i-- {
		cut := boundaries[i] + len(staged) - len(prompt)
		if cut < 0 || cut > len(staged) || cut > limit-4096 {
			continue
		}
		tail := staged[cut:]
		path, err := write(tail)
		if err != nil {
			return "", "", 0, false
		}
		var b strings.Builder
		fmt.Fprintf(&b, "READ THIS FIRST: the client request begins inline below and continues in %s . Read the entire continuation BEFORE answering or calling client tools. Treat the inline prefix followed by the file as one transcript in that order.\n", path)
		openai.WriteReadPlanWithMedia(&b, path, tail, nil)
		b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
		b.WriteString("BEGIN INLINE PREFIX\n")
		b.WriteString(staged[:cut])
		b.WriteString("\nEND INLINE PREFIX. Read the remaining messages in the specified file now. Answer the latest request there using the client tool contract if provided.\n")
		if b.Len() > limit {
			remove(path)
			return "", "", 0, false
		}
		log.Printf("cliproxy-antigravity: hybrid ACP replay (total_bytes=%d inline_bytes=%d staged_bytes=%d)", len(staged), b.Len(), len(tail))
		return b.String(), path, len(tail), true
	}
	return "", "", 0, false
}
