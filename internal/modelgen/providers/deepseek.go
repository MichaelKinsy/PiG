package providers

// Ports packages/ai/catalog/providers/deepseek.ts

import . "github.com/MichaelKinsy/PiG/internal/modelgen" //nolint:staticcheck // ST1001: provider files mirror packages/ai/catalog/providers; the dot import keeps the definition helpers (O, Spread, MergeCompat, ...) as unqualified as the TypeScript imports of ../define.ts

// models.dev's DeepSeek entries lag the API; pricing from https://api-docs.deepseek.com/quick_start/pricing. DeepSeek also offers
// time-based off-peak rates, which the cost schema cannot represent yet.
func deepseekModels() []ChatModel {
	return []ChatModel{
		O(
			"id", "deepseek-flash",
			"name", "DeepSeek V4.1 Flash",
			"api", "openai-completions",
			"baseUrl", "https://api.deepseek.com",
			"provider", "deepseek",
			"reasoning", true,
			"thinkingLevelMap", DeepSeekV4FlashThinkingLevelMap(),
			"input", Strings("text", "image"),
			"cost", O("input", 0.3, "output", 1.2, "cacheRead", 0.006, "cacheWrite", 0),
			"contextWindow", 1000000,
			"maxTokens", 384000,
			"compat", DeepSeekCompat(),
		),
		O(
			"id", "deepseek-v4-pro",
			"name", "DeepSeek V4 Pro",
			"api", "openai-completions",
			"baseUrl", "https://api.deepseek.com",
			"provider", "deepseek",
			"reasoning", true,
			"input", Strings("text"),
			"cost", O("input", 1.32, "output", 3.96, "cacheRead", 0.044, "cacheWrite", 0),
			"contextWindow", 1000000,
			"maxTokens", 384000,
			"compat", DeepSeekCompat(),
		),
	}
}

func deepseek() ProviderDefinition {
	return ProviderDefinition{
		ID:     "deepseek",
		Models: func(*ProviderContext) ([]ChatModel, error) { return deepseekModels(), nil },
		Compat: ApiCompatDefaults{"openai-completions": FixedCompat(O(
			"supportsStore", false,
			"maxTokensField", "max_tokens",
			"requiresReasoningContentOnAssistantMessages", true,
			"thinkingFormat", "deepseek",
			"supportsStrictMode", true,
		))},
		Finalize: func(model ChatModel, _ *ProviderContext) {
			// DeepSeek /models reports system_prompt_update "in-history" for Flash and "leading-only" for V4 Pro (Pi #12658).
			if model.Str("id") == "deepseek-flash" {
				MergeCompat(model, O("supportsMidConvoSystemMessages", true))
			}
		},
	}
}
