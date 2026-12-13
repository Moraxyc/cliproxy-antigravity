package media

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSSRFBlocksLoopbackAndPrivateURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	if _, err := ImageBlock(srv.URL + "/img.png"); err == nil {
		t.Fatal("expected loopback httptest URL to be blocked by SSRF check")
	}
	for _, blocked := range []string{
		"http://example.com/cleartext.png",
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal.png",
		"http://192.168.1.1/router.png",
		"http://localhost/local.png",
		"http://[::1]/v6.png",
		"https://user:pass@example.com/private.png",
		"file:///etc/passwd",
	} {
		if _, err := ImageBlock(blocked); err == nil {
			t.Errorf("expected %q to be blocked", blocked)
		}
	}
	if !IsDisallowedIP(net.ParseIP("100.64.0.1")) {
		t.Fatal("expected CGNAT IP to be disallowed")
	}

	// Verify CheckRedirect strips Referer before forwarding to a redirect target and blocks HTTP downgrade.
	client := NewSSRFSafeHTTPClient()
	redirectReq, _ := http.NewRequest(http.MethodGet, "https://cdn.example.com/target.png", nil)
	redirectReq.Header.Set("Referer", "https://signed.example.com/secret?token=abc")
	prevReq, _ := http.NewRequest(http.MethodGet, "https://signed.example.com/secret?token=abc", nil)
	if err := client.CheckRedirect(redirectReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("valid public redirect failed: %v", err)
	}
	if got := redirectReq.Header.Get("Referer"); got != "" {
		t.Fatalf("expected Referer to be stripped on redirect, got %q", got)
	}
	httpRedirectReq, _ := http.NewRequest(http.MethodGet, "http://cdn.example.com/downgrade.png", nil)
	if err := client.CheckRedirect(httpRedirectReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected redirect to HTTP URL to be rejected")
	}
}

func TestRemoteAttachmentFetchValidPublicHost(t *testing.T) {
	prev := RemoteFetchClientOverride
	RemoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("png-bytes")),
			}, nil
		}),
	}
	t.Cleanup(func() { RemoteFetchClientOverride = prev })

	block, err := ImageBlock("https://example.com/diagram.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block["type"] != "image" || block["mimeType"] != "image/png" {
		t.Fatalf("unexpected block: %+v", block)
	}
}

func TestACPMediaSniffingAndStaging(t *testing.T) {
	workdir := t.TempDir()
	keep := map[string]bool{}
	t.Cleanup(func() {
		var paths []string
		for p := range keep {
			paths = append(paths, p)
		}
		ReleaseRefs(paths)
	})

	// PCM16 wraps as WAV; m4a labeled as mp3 sniffs as audio/mp4.
	pcmBlock, label, err := MediaBlock(map[string]any{
		"type":        "input_audio",
		"input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4}), "format": "pcm16"},
	}, workdir, keep)
	if err != nil || label != "audio" || pcmBlock["mimeType"] != "audio/wav" {
		t.Fatalf("pcm16: block=%+v label=%q err=%v", pcmBlock, label, err)
	}
	wavPath := strings.TrimPrefix(pcmBlock["uri"].(string), "file://")
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil || !bytes.HasPrefix(wavBytes, []byte("RIFF")) {
		t.Fatalf("staged WAV missing RIFF header: %v", err)
	}

	m4aHeader := append([]byte{0, 0, 0, 24}, []byte("ftypM4A ")...)
	m4aBlock, _, err := MediaBlock(map[string]any{
		"type":        "input_audio",
		"input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(m4aHeader), "format": "mp3"},
	}, workdir, keep)
	if err != nil || m4aBlock["mimeType"] != "audio/mp4" {
		t.Fatalf("m4a sniff failed: block=%+v err=%v", m4aBlock, err)
	}

	pdfBlock, label, err := MediaBlock(map[string]any{
		"type": "file",
		"file": map[string]any{"filename": "doc.pdf", "file_data": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n"))},
	}, workdir, keep)
	if err != nil || label != "file" || pdfBlock["mimeType"] != "application/pdf" {
		t.Fatalf("pdf: block=%+v label=%q err=%v", pdfBlock, label, err)
	}
}

func TestACPMediaCacheEviction(t *testing.T) {
	dir := t.TempDir()
	mediaDir := filepath.Join(dir, MediaDirName)
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Expired file (> TTL) and stale staging media-*.tmp file are evicted when staging a new file.
	expired := filepath.Join(mediaDir, "old.pdf")
	staleTmp := filepath.Join(mediaDir, "media-orphan.tmp")
	finalTmp := filepath.Join(mediaDir, "payload.tmp")
	_ = os.WriteFile(expired, []byte("old"), 0o600)
	_ = os.WriteFile(staleTmp, []byte("tmp"), 0o600)
	_ = os.WriteFile(finalTmp, []byte("final-tmp"), 0o600)
	oldTime := time.Now().Add(-CacheTTL - time.Hour)
	_ = os.Chtimes(expired, oldTime, oldTime)
	_ = os.Chtimes(staleTmp, oldTime, oldTime)
	recentOld := time.Now().Add(-time.Hour)
	_ = os.Chtimes(finalTmp, recentOld, recentOld)

	for i := 0; i < CacheMaxFiles+2; i++ {
		p := filepath.Join(mediaDir, fmt.Sprintf("extra-%03d.bin", i))
		_ = os.WriteFile(p, []byte("x"), 0o600)
		ts := time.Now().Add(-time.Duration(i+1) * time.Second)
		_ = os.Chtimes(p, ts, ts)
	}

	kept, err := StageMedia([]byte("%PDF-1.7\nfresh"), "application/pdf", "fresh.pdf", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ReleaseRefs([]string{kept})
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("kept file missing: %v", err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatal("expired file was not evicted")
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatal("stale media-*.tmp file was not evicted")
	}
	if _, err := os.Stat(finalTmp); !os.IsNotExist(err) {
		t.Fatal("oldest non-staging .tmp file should be counted and evicted cleanly")
	}
	entries, _ := os.ReadDir(mediaDir)
	if len(entries) > CacheMaxFiles {
		t.Fatalf("expected <= %d files after eviction, got %d", CacheMaxFiles, len(entries))
	}
}

func TestACPProtectedMediaCountLimit(t *testing.T) {
	dir := t.TempDir()
	requestKeep := map[string]bool{}
	t.Cleanup(func() {
		var paths []string
		for p := range requestKeep {
			paths = append(paths, p)
		}
		ReleaseRefs(paths)
	})
	for i := 0; i < CacheMaxFiles; i++ {
		p, err := StageMedia([]byte(fmt.Sprintf("file-%d", i)), "text/plain", fmt.Sprintf("f-%d.txt", i), dir, requestKeep)
		if err != nil {
			t.Fatalf("unexpected error staging file %d: %v", i, err)
		}
		requestKeep[p] = true
	}
	_, err := StageMedia([]byte("overflow-file"), "text/plain", "overflow.txt", dir, requestKeep)
	var pe *pluginabi.Error
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 RequestEntityTooLarge for >CacheMaxFiles protected files, got %v", err)
	}
}

func TestMediaBlockAcceptsAudioDataURLAndNestedVideo(t *testing.T) {
	for _, tc := range []struct {
		name, ext string
		block     PromptBlock
	}{
		{"pcm16 data URL", ".wav", PromptBlock{"type": "input_audio", "input_audio": map[string]any{"data": " data:audio/pcm16;base64,AAA= ", "format": "pcm16"}}},
		{"video URL", ".mp4", PromptBlock{"type": "input_video", "input_video": map[string]any{"url": "data:video/mp4;base64,AA=="}}},
		{"video data", ".mp4", PromptBlock{"type": "input_video", "input_video": map[string]any{"data": "AA=="}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link, _, err := MediaBlock(tc.block, t.TempDir(), nil)
			paths := PathsFromBlocks([]PromptBlock{link})
			defer ReleaseRefs(paths)
			if err != nil || len(paths) != 1 || filepath.Ext(paths[0]) != tc.ext {
				t.Fatalf("paths=%v err=%v", paths, err)
			}
			if tc.ext == ".wav" {
				data, err := os.ReadFile(paths[0])
				if err != nil || len(data) != 46 || string(data[:4]) != "RIFF" {
					t.Fatalf("PCM16 conversion: bytes=%q err=%v", data, err)
				}
			}
		})
	}
	for _, kind := range []string{"input_audio", "input_video", "input_file"} {
		if _, _, err := MediaBlock(PromptBlock{"type": kind}, t.TempDir(), nil); !errors.Is(err, ErrMissingData) {
			t.Errorf("%s: expected ErrMissingData, got %v", kind, err)
		}
	}
}

func TestMediaExtensionFiltersUnsafeFilenameSuffixes(t *testing.T) {
	for name, want := range map[string]string{
		"name.A1": ".a1", "name.": ".bin", "name.a:b": ".bin", "name.a b": ".bin",
		"name.a$": ".bin", "name.é": ".bin", "name.abcdef": ".bin",
	} {
		if got := mediaExtension("application/x-cliproxy-test-unknown", name); got != want {
			t.Errorf("mediaExtension(%q) = %q, want %q", name, got, want)
		}
	}
}
