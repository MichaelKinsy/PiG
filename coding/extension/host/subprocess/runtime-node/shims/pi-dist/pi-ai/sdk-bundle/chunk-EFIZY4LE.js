import {
  isRecord,
  postJsonRequest
} from "./chunk-6EC5J4U5.js";
import {
  readOpenRouterNativeFinishReason,
  sanitizeSurrogates
} from "./chunk-BHMRA7QF.js";
import {
  applyOpenRouterReportedCost
} from "./chunk-EENKJTF4.js";
import {
  formatProviderError,
  normalizeProviderError
} from "./chunk-LJA5EWUA.js";
import "./chunk-UVW3US7A.js";
import {
  calculateCost
} from "./chunk-M6LQW4CC.js";
import "./chunk-3FI7MYRB.js";
import {
  __name
} from "./chunk-SHUYVCID.js";

// pi-dist/pi-ai/api/openrouter-images-shared.js
function failImageResult(output, message) {
  output.stopReason = "error";
  output.errorMessage = message;
  return output;
}
__name(failImageResult, "failImageResult");
function finiteNonNegative(value) {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : 0;
}
__name(finiteNonNegative, "finiteNonNegative");
function parseOpenRouterError(value) {
  if (!isRecord(value))
    return void 0;
  if (typeof value.message === "string" && value.message.trim().length > 0) {
    return value.message.trim();
  }
  if ((typeof value.code === "string" || typeof value.code === "number") && String(value.code).trim().length > 0) {
    return `Provider error (${String(value.code).trim()})`;
  }
  return void 0;
}
__name(parseOpenRouterError, "parseOpenRouterError");
function parseDataUrl(value) {
  const matches = value.match(/^data:([^;]+);base64,(.+)$/);
  if (!matches)
    return void 0;
  return { type: "image", mimeType: matches[1], data: matches[2] };
}
__name(parseDataUrl, "parseDataUrl");
function parseOpenRouterImageUsage(value, model, options) {
  if (!isRecord(value))
    return void 0;
  const promptTokens = finiteNonNegative(value.prompt_tokens);
  const promptDetails = isRecord(value.prompt_tokens_details) ? value.prompt_tokens_details : void 0;
  const reportedCachedTokens = finiteNonNegative(promptDetails?.cached_tokens);
  const cacheWriteTokens = finiteNonNegative(promptDetails?.cache_write_tokens);
  const cacheReadTokens = cacheWriteTokens > 0 ? Math.max(0, reportedCachedTokens - cacheWriteTokens) : reportedCachedTokens;
  const input = Math.max(0, promptTokens - cacheReadTokens - cacheWriteTokens);
  const output = finiteNonNegative(value.completion_tokens);
  const completionDetails = isRecord(value.completion_tokens_details) ? value.completion_tokens_details : void 0;
  const reportedImageTokens = completionDetails?.image_tokens;
  const usage = {
    input,
    output,
    cacheRead: cacheReadTokens,
    cacheWrite: cacheWriteTokens,
    // completion_tokens already includes reasoning_tokens.
    reasoning: finiteNonNegative(completionDetails?.reasoning_tokens),
    // Undefined, not 0, when OpenRouter omits the split: 0 would claim no image tokens.
    ...typeof reportedImageTokens === "number" && Number.isFinite(reportedImageTokens) && reportedImageTokens >= 0 ? { imageOutput: reportedImageTokens } : {},
    totalTokens: Math.max(input + output + cacheReadTokens + cacheWriteTokens, finiteNonNegative(value.total_tokens)),
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 }
  };
  calculateCost(model, usage);
  if (typeof value.is_byok === "boolean") {
    applyOpenRouterReportedCost(usage, value);
  } else if (options?.allowDirectCostWithoutByok && typeof value.cost === "number" && Number.isFinite(value.cost) && value.cost >= 0) {
    usage.cost.total = value.cost;
    usage.cost.totalFromProvider = true;
  }
  return usage;
}
__name(parseOpenRouterImageUsage, "parseOpenRouterImageUsage");

// pi-dist/pi-ai/api/openrouter-chat-images.js
var generateImages = /* @__PURE__ */ __name(async (model, context, options) => {
  const output = {
    api: model.api,
    provider: model.provider,
    model: model.id,
    output: [],
    stopReason: "stop",
    timestamp: Date.now()
  };
  try {
    const url = new URL("chat/completions", `${model.baseUrl.replace(/\/+$/u, "")}/`);
    const params = buildChatParams(model, context, options);
    const body = await postJsonRequest("OpenRouter Images", url, model, params, {
      ...options,
      maxRetries: options?.maxRetries ?? 0
    });
    return parseChatResponse(body, model, output);
  } catch (error) {
    output.stopReason = options?.signal?.aborted ? "aborted" : "error";
    output.errorMessage = formatProviderError(normalizeProviderError(error));
    return output;
  }
}, "generateImages");
function buildChatParams(model, context, options) {
  const content = context.input.map((item) => item.type === "text" ? { type: "text", text: sanitizeSurrogates(item.text) } : { type: "image_url", image_url: { url: `data:${item.mimeType};base64,${item.data}` } });
  const imageConfig = {
    ...options?.aspectRatio ? { aspect_ratio: options.aspectRatio } : {},
    ...options?.size ? { image_size: options.size } : {}
  };
  return {
    model: model.id,
    messages: [{ role: "user", content }],
    stream: false,
    modalities: model.output.includes("text") ? ["image", "text"] : ["image"],
    ...Object.keys(imageConfig).length > 0 ? { image_config: imageConfig } : {}
  };
}
__name(buildChatParams, "buildChatParams");
function parseChatResponse(body, model, output) {
  if (!isRecord(body))
    return failImageResult(output, "Provider returned an unexpected response");
  if (typeof body.id === "string" && body.id.length > 0) {
    output.responseId = body.id;
  }
  const usage = parseOpenRouterImageUsage(body.usage, model);
  if (usage)
    output.usage = usage;
  const choice = Array.isArray(body.choices) && isRecord(body.choices[0]) ? body.choices[0] : void 0;
  if (!choice) {
    return failImageResult(output, parseOpenRouterError(body.error) ?? "Provider returned no choices");
  }
  const choiceError = parseOpenRouterError(choice.error) ?? parseOpenRouterError(body.error);
  if (choiceError) {
    return failImageResult(output, choiceError);
  }
  const finishReason = typeof choice.finish_reason === "string" ? choice.finish_reason : void 0;
  if (finishReason && finishReason !== "stop" && finishReason !== "end") {
    const nativeReason = readOpenRouterNativeFinishReason(choice);
    return failImageResult(output, nativeReason && nativeReason !== finishReason ? `Provider finish_reason: ${finishReason} (native_finish_reason: ${nativeReason})` : `Provider finish_reason: ${finishReason}`);
  }
  const message = isRecord(choice.message) ? choice.message : void 0;
  if (typeof message?.content === "string" && message.content.length > 0) {
    output.output.push({ type: "text", text: message.content });
  }
  if (Array.isArray(message?.images)) {
    for (const image of message.images) {
      if (!isRecord(image))
        continue;
      const imageUrl = typeof image.image_url === "string" ? image.image_url : isRecord(image.image_url) && typeof image.image_url.url === "string" ? image.image_url.url : void 0;
      if (!imageUrl)
        continue;
      const parsed = parseDataUrl(imageUrl);
      if (parsed)
        output.output.push(parsed);
    }
  }
  return output;
}
__name(parseChatResponse, "parseChatResponse");
export {
  generateImages
};
