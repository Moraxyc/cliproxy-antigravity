package agy

import (
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/openai"
)

func TestAgyUsageCacheNormalizationOnJSONDecode(t *testing.T) {
	const prefix = `{"input_tokens":2297,"output_tokens":24,"cache_read_tokens":15227`
	tests := []struct {
		name      string
		total     string
		wantInput int
		wantTotal int
	}{
		{name: "total excludes cache", total: `,"total_tokens":2321`, wantInput: 17524, wantTotal: 17548},
		{name: "total includes cache", total: `,"total_tokens":17548`, wantInput: 17524, wantTotal: 17548},
		{name: "total absent", wantInput: 17524, wantTotal: 17548},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire := prefix + tt.total + "}"
			result, err := ParseJSONOutput([]byte(`{"status":"SUCCESS","usage":` + wire + "}"))
			if err != nil {
				t.Fatal(err)
			}
			usage := result.Usage
			if usage.InputTokens != tt.wantInput || usage.CacheReadTokens != 15227 || usage.TotalTokens != tt.wantTotal {
				t.Errorf("usage = %+v", usage)
			}
			openAI := openai.OpenAIUsage(usage)
			if openAI["prompt_tokens"] != tt.wantInput || openAI["total_tokens"] != tt.wantTotal {
				t.Errorf("OpenAI usage = %v", openAI)
			}
		})
	}
}
