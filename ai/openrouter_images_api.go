package ai

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// isOpenRouterImagesAPIOnlyError reports OpenRouter's rejection of an image generation model sent to chat/completions:
// "<model> is an image generation model and cannot be used with the chat/completions endpoint. Use the /api/v1/images endpoint instead."
func isOpenRouterImagesAPIOnlyError(status int, body []byte) bool {
	if status != http.StatusNotFound && status != http.StatusBadRequest {
		return false
	}
	text := strings.ToLower(string(body))
	return strings.Contains(text, "cannot be used with the chat/completions endpoint") && strings.Contains(text, "/images")
}

// buildOpenRouterImagesAPIPayload implements packages/ai/src/api/openrouter-images.ts buildParams (Pi c80b089fb2):
// text inputs join with "\n\n" (sanitized & trimmed), aspectRatio -> aspect_ratio, size -> resolution,
// response_format -> "b64_json", and image inputs become input_references.
func buildOpenRouterImagesAPIPayload(model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) (map[string]any, error) {
	var promptParts []string
	var references []map[string]any
	for _, item := range imagesCtx.Input {
		switch v := item.(type) {
		case TextContent:
			promptParts = append(promptParts, sanitizeSurrogates(v.Text))
		case ImageContent:
			mediaType := v.MimeType
			if mediaType == "" {
				mediaType = "application/octet-stream"
			}
			references = append(references, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + mediaType + ";base64," + v.Data}})
		}
	}
	prompt := strings.TrimSpace(strings.Join(promptParts, "\n\n"))
	if prompt == "" {
		return nil, errors.New("Image generation request requires a text prompt")
	}
	payload := map[string]any{
		"model":           model.ID,
		"prompt":          prompt,
		"response_format": "b64_json",
	}
	if options.AspectRatio != "" {
		payload["aspect_ratio"] = options.AspectRatio
	}
	if options.Size != "" {
		payload["resolution"] = options.Size
	}
	if len(references) > 0 {
		payload["input_references"] = references
	}
	return payload, nil
}

// finishOpenRouterImagesAPIResponse implements packages/ai/src/api/openrouter-images.ts parseResponse (Pi c80b089fb2).
func finishOpenRouterImagesAPIResponse(model ImageModel, options ProviderImagesOptions, resp *http.Response, data []byte, out AssistantImages) AssistantImages {
	body, err := decodeOpenRouterJSONValue(data)
	if err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
		return out
	}
	if options.OnResponse != nil {
		if err := options.OnResponse(ProviderResponse{Status: resp.StatusCode, Headers: headersToRecord(resp.Header)}, model); err != nil {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = err.Error()
			return out
		}
	}
	obj, ok := body.(map[string]any)
	if !ok || obj == nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = "Provider returned an unexpected response"
		return out
	}
	if usageVal, hasUsage := obj["usage"]; hasUsage {
		if _, isObj := usageVal.(map[string]any); isObj {
			parsed, err := parseOpenRouterImagesUsageValue(usageVal, model, true)
			if err != nil {
				out.StopReason = ImagesStopReasonError
				out.ErrorMessage = err.Error()
				return out
			}
			out.Usage = parsed
		}
	}
	if msg := formatOpenRouterChoiceError(obj["error"]); msg != "" {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = msg
		return out
	}
	list, ok := obj["data"].([]any)
	if !ok || len(list) == 0 {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = "Provider returned no images"
		return out
	}
	images := make([]ContentBlock, 0, len(list))
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok || item == nil {
			continue
		}
		b64, _ := item["b64_json"].(string)
		if b64 == "" {
			continue
		}
		if mimeType, payload, isDataURL := parseDataImageURL(b64); isDataURL {
			images = append(images, ImageContent{MimeType: mimeType, Data: payload})
			continue
		}
		// OpenRouter omits media_type when it cannot determine the format; guessing one would mislabel the image.
		mediaType, _ := item["media_type"].(string)
		mediaType = strings.TrimSpace(mediaType)
		if mediaType == "" {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = "Provider returned an image without a media type"
			out.Output = []ContentBlock{}
			return out
		}
		images = append(images, ImageContent{MimeType: mediaType, Data: b64})
	}
	if len(images) == 0 {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = "Provider returned no inline image data"
		return out
	}
	out.Output = images
	return out
}

func decodeOpenRouterJSONValue(raw []byte) (any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		var empty struct{}
		return nil, json.Unmarshal(raw, &empty)
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		out := make(map[string]any, len(obj))
		for k, v := range obj {
			val, err := decodeOpenRouterJSONValue(v)
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		return out, nil
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, err
		}
		out := make([]any, len(arr))
		for i, v := range arr {
			val, err := decodeOpenRouterJSONValue(v)
			if err != nil {
				return nil, err
			}
			out[i] = val
		}
		return out, nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return s, nil
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		return b, nil
	case 'n':
		if trimmed != "null" {
			var empty struct{}
			return nil, json.Unmarshal(raw, &empty)
		}
		return nil, nil
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		return f, nil
	}
}
