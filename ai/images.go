package ai

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/MichaelKinsy/PiG/telemetry"
)

const (
	APIImagesOpenRouterChat ImageAPI = "openrouter-chat-images"
	APIImagesOpenRouter     ImageAPI = "openrouter-images"
	APIImagesPiImage        ImageAPI = "pi-image"
)

const ProviderImagesOpenRouter = "openrouter"

// ImagesContext is the input to an image-generation request.
type ImagesContext struct {
	Input []ImagesInputContent
}

// ImagesStopReason mirrors upstream ImagesStopReason.
type ImagesStopReason string

const (
	ImagesStopReasonStop    ImagesStopReason = "stop"
	ImagesStopReasonError   ImagesStopReason = "error"
	ImagesStopReasonAborted ImagesStopReason = "aborted"
)

// AssistantImages is the final result of an image-generation request.
type AssistantImages struct {
	API          ImageAPI
	Provider     string
	Model        string
	Output       []ImagesOutputContent
	ResponseID   string
	Usage        *Usage
	StopReason   ImagesStopReason
	ErrorMessage string
	Timestamp    int64
}

// ImagesOptions configures image-generation provider requests.
type ImagesOptions struct {
	// Telemetry is the explicit parent span for telemetry produced by this logical request; nil is Pi's omitted option, which uses the no-op span.
	Telemetry telemetry.TelemetrySpan
	// Fetch replaces HTTP execution without changing the caller's request context or redirect policy.
	Fetch  *http.Client
	APIKey string
	// APIKeySet distinguishes an explicit empty key from an omitted override.
	APIKeySet bool
	Headers   ProviderHeaders
	// Identity is how the request identifies the calling app: `User-Agent` and provider attribution headers.
	Identity *ClientIdentity
	Env      map[string]string
	// AspectRatio is the desired aspect ratio, e.g. "1:1", "16:9", "4:3", "9:16". Sent to the provider unchanged.
	AspectRatio string
	// Size is the desired resolution, e.g. "1K", "2K", "4K". Sent to the provider unchanged.
	Size string
	// SessionID is an optional session identifier for gateway correlation/analytics (pi-image.ts PiImageOptions.sessionId).
	SessionID *string
	Metadata  map[string]any
	TimeoutMs int
	// MaxRetries is the retry budget after a retryable failure. Nil uses retry.provider.maxRetries; an explicit zero disables retries.
	MaxRetries *int
	// MaxRetryDelayMs caps a server-requested retry delay. Nil means 60000; 0 disables the cap.
	MaxRetryDelayMs *int
	OnPayload       func(payload any, model ImageModel) (any, bool, error)
	OnResponse      func(response ProviderResponse, model ImageModel) error
}

// ProviderImagesOptions is the image API options shape.
type ProviderImagesOptions = ImagesOptions

// ImagesFunction is an image-generation provider function.
type ImagesFunction func(context.Context, ImageModel, ImagesContext, ProviderImagesOptions) AssistantImages

// ImagesAPIProvider registers a provider implementation for an ImageAPI.
type ImagesAPIProvider struct {
	API            ImageAPI
	GenerateImages ImagesFunction
}

// registeredImagesAPIProvider is one registry entry: the provider and the optional source that registered it
// (images-api-registry.ts RegisteredImagesApiProvider).
type registeredImagesAPIProvider struct {
	provider ImagesAPIProvider
	sourceID string
}

var (
	imagesAPIProviderMu       sync.RWMutex
	imagesAPIProviderRegistry = map[ImageAPI]registeredImagesAPIProvider{}
)

// RegisterImagesAPIProvider registers or replaces an image API provider. The optional sourceID names the registering
// source and is stored on the entry (registerImagesApiProvider(provider, sourceId?)); Pi keeps it without reading it.
func RegisterImagesAPIProvider(provider ImagesAPIProvider, sourceID ...string) {
	imagesAPIProviderMu.Lock()
	defer imagesAPIProviderMu.Unlock()
	// wrapGenerateImages (images-api-registry.ts): a model of another api throws before the provider runs.
	generate := provider.GenerateImages
	provider.GenerateImages = func(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) AssistantImages {
		if model.API != provider.API {
			panic(&mismatchedImagesAPIError{model: model.API, expected: provider.API})
		}
		return generate(ctx, model, imagesCtx, options)
	}
	entry := registeredImagesAPIProvider{provider: provider}
	if len(sourceID) > 0 {
		entry.sourceID = sourceID[0]
	}
	imagesAPIProviderRegistry[provider.API] = entry
}

// GetImagesAPIProvider returns the registered provider for api.
func GetImagesAPIProvider(api ImageAPI) (ImagesAPIProvider, bool) {
	imagesAPIProviderMu.RLock()
	defer imagesAPIProviderMu.RUnlock()
	entry, ok := imagesAPIProviderRegistry[api]
	return entry.provider, ok
}

// GenerateImages dispatches an image-generation request to the model's API
// provider. It mirrors upstream generateImages(), returning an error only when
// no provider is registered for the model API.
func GenerateImages(ctx context.Context, model ImageModel, imagesCtx ImagesContext, options ProviderImagesOptions) (AssistantImages, error) {
	provider, ok := GetImagesAPIProvider(model.API)
	if !ok {
		return AssistantImages{}, fmt.Errorf("No API provider registered for api: %s", model.API)
	}
	return provider.GenerateImages(ctx, model, imagesCtx, options), nil
}

// mismatchedImagesAPIError is what the images registry throws for a model of another api (images-api-registry.ts wrapGenerateImages).
type mismatchedImagesAPIError struct{ model, expected ImageAPI }

func (e *mismatchedImagesAPIError) Error() string {
	return fmt.Sprintf("Mismatched api: %s expected %s", e.model, e.expected)
}

// catchImagesMismatch runs call and returns the registry's throw as an error, as the catch of Models.generateImages (models.ts:1034) does. Any other panic is not Pi's throw and continues.
func catchImagesMismatch(call func() (AssistantImages, error)) (result AssistantImages, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			mismatch, ok := recovered.(*mismatchedImagesAPIError)
			if !ok {
				panic(recovered)
			}
			result, err = AssistantImages{}, mismatch
		}
	}()
	return call()
}

func init() {
	RegisterBuiltInImagesAPIProviders()
}
