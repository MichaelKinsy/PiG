export const openrouterChatImagesApi = () => ({
    generateImages: async (model, context, options) => (await import("./openrouter-chat-images.js")).generateImages(model, context, options),
});
//# sourceMappingURL=openrouter-chat-images.lazy.js.map