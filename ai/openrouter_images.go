package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Ports packages/ai/src/providers/images/register-builtins.ts (registerBuiltInImagesApiProviders and generateImagesOpenRouter; the lazy
// import and its load-error AssistantImages are JavaScript module loading, which Go links at build time).
// Ports packages/ai/src/api/openrouter-images.ts (generateImages, createClient, buildParams and parseUsage).

// RegisterBuiltInImagesAPIProviders registers upstream's built-in image API providers
// (openrouter-chat-images for POST /chat/completions and openrouter-images for POST /images; Pi 9a81563766, c80b089fb2).
func RegisterBuiltInImagesAPIProviders() {
	RegisterImagesAPIProvider(ImagesAPIProvider{
		API:            APIImagesOpenRouterChat,
		GenerateImages: GenerateChatImagesOpenRouter,
	})
	RegisterImagesAPIProvider(ImagesAPIProvider{
		API:            APIImagesOpenRouter,
		GenerateImages: GenerateImagesOpenRouter,
	})
}

// OpenRouterChatImagesAPI is the OpenRouter chat-completions image implementation a provider lists under APIImagesOpenRouterChat (api/openrouter-chat-images.lazy.ts openrouterChatImagesApi).
func OpenRouterChatImagesAPI() *ProviderImages {
	return &ProviderImages{GenerateImages: func(ctx context.Context, model *ImageModel, request ImagesContext, options ImagesOptions) (AssistantImages, error) {
		return GenerateChatImagesOpenRouter(ctx, *model, request, options), nil
	}}
}

// OpenRouterImagesAPI is the OpenRouter image implementation a provider lists under APIImagesOpenRouter (api/openrouter-images.lazy.ts openrouterImagesApi).
func OpenRouterImagesAPI() *ProviderImages {
	return &ProviderImages{GenerateImages: func(ctx context.Context, model *ImageModel, request ImagesContext, options ImagesOptions) (AssistantImages, error) {
		return GenerateImagesOpenRouter(ctx, *model, request, options), nil
	}}
}

// GenerateChatImagesOpenRouter implements upstream api/openrouter-chat-images.ts generateImages (POST /chat/completions).
func GenerateChatImagesOpenRouter(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) AssistantImages {
	return dispatchOpenRouterImages(ctx, model, imagesCtx, options, false)
}

// GenerateImagesOpenRouterEndpoint implements upstream api/openrouter-images.ts generateImages (POST /images).
func GenerateImagesOpenRouterEndpoint(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) AssistantImages {
	return dispatchOpenRouterImages(ctx, model, imagesCtx, options, true)
}

// GenerateImagesOpenRouter implements upstream OpenRouter image generation.
// While the pinned catalog still ships pre-1.7.1 openrouter-images entries, chat-completions remains the default unless
// explicitly invoked via GenerateImagesOpenRouterEndpoint or a model's chat/completions call triggers the /images fallback (D128).
// When model.API == APIImagesOpenRouterChat it always uses /chat/completions.
func GenerateImagesOpenRouter(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) AssistantImages {
	return dispatchOpenRouterImages(ctx, model, imagesCtx, options, false)
}

func dispatchOpenRouterImages(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions, dedicated bool) AssistantImages {
	out := AssistantImages{
		API:        model.API,
		Provider:   model.Provider,
		Model:      model.ID,
		Output:     []ContentBlock{},
		StopReason: ImagesStopReasonStop,
		Timestamp:  time.Now().UnixMilli(), //portlint:allow clock upstream Date.now() timestamp on AssistantImages
	}

	// Upstream openrouter.ts requires the apiKey via options only (no env
	// fallback). Matching that keeps the error path identical to upstream.
	apiKey := options.APIKey
	if apiKey == "" {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = fmt.Sprintf("No API key for provider: %s", model.Provider)
		return out
	}

	return generateOpenRouterImages(ctx, model, imagesCtx, options, out, apiKey, dedicated)
}

// generateOpenRouterImages sends one request: to chat/completions, or with dedicated to the Images API (/images) that OpenRouter requires for
// some image generation models.
func generateOpenRouterImages(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions, out AssistantImages, apiKey string, dedicated bool) AssistantImages {
	var payload any
	endpoint := "/chat/completions"
	if dedicated {
		var err error
		payload, err = buildOpenRouterImagesAPIPayload(model, imagesCtx, options)
		if err != nil {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = err.Error()
			return out
		}
		endpoint = "/images"
	} else {
		payload = buildOpenRouterImagesPayload(model, imagesCtx, options)
	}
	if options.OnPayload != nil {
		next, replace, err := options.OnPayload(payload, model)
		if err != nil {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = err.Error()
			return out
		}
		if replace {
			payload = next
		}
	}

	body, err := marshalRequestBody(payload)
	if err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
		return out
	}

	requestCtx := ctx
	// Image generation is billed per completed image, so default to no automatic retries (Pi 47396cfb21).
	httpClient := streamingHTTPClientNoRetry()
	if options.MaxRetries != nil && *options.MaxRetries > 0 {
		httpClient = streamingHTTPClient()
		requestCtx = WithProviderMaxRetries(requestCtx, *options.MaxRetries)
	}
	if options.MaxRetryDelayMs != nil {
		requestCtx = WithProviderRequestRetry(requestCtx, ProviderMaxRetries(requestCtx), options.MaxRetryDelayMs)
	}
	if options.TimeoutMs > 0 {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(requestCtx, time.Duration(options.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	requestURL, err := openaiBuildURL(model.BaseURL, endpoint)
	if err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
		return out
	}
	req, err := newSDKFetchRequest(requestCtx, http.MethodPost, requestURL, bytes.NewReader(body), options.Fetch != nil)
	if err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
		return out
	}
	req.Header = openRouterImagesHeaders(apiKey, ClientIdentityTarget{Provider: model.Provider, BaseURL: model.BaseURL}, options.Identity, model.Headers, options.Headers)

	if options.OnResponse != nil {
		req = req.WithContext(withRetryErrorResponse(req.Context(), func(r *http.Response) error {
			return options.OnResponse(ProviderResponse{Status: r.StatusCode, Headers: headersToRecord(r.Header)}, model)
		}))
	}
	resp, err := providerHTTPClient(httpClient, options.Fetch).Do(req)
	if err != nil {
		if cbErr, ok := errors.AsType[*retryCallbackError](err); ok {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = cbErr.err.Error()
			return out
		}
		out.StopReason = imagesStopReasonForContext(ctx)
		if sdkErr := openAISDKTransportError(ctx, err); sdkErr != nil {
			out.ErrorMessage = sdkErr.Error()
			return out
		}
		// net/http decorates rejected requests with method and URL; the provider error message is the underlying rejection.
		if requestError, ok := errors.AsType[*url.Error](err); ok {
			err = requestError.Err
		}
		out.ErrorMessage = err.Error()
		return out
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		out.StopReason = imagesStopReasonForContext(ctx)
		out.ErrorMessage = err.Error()
		return out
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if options.OnResponse != nil {
			if obsErr := options.OnResponse(ProviderResponse{Status: resp.StatusCode, Headers: headersToRecord(resp.Header)}, model); obsErr != nil {
				out.StopReason = ImagesStopReasonError
				out.ErrorMessage = obsErr.Error()
				return out
			}
		}
		// pig divergence (D128): Pi stops at the chat/completions 404 for an image generation model that OpenRouter serves only through /images (pi-mono #10652).
		if !dedicated && isOpenRouterImagesAPIOnlyError(resp.StatusCode, data) {
			return generateOpenRouterImages(ctx, model, imagesCtx, options, out, apiKey, true)
		}
		out.StopReason = ImagesStopReasonError
		trimmedErr := strings.TrimSpace(string(data))
		if trimmedErr == "" {
			out.ErrorMessage = fmt.Sprintf("OpenRouter Images returned %d", resp.StatusCode)
		} else {
			out.ErrorMessage = fmt.Sprintf("%d: %s", resp.StatusCode, trimmedErr)
		}
		return out
	}
	if dedicated {
		return finishOpenRouterImagesAPIResponse(model, options, resp, data, out)
	}

	response, err := parseOpenRouterImagesBody(data)
	if err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
		return out
	}
	// The SDK's withResponse() resolves only after a 2xx body parses, so Pi awaits onResponse after both checks (openrouter-images.ts generateImages).
	if options.OnResponse != nil {
		if err := options.OnResponse(ProviderResponse{Status: resp.StatusCode, Headers: headersToRecord(resp.Header)}, model); err != nil {
			out.StopReason = ImagesStopReasonError
			out.ErrorMessage = err.Error()
			return out
		}
	}
	if err := readOpenRouterImagesChat(response, model, &out); err != nil {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = err.Error()
	}
	return out
}

func imagesStopReasonForContext(ctx context.Context) ImagesStopReason {
	if ctx.Err() != nil {
		return ImagesStopReasonAborted
	}
	return ImagesStopReasonError
}

func openRouterImagesHeaders(apiKey string, target ClientIdentityTarget, identity *ClientIdentity, modelHeaders map[string]string, optionsHeaders ProviderHeaders) http.Header {
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+apiKey)
	headers.Set("Content-Type", "application/json")
	// providerHeadersToRecord(getIdentityHeaders(model, identity), model.headers, optionsHeaders): a null request header removes an identity or model header.
	for key, value := range providerHeadersToRecord(identityProviderHeaders(target, identity), ProviderHeadersFromStrings(modelHeaders), optionsHeaders) {
		headers.Set(key, value)
	}
	return headers
}

func buildOpenRouterImagesPayload(model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) map[string]any {
	content := make([]map[string]any, 0, len(imagesCtx.Input))
	for _, item := range imagesCtx.Input {
		switch v := item.(type) {
		case TextContent:
			content = append(content, map[string]any{"type": "text", "text": sanitizeSurrogates(v.Text)})
		case ImageContent:
			mediaType := v.MimeType
			if mediaType == "" {
				mediaType = "application/octet-stream"
			}
			url := "data:" + mediaType + ";base64," + v.Data
			content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		}
	}
	modalities := []string{"image"}
	if slicesContainsString(model.Output, "text") {
		modalities = []string{"image", "text"}
	}
	payload := map[string]any{
		"model":      model.ID,
		"messages":   []map[string]any{{"role": "user", "content": content}},
		"stream":     false,
		"modalities": modalities,
	}
	imageConfig := map[string]any{}
	if options.AspectRatio != "" {
		imageConfig["aspect_ratio"] = options.AspectRatio
	}
	if options.Size != "" {
		imageConfig["image_size"] = options.Size
	}
	if len(imageConfig) > 0 {
		payload["image_config"] = imageConfig
	}
	return payload
}

func slicesContainsString(values []string, target string) bool {
	return slices.Contains(values, target)
}

// parseDataImageURL is imageUrl.match(/^data:([^;]+);base64,(.+)$/) (openrouter-images.ts:101): a non-empty media type without ';' directly
// followed by ";base64,", then a non-empty payload without a line terminator. The payload is not decoded or validated.
func parseDataImageURL(raw string) (mediaType, data string, ok bool) {
	rest, found := strings.CutPrefix(raw, "data:")
	if !found {
		return "", "", false
	}
	mediaType, rest, found = strings.Cut(rest, ";")
	if !found || mediaType == "" {
		return "", "", false
	}
	data, found = strings.CutPrefix(rest, "base64,")
	if !found || data == "" || strings.ContainsAny(data, "\n\r\u2028\u2029") {
		return "", "", false
	}
	return mediaType, data, true
}

type openRouterImagesUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int  `json:"reasoning_tokens"`
		ImageTokens     *int `json:"image_tokens"`
	} `json:"completion_tokens_details"`
	Accounting openRouterUsageAccounting
}

// parseOpenRouterImagesUsage mirrors upstream openrouter-images.ts parseUsage,
// which prices each bucket at the image model's flat rates.
func parseOpenRouterImagesUsage(raw openRouterImagesUsage, model ImageModel, allowDirectCostWithoutByok ...bool) *Usage {
	promptTokens := max(0, raw.PromptTokens)
	reportedCachedTokens := 0
	cacheWriteTokens := 0
	if raw.PromptTokensDetails != nil {
		reportedCachedTokens = max(0, raw.PromptTokensDetails.CachedTokens)
		cacheWriteTokens = max(0, raw.PromptTokensDetails.CacheWriteTokens)
	}
	cacheReadTokens := reportedCachedTokens
	if cacheWriteTokens > 0 {
		cacheReadTokens = max(0, reportedCachedTokens-cacheWriteTokens)
	}
	input := max(0, promptTokens-cacheReadTokens-cacheWriteTokens)
	output := max(0, raw.CompletionTokens)
	reasoningTokens := 0
	var imageOutputTokens *int
	if raw.CompletionTokensDetails != nil {
		reasoningTokens = max(0, raw.CompletionTokensDetails.ReasoningTokens)
		if raw.CompletionTokensDetails.ImageTokens != nil && *raw.CompletionTokensDetails.ImageTokens >= 0 {
			v := *raw.CompletionTokensDetails.ImageTokens
			imageOutputTokens = &v
		}
	}
	computedTotal := input + output + cacheReadTokens + cacheWriteTokens
	totalTokens := max(computedTotal, max(0, raw.TotalTokens))
	usage := &Usage{
		Input:       input,
		Output:      output,
		CacheRead:   cacheReadTokens,
		CacheWrite:  cacheWriteTokens,
		Reasoning:   &reasoningTokens,
		ImageOutput: imageOutputTokens,
		TotalTokens: totalTokens,
	}
	CalculateCost(&model, usage)
	byokTrimmed := string(bytes.TrimSpace(raw.Accounting.IsBYOK))
	if byokTrimmed == "true" || byokTrimmed == "false" {
		applyOpenRouterReportedCost(usage, raw.Accounting)
	} else if len(allowDirectCostWithoutByok) > 0 && allowDirectCostWithoutByok[0] {
		if directCost, ok := validOpenRouterCost(raw.Accounting.Cost); ok {
			// POST /api/v1/images may report usage.cost directly without is_byok (Pi 7c6aa9112e).
			usage.Cost.Total = directCost
			usage.Cost.TotalFromProvider = new(true)
		}
	}
	return usage
}
