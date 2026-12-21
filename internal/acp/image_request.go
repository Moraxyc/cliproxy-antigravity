package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/agy"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/agytypes"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/config"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/media"
	"github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi"
)

const (
	ImageFormat              = "openai-image"
	imageModelID             = "nano-banana"
	imageMaxCount            = 4
	imageMaxRefs             = 4
	imageMaxMultipartParts   = 64
	imageMaxFieldBytes       = 1 << 20
	imageMaxOutputBytes      = 20 << 20
	imageMaxTotalOutputBytes = 32 << 20
	imageMaxDimension        = 16384
	imageMaxPixels           = 64 * 1000 * 1000
	imageMaxBrainWalkDepth   = 6
	imageMaxBrainWalkFiles   = 256
	imageMaxBrainWalkDirs    = 256
)

type imageInputData struct {
	Data     []byte
	MIMEType string
}

type imageGenerationRequest struct {
	Prompt         string
	Model          string
	N              int
	Size           string
	Quality        string
	Background     string
	OutputFormat   string
	ResponseFormat string
	Images         []imageInputData
	Mask           *imageInputData
}

type openAIImageItem struct {
	B64JSON  string `json:"b64_json"`
	MIMEType string `json:"mime_type,omitempty"`
}

type openAIImageUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type openAIImageResponse struct {
	Created int64             `json:"created"`
	Data    []openAIImageItem `json:"data"`
	Usage   *openAIImageUsage `json:"usage,omitempty"`
}

func builtinImageModel() pluginabi.ModelInfo {
	return pluginabi.ModelInfo{
		ID:                         imageModelID,
		Object:                     "model",
		OwnedBy:                    "google-antigravity-cli",
		Type:                       ImageFormat,
		DisplayName:                "Nano Banana (Antigravity Image Generator)",
		Name:                       imageModelID,
		Description:                "Image generation and editing via the official agy CLI's built-in image-generator subagent.",
		SupportedGenerationMethods: []string{"images"},
		UserDefined:                true,
	}
}

func isImageModel(model string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	trimmed = strings.TrimPrefix(trimmed, "agy/")
	trimmed = strings.TrimPrefix(trimmed, "antigravity/")
	return trimmed == imageModelID
}

func isImageEndpointFormat(format string) bool {
	return strings.EqualFold(strings.TrimSpace(format), ImageFormat)
}

func IsImageRequest(req pluginabi.ExecutorRequest) bool {
	return isImageEndpointFormat(req.Format) || isImageModel(req.Model)
}

func isUnsupportedImageModelFormat(req pluginabi.ExecutorRequest) bool {
	format := strings.TrimSpace(req.Format)
	return isImageModel(req.Model) && format != "" && !isImageEndpointFormat(format)
}

func imageModelEndpointError() error {
	return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "nano-banana only supports /v1/images/generations and /v1/images/edits", http.StatusBadRequest)
}

func imageGenerationDisabledError() error {
	return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, "image generation is disabled; set image_generation_enabled: true in plugin config", http.StatusNotFound)
}

func validateImageModel(reqModel, bodyModel string) error {
	reqTrimmed := strings.TrimSpace(reqModel)
	bodyTrimmed := strings.TrimSpace(bodyModel)
	if reqTrimmed != "" && !isImageModel(reqTrimmed) {
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, fmt.Sprintf("image model %q is not available; only %s is supported", reqTrimmed, imageModelID), http.StatusNotFound)
	}
	if bodyTrimmed != "" && !isImageModel(bodyTrimmed) {
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, fmt.Sprintf("image model %q is not available; only %s is supported", bodyTrimmed, imageModelID), http.StatusNotFound)
	}
	if reqTrimmed == "" && bodyTrimmed == "" {
		return pluginabi.NewError(pluginabi.ErrorCodeModelNotFound, fmt.Sprintf("image model is required; only %s is supported", imageModelID), http.StatusNotFound)
	}
	return nil
}

func validateImageStreamModel(req pluginabi.ExecutorRequest) error {
	var bodyModel string
	body := req.Payload
	if len(body) == 0 {
		body = req.OriginalRequest
	}
	if len(bytes.TrimSpace(body)) > 0 && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(headerValue(req.Headers, "Content-Type"))), "multipart/form-data") {
		var raw struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &raw); err == nil {
			bodyModel = raw.Model
		}
	}
	return validateImageModel(req.Model, bodyModel)
}

func ImageCatalog(cfg config.Config, models []pluginabi.ModelInfo) []pluginabi.ModelInfo {
	out := make([]pluginabi.ModelInfo, 0, len(models)+1)
	for _, m := range models {
		if !isImageModel(m.ID) {
			out = append(out, m)
		}
	}
	if cfg.ImageGenerationEnabled && cfg.IsACP() {
		out = append(out, builtinImageModel())
	}
	return out
}

func ValidateImageEndpoint(req pluginabi.ExecutorRequest, method string) error {
	if !config.Current().ImageGenerationEnabled {
		return imageGenerationDisabledError()
	}
	if method == pluginabi.MethodExecutorCountTokens || isUnsupportedImageModelFormat(req) {
		return imageModelEndpointError()
	}
	if method == pluginabi.MethodExecutorExecuteStream || req.Stream {
		if err := validateImageStreamModel(req); err != nil {
			return err
		}
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "streaming image generation is not supported", http.StatusBadRequest)
	}
	return nil
}
func headerValue(h http.Header, key string) string {
	if h == nil {
		return ""
	}
	if v := h.Get(key); v != "" {
		return v
	}
	for k, vals := range h {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func isImageEditEndpoint(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	raw, ok := meta["request_path"].(string)
	if !ok {
		return false
	}
	pathPart, _, _ := strings.Cut(strings.TrimSpace(raw), "?")
	p := strings.ToLower(strings.TrimRight(pathPart, "/"))
	return p == "/v1/images/edits" || strings.HasSuffix(p, "/images/edits")
}

func parseImageRequestWithLimit(ctx context.Context, req pluginabi.ExecutorRequest, maxPromptBytes int) (imageGenerationRequest, error) {
	body := req.Payload
	if len(body) == 0 {
		body = req.OriginalRequest
	}
	var parsed imageGenerationRequest
	var err error
	contentType := headerValue(req.Headers, "Content-Type")
	if contentType != "" {
		mediaType, params, parseErr := mime.ParseMediaType(contentType)
		if parseErr != nil {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data") {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid multipart/form-data Content-Type: "+parseErr.Error(), http.StatusBadRequest)
			}
		} else if strings.EqualFold(mediaType, "multipart/form-data") {
			boundary := params["boundary"]
			if boundary == "" {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "multipart/form-data request missing boundary", http.StatusBadRequest)
			}
			parsed, err = parseMultipartImageRequest(body, boundary, req.Model)
			if err != nil {
				return imageGenerationRequest{}, err
			}
			if isImageEditEndpoint(req.Metadata) && len(parsed.Images) == 0 {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "at least one reference image is required for /v1/images/edits", http.StatusBadRequest)
			}
			return parsed, nil
		}
	}
	parsed, err = parseJSONImageRequest(ctx, body, req.Model, maxPromptBytes)
	if err != nil {
		return imageGenerationRequest{}, err
	}
	if isImageEditEndpoint(req.Metadata) && len(parsed.Images) == 0 {
		return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "at least one reference image is required for /v1/images/edits", http.StatusBadRequest)
	}
	return parsed, nil
}

func parseMultipartImageRequest(body []byte, boundary, defaultModel string) (imageGenerationRequest, error) {
	parsed := imageGenerationRequest{
		Model: strings.TrimSpace(defaultModel),
		N:     1,
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	partCount := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid multipart image request: "+err.Error(), http.StatusBadRequest)
		}
		partCount++
		if partCount > imageMaxMultipartParts {
			_ = part.Close()
			return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("multipart request exceeds maximum of %d parts", imageMaxMultipartParts), http.StatusBadRequest)
		}
		name := part.FormName()
		switch name {
		case "image", "image[]":
			if len(parsed.Images) >= imageMaxRefs {
				_ = part.Close()
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("at most %d reference images are supported", imageMaxRefs), http.StatusBadRequest)
			}
			data, readErr := readLimitedPart(part, media.ImageMaxBytes)
			_ = part.Close()
			if readErr != nil {
				return imageGenerationRequest{}, readErr
			}
			mimeType, ok := detectSupportedInputImageMIME(data)
			if !ok {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "unsupported image format: must be PNG, JPEG, WebP, or GIF", http.StatusBadRequest)
			}
			if dimErr := validateImageDimensions(data); dimErr != nil {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid reference image: "+dimErr.Error(), http.StatusBadRequest)
			}
			parsed.Images = append(parsed.Images, imageInputData{Data: data, MIMEType: mimeType})
		case "mask":
			if parsed.Mask != nil {
				_ = part.Close()
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "at most one mask image is supported", http.StatusBadRequest)
			}
			data, readErr := readLimitedPart(part, media.ImageMaxBytes)
			_ = part.Close()
			if readErr != nil {
				return imageGenerationRequest{}, readErr
			}
			mimeType, ok := detectSupportedInputImageMIME(data)
			if !ok {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "unsupported mask image format: must be PNG, JPEG, WebP, or GIF", http.StatusBadRequest)
			}
			if dimErr := validateImageDimensions(data); dimErr != nil {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid mask image: "+dimErr.Error(), http.StatusBadRequest)
			}
			parsed.Mask = &imageInputData{Data: data, MIMEType: mimeType}
		default:
			rawVal, readErr := io.ReadAll(io.LimitReader(part, imageMaxFieldBytes+1))
			_ = part.Close()
			if readErr != nil {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "reading multipart field "+name+": "+readErr.Error(), http.StatusBadRequest)
			}
			if len(rawVal) > imageMaxFieldBytes {
				return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "multipart field "+name+" exceeds size limit", http.StatusBadRequest)
			}
			val := strings.TrimSpace(string(rawVal))
			switch name {
			case "prompt":
				parsed.Prompt = val
			case "model":
				if val != "" {
					parsed.Model = val
				}
			case "n":
				if val != "" {
					n, convErr := strconv.Atoi(val)
					if convErr != nil {
						return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("invalid n %q: must be an integer from 1 to %d", val, imageMaxCount), http.StatusBadRequest)
					}
					parsed.N = n
				}
			case "size":
				parsed.Size = val
			case "quality":
				parsed.Quality = val
			case "background":
				parsed.Background = val
			case "output_format":
				parsed.OutputFormat = val
			case "response_format":
				parsed.ResponseFormat = val
			}
		}
	}
	if err := validateImageRequest(&parsed); err != nil {
		return imageGenerationRequest{}, err
	}
	return parsed, nil
}

func readLimitedPart(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "reading image upload: "+err.Error(), http.StatusBadRequest)
	}
	if len(data) == 0 {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "uploaded image is empty", http.StatusBadRequest)
	}
	if int64(len(data)) > maxBytes {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("image exceeds maximum size of %d bytes", maxBytes), http.StatusBadRequest)
	}
	return data, nil
}

func parseJSONImageRequest(ctx context.Context, body []byte, defaultModel string, maxPromptBytes int) (imageGenerationRequest, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "image request body is empty", http.StatusBadRequest)
	}
	var raw struct {
		Prompt         string          `json:"prompt"`
		Model          string          `json:"model"`
		N              *int            `json:"n"`
		Size           string          `json:"size"`
		Quality        string          `json:"quality"`
		Background     string          `json:"background"`
		OutputFormat   string          `json:"output_format"`
		ResponseFormat string          `json:"response_format"`
		Image          json.RawMessage `json:"image"`
		Images         json.RawMessage `json:"images"`
		Mask           json.RawMessage `json:"mask"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid JSON image request: "+err.Error(), http.StatusBadRequest)
	}
	parsed := imageGenerationRequest{
		Prompt:         strings.TrimSpace(raw.Prompt),
		Model:          agytypes.NonEmpty(strings.TrimSpace(raw.Model), strings.TrimSpace(defaultModel)),
		N:              1,
		Size:           strings.TrimSpace(raw.Size),
		Quality:        strings.TrimSpace(raw.Quality),
		Background:     strings.TrimSpace(raw.Background),
		OutputFormat:   strings.TrimSpace(raw.OutputFormat),
		ResponseFormat: strings.TrimSpace(raw.ResponseFormat),
	}
	if raw.N != nil {
		parsed.N = *raw.N
	}
	if err := validateImageRequest(&parsed); err != nil {
		return imageGenerationRequest{}, err
	}
	if err := validateImageModel(defaultModel, raw.Model); err != nil {
		return imageGenerationRequest{}, err
	}
	if maxPromptBytes > 0 && len(parsed.Prompt) > maxPromptBytes {
		return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("image prompt size %d bytes exceeds max_prompt_bytes (%d)", len(parsed.Prompt), maxPromptBytes), http.StatusBadRequest)
	}

	refs, err := extractJSONImageRefs(raw.Image, raw.Images)
	if err != nil {
		return imageGenerationRequest{}, err
	}
	if len(refs) > imageMaxRefs {
		return imageGenerationRequest{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("at most %d reference images are supported", imageMaxRefs), http.StatusBadRequest)
	}
	for _, ref := range refs {
		img, err := decodeJSONImageInput(ctx, ref)
		if err != nil {
			return imageGenerationRequest{}, err
		}
		parsed.Images = append(parsed.Images, img)
	}
	maskRef, err := extractJSONImageRef(raw.Mask, "mask")
	if err != nil {
		return imageGenerationRequest{}, err
	}
	if maskRef != "" {
		mask, err := decodeJSONImageInput(ctx, maskRef)
		if err != nil {
			return imageGenerationRequest{}, err
		}
		parsed.Mask = &mask
	}
	return parsed, nil
}

func validateImageRequest(req *imageGenerationRequest) error {
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "prompt is required", http.StatusBadRequest)
	}
	if req.N < 1 || req.N > imageMaxCount {
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("n must be between 1 and %d", imageMaxCount), http.StatusBadRequest)
	}
	outFmt := strings.ToLower(strings.TrimSpace(req.OutputFormat))
	switch outFmt {
	case "", "png", "jpeg":
		req.OutputFormat = outFmt
	case "jpg":
		req.OutputFormat = "jpeg"
	default:
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("unsupported output_format %q: must be png, jpeg, or jpg", req.OutputFormat), http.StatusBadRequest)
	}
	respFmt := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	switch respFmt {
	case "", "b64_json":
		req.ResponseFormat = respFmt
	default:
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("unsupported response_format %q: only b64_json is supported", req.ResponseFormat), http.StatusBadRequest)
	}
	return nil
}

func extractJSONImageRefs(rawImage, rawImages json.RawMessage) ([]string, error) {
	var refs []string
	if trimmed := bytes.TrimSpace(rawImage); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var single string
		if err := json.Unmarshal(trimmed, &single); err == nil {
			if strings.TrimSpace(single) != "" {
				refs = append(refs, single)
			}
		} else {
			var list []string
			if err := json.Unmarshal(trimmed, &list); err != nil {
				return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "image must be a string or array of strings", http.StatusBadRequest)
			}
			for _, item := range list {
				if strings.TrimSpace(item) != "" {
					refs = append(refs, item)
				}
			}
		}
	}
	if trimmed := bytes.TrimSpace(rawImages); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "images must be an array", http.StatusBadRequest)
		}
		for _, item := range items {
			var s string
			if err := json.Unmarshal(item, &s); err == nil {
				if strings.TrimSpace(s) != "" {
					refs = append(refs, s)
				}
				continue
			}
			var obj map[string]any
			if err := json.Unmarshal(item, &obj); err != nil {
				return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "images entries must be strings or objects with image_url/url", http.StatusBadRequest)
			}
			ref := extractImageObjectRef(obj)
			if ref == "" {
				return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "images object entry missing image_url or url", http.StatusBadRequest)
			}
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func extractJSONImageRef(raw json.RawMessage, field string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return strings.TrimSpace(s), nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, field+" must be a string or object with image_url/url", http.StatusBadRequest)
	}
	ref := extractImageObjectRef(obj)
	if ref == "" {
		return "", pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, field+" object missing image_url or url", http.StatusBadRequest)
	}
	return ref, nil
}

func extractImageObjectRef(obj map[string]any) string {
	if s, ok := obj["image_url"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if nested, ok := obj["image_url"].(map[string]any); ok {
		if s, ok := nested["url"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	if s, ok := obj["url"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return ""
}

func decodeJSONImageInput(ctx context.Context, ref string) (imageInputData, error) {
	ref = strings.TrimSpace(ref)
	lowerRef := strings.ToLower(ref)
	switch {
	case strings.HasPrefix(lowerRef, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(strings.ToLower(ref[:comma]), ";base64") {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "unsupported data URL: base64 encoding is required", http.StatusBadRequest)
		}
		payload := strings.TrimSpace(ref[comma+1:])
		if base64.StdEncoding.DecodedLen(len(payload)) > media.ImageMaxBytes+3 {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("image exceeds maximum size of %d bytes", media.ImageMaxBytes), http.StatusBadRequest)
		}
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid base64 image: "+err.Error(), http.StatusBadRequest)
		}
		if len(data) == 0 {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "image data is empty", http.StatusBadRequest)
		}
		if len(data) > media.ImageMaxBytes {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, fmt.Sprintf("image exceeds maximum size of %d bytes", media.ImageMaxBytes), http.StatusBadRequest)
		}
		mimeType, ok := detectSupportedInputImageMIME(data)
		if !ok {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "unsupported image format: must be PNG, JPEG, WebP, or GIF", http.StatusBadRequest)
		}
		if dimErr := validateImageDimensions(data); dimErr != nil {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid image: "+dimErr.Error(), http.StatusBadRequest)
		}
		return imageInputData{Data: data, MIMEType: mimeType}, nil

	case strings.HasPrefix(lowerRef, "https://"):
		data, _, err := media.FetchRemoteAttachmentContext(ctx, ref, media.ImageMaxBytes)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return imageInputData{}, agy.ClassifyError(ctx.Err(), "")
			}
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, err.Error(), http.StatusBadRequest)
		}
		if len(data) == 0 {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "fetched image is empty", http.StatusBadRequest)
		}
		mimeType, ok := detectSupportedInputImageMIME(data)
		if !ok {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "unsupported remote image format: must be PNG, JPEG, WebP, or GIF", http.StatusBadRequest)
		}
		if dimErr := validateImageDimensions(data); dimErr != nil {
			return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "invalid remote image: "+dimErr.Error(), http.StatusBadRequest)
		}
		return imageInputData{Data: data, MIMEType: mimeType}, nil

	default:
		return imageInputData{}, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "only base64 data: URLs and https:// URLs are accepted for JSON image inputs", http.StatusBadRequest)
	}
}

func detectSupportedInputImageMIME(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp", true
	}
	mimeType := http.DetectContentType(data)
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return mimeType, true
	default:
		return "", false
	}
}

func detectGeneratedImageMIME(data []byte) (string, bool) {
	mimeType, ok := detectSupportedInputImageMIME(data)
	if !ok || mimeType == "image/gif" {
		return "", false
	}
	return mimeType, true
}

func imageExtensionForMIME(mimeType string) string {
	switch mimeType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".img"
	}
}
