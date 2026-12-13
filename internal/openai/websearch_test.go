package openai

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const legacyNoReadPreamble = "You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n" +
	"Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n" +
	"You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"

func TestRequestsWebSearch(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"camelCase googleSearch", `{"contents":[],"tools":[{"googleSearch":{}}]}`, true},
		{"snake_case google_search", `{"contents":[],"tools":[{"google_search":{}}]}`, true},
		{"legacy googleSearchRetrieval", `{"tools":[{"googleSearchRetrieval":{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC"}}}]}`, true},
		{"legacy google_search_retrieval", `{"tools":[{"google_search_retrieval":{}}]}`, true},
		{"beside function declarations", `{"tools":[{"functionDeclarations":[{"name":"f"}]},{"googleSearch":{}}]}`, true},
		{"gemini-cli request envelope", `{"model":"m","request":{"contents":[],"tools":[{"googleSearch":{}}]}}`, true},
		{"function declarations only", `{"tools":[{"functionDeclarations":[{"name":"googleSearch"}]}]}`, false},
		{"openai function named googleSearch", `{"messages":[],"tools":[{"type":"function","function":{"name":"googleSearch"}}]}`, false},
		{"openai responses web_search", `{"input":[],"tools":[{"type":"function","name":"f"},{"type":"web_search"}]}`, true},
		{"openai responses web_search_preview", `{"input":[],"tools":[{"type":"web_search_preview","search_context_size":"low"}]}`, true},
		{"anthropic web_search", `{"messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, true},
		{"search disabled", `{"tools":[{"type":"web_search"}],"tool_choice":"none"}`, false},
		{"disabled in envelope", `{"request":{"tools":[{"type":"web_search_preview"}],"tool_choice":"none"}}`, false},
		{"disabled outside envelope", `{"tool_choice":"none","request":{"tools":[{"type":"web_search"}]}}`, false},
		{"disabled search needs no limits", `{"tool_choice":"none","tools":[{"type":"web_search_20250305","max_uses":1}]}`, false},
		{"Anthropic opt-out", `{"tool_choice":{"type":"none"},"tools":[{"type":"web_search_20250305","max_uses":1}]}`, false},
		{"Anthropic opt-out in envelope", `{"request":{"tool_choice":{"type":"none"},"tools":[{"type":"web_search_20250305"}]}}`, false},
		{"Anthropic automatic search", `{"tool_choice":{"type":"auto"},"tools":[{"type":"web_search_20250305"}]}`, true},
		{"null limits", `{"tools":[{"type":"web_search","filters":null,"allowed_domains":null,"blocked_domains":null,"max_uses":null}]}`, true},
		{"null nested limits", `{"tools":[{"type":"web_search","filters":{"allowed_domains":null,"blocked_domains":null}}]}`, true},
		{"empty domain filters", `{"tools":[{"type":"web_search","filters":{}}]}`, true},
		{"automatic search", `{"tool_choice":"auto","tools":[{"type":"web_search"}]}`, true},
		{"required search", `{"tool_choice":"required","tools":[{"type":"web_search"}]}`, true},
		{"Gemini search unchanged", `{"tool_choice":"none","tools":[{"googleSearch":{}}]}`, true},
		{"openai function named web_search", `{"input":[],"tools":[{"type":"function","name":"web_search"}]}`, false},
		{"other built-in type", `{"input":[],"tools":[{"type":"web_searcher"}]}`, false},
		{"type not a string", `{"input":[],"tools":[{"type":["web_search"]}]}`, false},
		{"googleSearch null", `{"tools":[{"googleSearch":null}]}`, false},
		{"no tools", `{"contents":[]}`, false},
		{"tools null", `{"tools":null}`, false},
		{"tools not an array", `{"tools":{"googleSearch":{}}}`, false},
		{"empty", ``, false},
		{"invalid json", `{"tools":[`, false},
		{"top-level array", `[{"googleSearch":{}}]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := RequestsWebSearch([]byte(tc.raw)); err != nil || got != tc.want {
				t.Fatalf("RequestsWebSearch(%s) = %v, %v, want %v, nil", tc.raw, got, err, tc.want)
			}
		})
	}
}

func TestDecodeExecutorRequestReadsSearchFromOriginalRequest(t *testing.T) {
	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"news today?"}]}`)
	searched, err := DecodeExecutorRequest(pluginabi.ExecutorRequest{
		Payload:         payload,
		OriginalRequest: []byte(`{"contents":[{"role":"user","parts":[{"text":"news today?"}]}],"tools":[{"googleSearch":{}}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !searched.WebSearch {
		t.Fatal("googleSearch in the original Gemini request must enable web search")
	}
	plain, err := DecodeExecutorRequest(pluginabi.ExecutorRequest{Payload: payload, OriginalRequest: payload})
	if err != nil {
		t.Fatal(err)
	}
	if plain.WebSearch {
		t.Fatal("a request without googleSearch must keep web search off")
	}
	if _, err := DecodeExecutorRequest(pluginabi.ExecutorRequest{Payload: []byte(`{"messages":[]}`), OriginalRequest: []byte(`{"tools":[{"googleSearch":{}}]}`)}); err == nil {
		t.Fatal("an invalid chat payload must still be rejected")
	}
}

func TestPromptWithoutWebSearchIsUnchanged(t *testing.T) {
	req, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := BuildChatPromptWithAttachments(req, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prompt, legacyNoReadPreamble) {
		t.Fatalf("prompt without web search changed its preamble:\n%s", prompt)
	}
}

func TestWebSearchPromptAllowsOnlySearchAcrossInlineToolsAndSplit(t *testing.T) {
	req, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"news today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.WebSearch = true
	prompt, err := BuildChatPromptWithAttachments(req, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, BridgeReadPolicy) || strings.Contains(prompt, "network") {
		t.Fatalf("web search prompt still forbids network tools:\n%s", prompt)
	}
	for _, want := range []string{"search_web", "filesystem", "shell", "browser", "URL-fetching"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("web search prompt must mention %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(prompt, BridgeSearchPolicy) {
		t.Fatalf("web search prompt must carry BridgeSearchPolicy:\n%s", prompt)
	}

	sysSplit, _, err := BuildChatPromptSplit(req, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sysSplit, strings.TrimSpace(BridgeSearchPolicyHybrid)) || strings.Contains(sysSplit, "network") {
		t.Fatalf("split system prompt must carry hybrid web search policy:\n%s", sysSplit)
	}

	withTools, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"news today?"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	withTools.WebSearch = true
	promptTools, err := BuildChatPromptWithAttachments(withTools, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(promptTools, BridgeSearchPolicyWithTools) || !strings.Contains(promptTools, "<function_calls>") {
		t.Fatalf("web search + client tools prompt missing combined policy:\n%s", promptTools)
	}
	sysToolsSplit, _, err := BuildChatPromptSplit(withTools, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sysToolsSplit, strings.TrimSpace(BridgeSearchPolicyHybridWithTools)) {
		t.Fatalf("split web search + client tools prompt missing hybrid policy:\n%s", sysToolsSplit)
	}
}

func TestStagedWebSearchPromptKeepsSearchAndSingleFileRead(t *testing.T) {
	req, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"news today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.WebSearch = true
	built, err := BuildChatPromptWithAttachments(req, "", "", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	inline, err := BuildChatPromptWithAttachments(req, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	restaged := WithStagedReadPolicy(inline)
	for name, staged := range map[string]string{"built staged": built, "restaged inline": restaged} {
		if !strings.Contains(staged, BridgeSearchPolicyStaged) {
			t.Fatalf("%s prompt lost BridgeSearchPolicyStaged:\n%s", name, staged)
		}
		if !strings.Contains(staged, "search_web") || !strings.Contains(staged, "read only that file") {
			t.Fatalf("%s prompt must allow search_web and still limit reads to the staged file:\n%s", name, staged)
		}
	}
	handoffTools := FileHandoffPromptWithSearch("/tmp/turn-1/prompt.txt", built, true, false, true)
	if !strings.Contains(handoffTools, "search_web") || strings.Contains(handoffTools, "exclusively") {
		t.Fatalf("staged web-search handoff with client tools must allow search_web:\n%s", handoffTools)
	}
	plain, _ := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	plainInline, _ := BuildChatPromptWithAttachments(plain, "", "", false, nil)
	if !strings.Contains(WithStagedReadPolicy(plainInline), BridgeReadPolicyStaged) {
		t.Fatal("restaging a prompt without web search must keep BridgeReadPolicyStaged")
	}
}

func TestResumedAndFollowUpConversationsAnnounceWebSearch(t *testing.T) {
	req, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"and today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := BuildChatPromptWithAttachments(req, "native-conv", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plain != "and today?" {
		t.Fatalf("resumed turn without web search must pass the content through, got %q", plain)
	}
	req.WebSearch = true
	searched, err := BuildChatPromptWithAttachments(req, "native-conv", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(searched, WebSearchTurnNote) || !strings.Contains(searched, "and today?") {
		t.Fatalf("resumed turn with web search must carry the search note and the message, got %q", searched)
	}
	if strings.Contains(searched, "You are answering a request forwarded") {
		t.Fatal("resumed turn must not repeat the session preamble")
	}

	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	mediaReq, err := DecodeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"check audio and search"},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var followAttach []media.PromptBlock
	follow, err := BuildFollowUpPromptWithSearch(mediaReq.Messages, false, true, t.TempDir(), &followAttach, ToolChoiceDirective{})
	t.Cleanup(func() { media.ReleaseAndClearAttachments(&followAttach) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(follow, BridgeSearchPolicyMedia) || strings.Contains(follow, "no shell, editor, or network tools") {
		t.Fatalf("ACP follow-up with media in web-search session must preserve search_web:\n%s", follow)
	}
}
