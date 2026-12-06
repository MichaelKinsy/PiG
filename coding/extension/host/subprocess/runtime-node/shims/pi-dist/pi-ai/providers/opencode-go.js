import { anthropicMessagesApi } from "../api/anthropic-messages.lazy.js";
import { googleGenerativeAIApi } from "../api/google-generative-ai.lazy.js";
import { openAICompletionsApi } from "../api/openai-completions.lazy.js";
import { openAIResponsesApi } from "../api/openai-responses.lazy.js";
import { typesafeSystemOneApi } from "../api/typesafe-system-one.lazy.js";
import { envApiKeyAuth } from "../auth/helpers.js";
import { createProvider } from "../models.js";
import { OPENCODE_GO_CLASSIFIER_MODELS, OPENCODE_GO_MODELS } from "./opencode-go.models.js";
import { withOpenCodeSessionHeader } from "./opencode-headers.js";
export function opencodeGoProvider() {
    return createProvider({
        id: "opencode-go",
        name: "OpenCode Go",
        auth: { apiKey: envApiKeyAuth("OpenCode API key", ["OPENCODE_API_KEY"]) },
        models: [...Object.values(OPENCODE_GO_MODELS), ...Object.values(OPENCODE_GO_CLASSIFIER_MODELS)],
        api: {
            "anthropic-messages": withOpenCodeSessionHeader(anthropicMessagesApi()),
            "google-generative-ai": withOpenCodeSessionHeader(googleGenerativeAIApi()),
            "openai-completions": withOpenCodeSessionHeader(openAICompletionsApi()),
            "openai-responses": withOpenCodeSessionHeader(openAIResponsesApi()),
        },
        // OpenCode Go serves TypeSafe's System One protocol at /inference/go/systemone/v1/systemone.
        classifiers: { "typesafe-system-one": typesafeSystemOneApi() },
    });
}
//# sourceMappingURL=opencode-go.js.map