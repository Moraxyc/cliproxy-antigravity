package acp

import (
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	"strings"
	"testing"
)

const idleBanner = "\n⚠ agent executor error: generating and executing: request failed: stream idle timeout (5m0s): context deadline exceeded\n"

func TestACPIdleBanner(t *testing.T) {
	for _, s := range []string{
		idleBanner,
		strings.Replace(idleBanner, "):", ") :", 1),
		strings.Replace(strings.Replace(idleBanner, "⚠", "⚠️  ", 1), "5m0s", "1m2.5s", 1),
	} {
		for i := 1; i <= len(s); i++ {
			if !streamHeldForLeadingBanner(s[:i]) {
				t.Fatalf("released at byte %d", i)
			}
		}
		err := ClassifyWarningReply(s)
		if err == nil {
			t.Fatal("missing error")
		}
		p := pluginabi.AsError(err)
		if p.Code != "agy_upstream_stream_timeout" || p.HTTPStatus != 504 || !p.Retryable {
			t.Fatal(p)
		}
	}
	for _, s := range []string{"example: " + idleBanner, idleBanner + "example", strings.Replace(idleBanner, "5m0s", "oops", 1), strings.Replace(idleBanner, "⚠", "", 1)} {
		if agy.IsErrorBanner(s) || streamHeldForLeadingBanner(s) {
			t.Errorf("misclassified %s", s)
		}
	}
}
