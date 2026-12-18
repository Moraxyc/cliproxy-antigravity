package acp

import (
	"strings"
	"testing"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const observedNotFoundBanner = "\n⚠ NOT_FOUND (code 404): Requested entity was not found.\n"

func TestACPNotFoundBanner(t *testing.T) {
	for _, text := range []string{observedNotFoundBanner, strings.Replace(strings.ToLower(observedNotFoundBanner), "⚠", "⚠️", 1)} {
		for i := 1; i <= len(text); i++ {
			if !streamHeldForLeadingBanner(text[:i]) {
				t.Errorf("released after %d bytes: %q", i, text[:i])
				break
			}
		}
		if streamHeldForLeadingBanner(text + "This is an example.") {
			t.Errorf("held trailing explanation after %q", text)
		}
		pe := pluginabi.AsError(ClassifyWarningReply(text))
		if pe.Code != "agy_upstream_not_found" || pe.HTTPStatus != 502 || !pe.Retryable {
			t.Errorf("unexpected classification: %+v", pe)
		}
	}
	for _, text := range []string{"The API returned " + observedNotFoundBanner, "⚠ Your app returned a 404.", strings.TrimPrefix(observedNotFoundBanner, "\n⚠ "), observedNotFoundBanner + "This is an example.", "⚠ NOT_FOUND (code 404): Another message."} {
		if err := ClassifyWarningReply(text); err != nil {
			t.Errorf("changed ordinary reply %q: %v", text, err)
		}
	}
}
