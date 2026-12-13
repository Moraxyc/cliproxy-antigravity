package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

// agy acp ignores audio blocks and embedded resource blobs, but attaches a file given as a
// resource_link, so audio, video and documents are written to the workdir and linked.

type PromptBlock = map[string]any

const (
	MaxBytes       = 100 << 20
	MediaDirName   = ".cliproxy_media"
	CacheTTL       = 24 * time.Hour
	CacheMaxBytes  = 256 << 20
	CacheMaxFiles  = 256
	TempEvictAfter = 10 * time.Minute
	pcm16Rate      = 16000
)

var ErrMissingData = errors.New("attachment has no data")

var (
	mediaCacheMu   sync.Mutex
	activeMediaRef = map[string]int{}
)

func ActiveMediaRefCount() int {
	mediaCacheMu.Lock()
	defer mediaCacheMu.Unlock()
	return len(activeMediaRef)
}

func acquireMediaRefLocked(path string) {
	activeMediaRef[path]++
}

func releaseOneMediaRefLocked(path string) {
	if activeMediaRef[path] <= 1 {
		delete(activeMediaRef, path)
	} else {
		activeMediaRef[path]--
	}
}

func ReleaseRefs(paths []string) {
	if len(paths) == 0 {
		return
	}
	mediaCacheMu.Lock()
	for _, path := range paths {
		releaseOneMediaRefLocked(path)
	}
	mediaCacheMu.Unlock()
}

func ReleaseAndClearAttachments(attachments *[]PromptBlock) {
	if attachments != nil && len(*attachments) > 0 {
		ReleaseRefs(PathsFromBlocks(*attachments))
		*attachments = nil
	}
}

func PathsFromBlocks(blocks []PromptBlock) []string {
	var paths []string
	for _, b := range blocks {
		if b["type"] != "resource_link" {
			continue
		}
		uri, _ := b["uri"].(string)
		if p, ok := strings.CutPrefix(uri, "file://"); ok && p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func ensurePrivateMediaDir(workdir string) (string, error) {
	base := workdir
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, MediaDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating media directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspecting media directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("media directory %s must be a real directory, not a symlink", dir)
	}
	if workdir == "" || runtime.GOOS != "windows" {
		if err := config.ValidateStagingDirPrivacy(dir, info); err != nil {
			return "", fmt.Errorf("media directory privacy check failed: %w", err)
		}
	}
	return dir, nil
}

// ImageBlock turns a data URL or public https URL into an ACP image block. Local paths are
// refused: in ACP mode nothing on the CLIProxyAPI host is readable through a request.
func ImageBlock(ref string) (PromptBlock, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
			return nil, fmt.Errorf("unsupported data URL: base64 encoding is required")
		}
		mimeType := strings.TrimPrefix(strings.SplitN(ref[:comma], ";", 2)[0], "data:")
		data := ref[comma+1:]
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return nil, fmt.Errorf("invalid base64 image: %w", err)
		}
		return PromptBlock{"type": "image", "mimeType": agytypes.NonEmpty(mimeType, "image/png"), "data": data}, nil
	case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
		raw, mimeType, err := FetchRemoteAttachment(ref, ImageMaxBytes)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(mimeType, "image/") {
			mimeType = http.DetectContentType(raw)
		}
		return PromptBlock{"type": "image", "mimeType": mimeType, "data": base64.StdEncoding.EncodeToString(raw)}, nil
	default:
		return nil, fmt.Errorf("only data: and https image URLs are accepted in acp mode")
	}
}

func MediaBlock(block map[string]any, workdir string, requestKeep map[string]bool) (PromptBlock, string, error) {
	path, mimeType, err := stageMediaBlock(block, workdir, requestKeep)
	if err != nil {
		return nil, "", err
	}
	link := PromptBlock{"type": "resource_link", "uri": "file://" + path, "name": filepath.Base(path), "mimeType": mimeType}
	return link, mediaLabel(mimeType), nil
}

// PrintMediaMention stages an audio, video, or file attachment under the media
// cache and returns an @path mention for agy print mode. When mediaRefs is
// non-nil, the cache reference stays held until the caller releases it.
func PrintMediaMention(block map[string]any, workdir string, mediaRefs *[]string) (string, string, error) {
	var requestKeep map[string]bool
	if mediaRefs != nil && len(*mediaRefs) > 0 {
		requestKeep = make(map[string]bool, len(*mediaRefs))
		for _, p := range *mediaRefs {
			requestKeep[p] = true
		}
	}
	path, mimeType, err := stageMediaBlock(block, workdir, requestKeep)
	if err != nil {
		return "", "", err
	}
	if mediaRefs != nil {
		*mediaRefs = append(*mediaRefs, path)
	} else {
		ReleaseRefs([]string{path})
	}
	return "@" + path, mediaLabel(mimeType), nil
}

func stageMediaBlock(block map[string]any, workdir string, requestKeep map[string]bool) (string, string, error) {
	kind, _ := block["type"].(string)
	var data []byte
	var mimeType, name string
	var err error
	switch kind {
	case "input_audio":
		audio, _ := block["input_audio"].(map[string]any)
		encoded, _ := audio["data"].(string)
		format, _ := audio["format"].(string)
		encoded = strings.TrimSpace(encoded)
		if encoded == "" {
			return "", "", ErrMissingData
		}
		if strings.HasPrefix(encoded, "data:") {
			data, mimeType, err = decodeMediaRef(encoded, "audio/"+format)
		} else {
			data, err = base64.StdEncoding.DecodeString(encoded)
			mimeType = SniffMediaType(data, "audio/"+format)
		}
		if err != nil {
			return "", "", fmt.Errorf("invalid audio attachment: %w", err)
		}
		if strings.EqualFold(format, "pcm16") && mimeType == "audio/pcm16" {
			data, mimeType = wavFromPCM16(data), "audio/wav"
		}
	case "video_url", "input_video":
		if data, mimeType, err = decodeMediaRef(MediaBlockRef(block), "video/mp4"); err != nil {
			return "", "", err
		}
	case "file", "input_file":
		name = nestedString(block, "file", "filename")
		if data, mimeType, err = decodeMediaRef(MediaBlockRef(block), mimeFromName(name)); err != nil {
			return "", "", err
		}
	default:
		return "", "", fmt.Errorf("unsupported media block %q", kind)
	}
	if len(data) == 0 {
		return "", "", fmt.Errorf("empty %s attachment", kind)
	}
	if len(data) > MaxBytes {
		return "", "", fmt.Errorf("attachment larger than %d bytes", MaxBytes)
	}
	path, err := StageMedia(data, mimeType, name, workdir, requestKeep)
	if err != nil {
		return "", "", err
	}
	if requestKeep != nil {
		requestKeep[path] = true
	}
	return path, mimeType, nil
}

func MediaBlockRef(block map[string]any) string {
	kind, _ := block["type"].(string)
	var refs []string
	switch kind {
	case "video_url", "input_video":
		url, _ := block["url"].(string)
		videoURL, _ := block["video_url"].(string)
		refs = []string{nestedString(block, "video_url", "url"), nestedString(block, "input_video", "url"), nestedString(block, "input_video", "data"), url, videoURL}
	case "file", "input_file":
		data, _ := block["file_data"].(string)
		refs = []string{nestedString(block, "file", "file_data"), data, nestedString(block, "file", "file_url")}
	}
	for _, ref := range refs {
		if ref = strings.TrimSpace(ref); ref != "" {
			return ref
		}
	}
	return ""
}

func IsInlineMediaBlock(block map[string]any) bool {
	if block["type"] == "input_audio" {
		return true
	}
	ref := strings.ToLower(MediaBlockRef(block))
	return ref != "" && !strings.HasPrefix(ref, "http://") && !strings.HasPrefix(ref, "https://")
}

func MediaKindLabel(kind string) string {
	switch kind {
	case "input_audio":
		return "audio"
	case "video_url", "input_video":
		return "video"
	default:
		return "file"
	}
}

func StagePrintImage(ref, workdir string, requestKeep map[string]bool) (string, error) {
	ref = strings.TrimSpace(ref)
	var data []byte
	var mimeType string
	var err error
	switch {
	case strings.HasPrefix(ref, "data:image/"):
		data, mimeType, err = decodeMediaRef(ref, "image/png")
	case strings.HasPrefix(ref, "https://"):
		data, mimeType, err = FetchRemoteAttachment(ref, ImageMaxBytes)
		if err == nil && !strings.HasPrefix(mimeType, "image/") {
			mimeType = http.DetectContentType(data)
		}
	default:
		return "", fmt.Errorf("only data:image/ and https image URLs are accepted in print mode")
	}
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(mimeType, "image/") || len(data) == 0 || len(data) > ImageMaxBytes {
		return "", fmt.Errorf("invalid image attachment")
	}
	return StageMedia(data, mimeType, "", workdir, requestKeep)
}

func nestedString(block map[string]any, outer, inner string) string {
	m, _ := block[outer].(map[string]any)
	s, _ := m[inner].(string)
	return strings.TrimSpace(s)
}

func decodeMediaRef(ref, fallbackType string) ([]byte, string, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		return nil, "", ErrMissingData
	case strings.HasPrefix(ref, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
			return nil, "", fmt.Errorf("unsupported data URL: base64 encoding is required")
		}
		declared := strings.TrimPrefix(strings.SplitN(ref[:comma], ";", 2)[0], "data:")
		data, err := base64.StdEncoding.DecodeString(ref[comma+1:])
		if err != nil {
			return nil, "", fmt.Errorf("invalid base64 attachment: %w", err)
		}
		return data, SniffMediaType(data, agytypes.NonEmpty(declared, fallbackType)), nil
	case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
		data, mimeType, err := FetchRemoteAttachment(ref, MaxBytes)
		if err != nil {
			return nil, "", err
		}
		return data, SniffMediaType(data, agytypes.NonEmpty(mimeType, fallbackType)), nil
	default:
		data, err := base64.StdEncoding.DecodeString(ref)
		if err != nil {
			return nil, "", fmt.Errorf("attachment is not a data URL, an https URL or base64")
		}
		return data, SniffMediaType(data, fallbackType), nil
	}
}

// SniffMediaType trusts the bytes over the declared type: CLIProxyAPI labels every audio type it does
// not know (m4a, aac, webm) as mp3.
func SniffMediaType(data []byte, declared string) string {
	declared = strings.ToLower(strings.TrimSpace(declared))
	audio := strings.HasPrefix(declared, "audio/")
	switch {
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE":
		return "audio/wav"
	case len(data) >= 2 && data[0] == 0xFF && data[1]&0xF6 == 0xF0:
		return "audio/aac"
	case bytes.HasPrefix(data, []byte("ID3")), len(data) >= 2 && data[0] == 0xFF && data[1]&0xE0 == 0xE0:
		return "audio/mpeg"
	case bytes.HasPrefix(data, []byte("fLaC")):
		return "audio/flac"
	case bytes.HasPrefix(data, []byte("OggS")):
		return "audio/ogg"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		if audio || string(data[8:11]) == "M4A" {
			return "audio/mp4"
		}
		return "video/mp4"
	case bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		if audio {
			return "audio/webm"
		}
		return "video/webm"
	case bytes.HasPrefix(data, []byte("%PDF")):
		return "application/pdf"
	}
	if declared != "" && declared != "application/octet-stream" {
		return declared
	}
	return http.DetectContentType(data)
}

func wavFromPCM16(pcm []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(pcm16Rate), uint32(pcm16Rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

var mediaExtensions = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif",
	"audio/wav": ".wav", "audio/mpeg": ".mp3", "audio/flac": ".flac", "audio/ogg": ".ogg",
	"audio/mp4": ".m4a", "audio/webm": ".weba", "audio/aac": ".aac", "video/mp4": ".mp4",
	"video/webm": ".webm", "video/quicktime": ".mov", "application/pdf": ".pdf", "text/plain": ".txt",
	"text/csv": ".csv", "application/json": ".json", "text/markdown": ".md", "text/html": ".html",
}

func mimeFromName(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	for t, e := range mediaExtensions {
		if e == ext {
			return t
		}
	}
	return mime.TypeByExtension(ext)
}

func mediaExtension(mimeType, name string) string {
	if ext := mediaExtensions[strings.SplitN(mimeType, ";", 2)[0]]; ext != "" {
		return ext
	}
	if ext := strings.ToLower(filepath.Ext(name)); len(ext) > 1 && len(ext) <= 6 && strings.IndexFunc(ext[1:], func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) == -1 {
		return ext
	}
	if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

func mediaLabel(mimeType string) string {
	switch {
	case strings.HasPrefix(mimeType, "audio/"):
		return "audio"
	case strings.HasPrefix(mimeType, "video/"):
		return "video"
	case strings.HasPrefix(mimeType, "image/"):
		return "image"
	default:
		return "file"
	}
}

func StageMedia(data []byte, mimeType, name, workdir string, requestKeep map[string]bool) (string, error) {
	mediaCacheMu.Lock()
	defer mediaCacheMu.Unlock()

	dir, err := ensurePrivateMediaDir(workdir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	path, err := filepath.Abs(filepath.Join(dir, hex.EncodeToString(sum[:12])+mediaExtension(mimeType, name)))
	if err != nil {
		return "", err
	}

	now := time.Now()
	if _, err := os.Stat(path); err == nil {
		_ = os.Chtimes(path, now, now)
		acquireMediaRefLocked(path)
		if err := evictMediaCacheLocked(dir, path, requestKeep, now); err != nil {
			releaseOneMediaRefLocked(path)
			return "", err
		}
		return path, nil
	}

	tmp, err := os.CreateTemp(dir, "media-*.tmp")
	if err != nil {
		return "", fmt.Errorf("writing attachment: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("writing attachment: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("writing attachment: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("writing attachment: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("writing attachment: %w", err)
	}
	acquireMediaRefLocked(path)
	if err := evictMediaCacheLocked(dir, path, requestKeep, now); err != nil {
		releaseOneMediaRefLocked(path)
		if !requestKeep[path] && activeMediaRef[path] == 0 {
			_ = os.Remove(path)
		}
		return "", err
	}
	return path, nil
}

type cachedMediaFile struct {
	path    string
	size    int64
	modTime time.Time
}

func isStagingTempFile(name string) bool {
	return strings.HasPrefix(name, "media-") && strings.HasSuffix(name, ".tmp")
}

func evictMediaCacheLocked(dir, keepPath string, requestKeep map[string]bool, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	isProtected := func(p string) bool {
		return p == keepPath || requestKeep[p] || activeMediaRef[p] > 0
	}
	var evictable []cachedMediaFile
	var totalBytes int64
	var protectedBytes int64
	var totalFiles int
	var protectedFiles int
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		p, err := filepath.Abs(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if isStagingTempFile(entry.Name()) {
			if now.Sub(info.ModTime()) > TempEvictAfter {
				_ = os.Remove(p)
			}
			continue
		}
		if !isProtected(p) && now.Sub(info.ModTime()) > CacheTTL {
			_ = os.Remove(p)
			continue
		}
		totalBytes += info.Size()
		totalFiles++
		if isProtected(p) {
			protectedBytes += info.Size()
			protectedFiles++
			continue
		}
		evictable = append(evictable, cachedMediaFile{path: p, size: info.Size(), modTime: info.ModTime()})
	}

	if totalFiles > CacheMaxFiles || totalBytes > CacheMaxBytes {
		sort.Slice(evictable, func(i, j int) bool {
			return evictable[i].modTime.Before(evictable[j].modTime)
		})
		for _, item := range evictable {
			if totalFiles <= CacheMaxFiles && totalBytes <= CacheMaxBytes {
				break
			}
			if os.Remove(item.path) == nil {
				totalFiles--
				totalBytes -= item.size
			}
		}
	}
	if protectedFiles > CacheMaxFiles || protectedBytes > CacheMaxBytes {
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("in-flight attachments (%d files, %d bytes) exceed the media cache limit (%d files, %d bytes)", protectedFiles, protectedBytes, CacheMaxFiles, CacheMaxBytes), http.StatusRequestEntityTooLarge)
	}
	return nil
}
