import { registerImagesApiProvider } from "../../images-api-registry.js";
let openRouterChatImagesProviderModulePromise;
let openRouterImagesProviderModulePromise;
function createLazyLoadErrorImages(model, error) {
    return {
        api: model.api,
        provider: model.provider,
        model: model.id,
        output: [],
        stopReason: "error",
        errorMessage: error instanceof Error ? error.message : String(error),
        timestamp: Date.now(),
    };
}
function loadOpenRouterChatImagesProviderModule() {
    openRouterChatImagesProviderModulePromise ||= import("../../api/openrouter-chat-images.js").then((module) => module);
    return openRouterChatImagesProviderModulePromise;
}
function loadOpenRouterImagesProviderModule() {
    openRouterImagesProviderModulePromise ||= import("../../api/openrouter-images.js").then((module) => module);
    return openRouterImagesProviderModulePromise;
}
export const generateChatImagesOpenRouter = async (model, context, options) => {
    try {
        const module = await loadOpenRouterChatImagesProviderModule();
        return await module.generateImages(model, context, options);
    }
    catch (error) {
        return createLazyLoadErrorImages(model, error);
    }
};
export const generateImagesOpenRouter = async (model, context, options) => {
    try {
        const module = await loadOpenRouterImagesProviderModule();
        return await module.generateImages(model, context, options);
    }
    catch (error) {
        return createLazyLoadErrorImages(model, error);
    }
};
export function registerBuiltInImagesApiProviders() {
    registerImagesApiProvider({
        api: "openrouter-chat-images",
        generateImages: generateChatImagesOpenRouter,
    });
    registerImagesApiProvider({
        api: "openrouter-images",
        generateImages: generateImagesOpenRouter,
    });
}
registerBuiltInImagesApiProviders();
//# sourceMappingURL=register-builtins.js.map