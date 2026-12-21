package acp

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
	_ "golang.org/x/image/webp"
)

func imageBrainSessionDir(accountHome, sessionID string) (string, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || sid == "." || sid == ".." || strings.ContainsAny(sid, `/\`) || filepath.Base(sid) != sid {
		return "", fmt.Errorf("invalid ACP session ID %q for image brain lookup", sessionID)
	}
	home := strings.TrimSpace(accountHome)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", fmt.Errorf("cannot determine account home directory for image lookup")
		}
	}
	absHome, err := filepath.Abs(filepath.Clean(home))
	if err != nil {
		return "", fmt.Errorf("resolving account home: %w", err)
	}
	brainRoot := filepath.Join(absHome, ".gemini", "antigravity-cli", "brain")
	sessionDir := filepath.Join(brainRoot, sid)
	rel, err := filepath.Rel(brainRoot, sessionDir)
	if err != nil || rel != sid {
		return "", fmt.Errorf("session directory escapes brain root")
	}
	return sessionDir, nil
}

func matchesAnyImageHash(data []byte, excluded [][32]byte) bool {
	if len(excluded) == 0 {
		return false
	}
	sum := sha256.Sum256(data)
	for _, ref := range excluded {
		if sum == ref {
			return true
		}
	}
	return false
}

func findAndDecodeGeneratedImage(brainDir, responseText string, excludeHashes ...[32]byte) (string, []byte, string, image.Image, error) {
	info, err := os.Lstat(brainDir)
	if err != nil {
		return "", nil, "", nil, pluginabi.NewError("agy_image_missing", "Antigravity image-generator did not produce an image directory", http.StatusBadGateway)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, "", nil, pluginabi.NewError("agy_image_missing", "Antigravity image brain directory is not a regular directory", http.StatusBadGateway)
	}

	for _, cand := range extractCandidatePaths(responseText) {
		resolved := cand
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(brainDir, resolved)
		}
		if data, mimeType, ok := readSafeBrainImage(brainDir, resolved); ok {
			if matchesAnyImageHash(data, excludeHashes) || validateImageDimensions(data) != nil {
				continue
			}
			decoded, _, decodeErr := safeDecodeImage(data)
			if decodeErr != nil {
				continue
			}
			return filepath.Clean(resolved), data, mimeType, decoded, nil
		}
	}

	type foundImage struct {
		path     string
		data     []byte
		mimeType string
		decoded  image.Image
		modTime  time.Time
	}
	var best foundImage
	hasBest := false
	walkSafeBrainDir(brainDir, 0, &brainWalkBudget{}, func(path string, fi os.FileInfo) {
		if !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > imageMaxOutputBytes {
			return
		}
		modTime := fi.ModTime()
		if hasBest {
			if modTime.Before(best.modTime) || (modTime.Equal(best.modTime) && path <= best.path) {
				return
			}
		}
		data, err := readBoundedRegularImage(path, imageMaxOutputBytes)
		if err != nil {
			return
		}
		mimeType, ok := detectGeneratedImageMIME(data)
		if !ok {
			return
		}
		if matchesAnyImageHash(data, excludeHashes) || validateImageDimensions(data) != nil {
			return
		}
		decoded, _, decodeErr := safeDecodeImage(data)
		if decodeErr != nil {
			return
		}
		best = foundImage{
			path:     path,
			data:     data,
			mimeType: mimeType,
			decoded:  decoded,
			modTime:  modTime,
		}
		hasBest = true
	})

	if !hasBest {
		return "", nil, "", nil, pluginabi.NewError("agy_image_missing", "Antigravity image-generator did not produce a valid image file", http.StatusBadGateway)
	}
	return best.path, best.data, best.mimeType, best.decoded, nil
}

func extractCandidatePaths(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		s = strings.Trim(s, "`'\"()[]<>")
		s = strings.TrimRight(s, ".,;:!?)]}\"'`")
		s = strings.TrimPrefix(s, "file://")
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}

	// Check lines and whitespace-delimited tokens so paths with or without markdown punctuation are found.
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			add(trimmed)
		}
		for _, tok := range strings.Fields(line) {
			add(tok)
			if idx := strings.Index(tok, "]("); idx >= 0 {
				add(tok[idx+2:])
			}
		}
	}
	return out
}

func readSafeBrainImage(brainDir, candidate string) ([]byte, string, bool) {
	cleanRoot := filepath.Clean(brainDir)
	cleanCand := filepath.Clean(candidate)
	rel, err := filepath.Rel(cleanRoot, cleanCand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, "", false
	}

	// Verify every path component under brainDir is not a symlink and not hidden (e.g. .user_uploaded or dotfiles).
	cur := cleanRoot
	parts := strings.Split(rel, string(filepath.Separator))
	var finalInfo os.FileInfo
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, "", false
		}
		if strings.HasPrefix(part, ".") {
			return nil, "", false
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			return nil, "", false
		}
		finalInfo = fi
	}
	if finalInfo == nil || !finalInfo.Mode().IsRegular() || finalInfo.Size() <= 0 || finalInfo.Size() > imageMaxOutputBytes {
		return nil, "", false
	}
	data, err := readBoundedRegularImage(cur, imageMaxOutputBytes)
	if err != nil {
		return nil, "", false
	}
	mimeType, ok := detectGeneratedImageMIME(data)
	if !ok {
		return nil, "", false
	}
	return data, mimeType, true
}

func readBoundedRegularImage(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxBytes {
		return nil, errors.New("not a valid bounded regular file")
	}
	var head [512]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("empty file")
	}
	if _, ok := detectGeneratedImageMIME(head[:n]); !ok {
		return nil, errors.New("not a generated image")
	}
	rest, err := io.ReadAll(io.LimitReader(f, maxBytes-int64(n)+1))
	if err != nil {
		return nil, err
	}
	if int64(n)+int64(len(rest)) > maxBytes {
		return nil, errors.New("image exceeds maximum size")
	}
	out := make([]byte, n+len(rest))
	copy(out, head[:n])
	copy(out[n:], rest)
	return out, nil
}

type brainWalkBudget struct {
	files int
	dirs  int
}

func walkSafeBrainDir(dir string, depth int, budget *brainWalkBudget, visit func(path string, fi os.FileInfo)) {
	if depth > imageMaxBrainWalkDepth || budget.files >= imageMaxBrainWalkFiles {
		return
	}
	remaining := (imageMaxBrainWalkFiles - budget.files) + (imageMaxBrainWalkDirs - budget.dirs)
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	entries, err := f.ReadDir(remaining)
	_ = f.Close()
	if err != nil && len(entries) == 0 {
		return
	}
	for _, entry := range entries {
		if budget.files >= imageMaxBrainWalkFiles {
			return
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		child := filepath.Join(dir, name)
		fi, err := os.Lstat(child)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if fi.IsDir() {
			if budget.dirs < imageMaxBrainWalkDirs {
				budget.dirs++
				walkSafeBrainDir(child, depth+1, budget, visit)
			}
			continue
		}
		budget.files++
		visit(child, fi)
	}
}

func validateImageDimensions(data []byte) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > imageMaxDimension || cfg.Height > imageMaxDimension {
		return fmt.Errorf("image dimensions %dx%d exceed allowed limit %d", cfg.Width, cfg.Height, imageMaxDimension)
	}
	if int64(cfg.Width)*int64(cfg.Height) > imageMaxPixels {
		return fmt.Errorf("image pixel count %dx%d exceeds allowed limit", cfg.Width, cfg.Height)
	}
	return nil
}

// safeDecodeImage decodes an image without letting a decoder bug take down the
// host process. golang.org/x/image v0.25.0's WebP decoder (GO-2026-5061) can
// return an image whose pixel data does not match its declared bounds, which
// panics later when the image is encoded. Reject any image whose decoded bounds
// differ from its header, and turn a decoder panic into an error.
func safeDecodeImage(data []byte) (img image.Image, format string, err error) {
	defer func() {
		if r := recover(); r != nil {
			img, format, err = nil, "", fmt.Errorf("image decoder panicked: %v", r)
		}
	}()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	img, format, err = image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if b := img.Bounds(); b.Dx() != cfg.Width || b.Dy() != cfg.Height {
		return nil, "", fmt.Errorf("decoded image is %dx%d but its header declares %dx%d", b.Dx(), b.Dy(), cfg.Width, cfg.Height)
	}
	return img, format, nil
}

// transcodeDecodedImage also recovers from encoder panics, so a malformed
// decoded image fails one request instead of the host process.
func transcodeDecodedImage(data []byte, img image.Image, currentMIME, targetFormat string) (out []byte, mimeType string, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, mimeType = nil, ""
			err = pluginabi.NewError("agy_image_transcode_failed", fmt.Sprintf("failed to encode %s output: encoder panicked: %v", targetFormat, r), http.StatusBadGateway)
		}
	}()
	switch targetFormat {
	case "":
		return data, currentMIME, nil
	case "png":
		if currentMIME == "image/png" {
			return data, currentMIME, nil
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, "", pluginabi.NewError("agy_image_transcode_failed", "failed to encode PNG output: "+err.Error(), http.StatusBadGateway)
		}
		if buf.Len() > imageMaxOutputBytes {
			return nil, "", pluginabi.NewError("agy_image_too_large", fmt.Sprintf("transcoded image exceeds maximum size of %d bytes", imageMaxOutputBytes), http.StatusBadGateway)
		}
		return buf.Bytes(), "image/png", nil
	case "jpeg":
		if currentMIME == "image/jpeg" {
			return data, currentMIME, nil
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
			return nil, "", pluginabi.NewError("agy_image_transcode_failed", "failed to encode JPEG output: "+err.Error(), http.StatusBadGateway)
		}
		if buf.Len() > imageMaxOutputBytes {
			return nil, "", pluginabi.NewError("agy_image_too_large", fmt.Sprintf("transcoded image exceeds maximum size of %d bytes", imageMaxOutputBytes), http.StatusBadGateway)
		}
		return buf.Bytes(), "image/jpeg", nil
	default:
		return nil, "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("unsupported output_format %q: must be png, jpeg, or jpg", targetFormat), http.StatusBadRequest)
	}
}
