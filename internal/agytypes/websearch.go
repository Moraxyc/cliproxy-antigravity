package agytypes

import "encoding/json"

// geminiSearchToolKeys are the Gemini built-in tool keys that ask for Google Search
// grounding, in both REST (camelCase) and SDK (snake_case) spellings.
var geminiSearchToolKeys = []string{"googleSearch", "google_search", "googleSearchRetrieval", "google_search_retrieval"}

// RequestsGoogleSearch reports whether a Gemini request body declares a Google Search tool,
// directly or inside the {"request": {...}} envelope that Gemini CLI clients send.
func RequestsGoogleSearch(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var body struct {
		Tools   json.RawMessage `json:"tools"`
		Request *struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"request"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	if declaresGoogleSearch(body.Tools) {
		return true
	}
	return body.Request != nil && declaresGoogleSearch(body.Request.Tools)
}

func declaresGoogleSearch(rawTools json.RawMessage) bool {
	var tools []map[string]json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return false
	}
	for _, tool := range tools {
		for _, key := range geminiSearchToolKeys {
			if value, ok := tool[key]; ok && len(value) > 0 && string(value) != "null" {
				return true
			}
		}
	}
	return false
}
