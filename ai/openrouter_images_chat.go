package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/MichaelKinsy/PiG/internal/jsonparse"
)

// The chat completions body of an OpenRouter image generation is read untyped (openrouter-images.ts generateImages): a member of another type is
// skipped or fails with the TypeError V8 throws for the expression that reads it. These functions walk the parsed JSON in Pi's order, so the id, the usage
// and the text read before a failing member stay on the result.

// parseOpenRouterImagesBody is the SDK's response.json() followed by the reads of generateImages: an empty body is undefined, which fails at the first read.
func parseOpenRouterImagesBody(data []byte) (any, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, jsTypeError("undefined", "id")
	}
	if syntax := jsonparse.Validate(data); syntax != nil {
		return nil, syntax
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// jsTypeError is the TypeError V8 throws for a property read on an undefined or null value.
func jsTypeError(word, property string) error {
	return fmt.Errorf("Cannot read properties of %s (reading '%s')", word, property)
}

// jsMember is `value[key]` for a parsed JSON value that is not undefined or null; a primitive has no such member.
func jsMember(value any, key string) (any, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	member, ok := object[key]
	return member, ok
}

func formatOpenRouterChoiceError(value any) string {
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return ""
	}
	if msg, ok := obj["message"].(string); ok && strings.TrimSpace(msg) != "" {
		return strings.TrimSpace(msg)
	}
	if code, ok := obj["code"]; ok && code != nil {
		codeStr := strings.TrimSpace(fmt.Sprint(code))
		if codeStr != "" {
			return fmt.Sprintf("Provider error (%s)", codeStr)
		}
	}
	return ""
}

// readOpenRouterImagesChat applies parseChatResponse (Pi 7c6aa9112e) to a parsed JSON body.
func readOpenRouterImagesChat(response any, model ImageModel, out *AssistantImages) error {
	if _, ok := response.(map[string]any); !ok {
		return errors.New("Provider returned an unexpected response")
	}
	if id, ok := jsMember(response, "id"); ok {
		if text, isString := id.(string); isString && text != "" {
			out.ResponseID = text
		}
	}
	if usage, ok := jsMember(response, "usage"); ok {
		if _, isObj := usage.(map[string]any); isObj {
			parsed, err := parseOpenRouterImagesUsageValue(usage, model)
			if err != nil {
				return err
			}
			out.Usage = parsed
		}
	}
	choices, _ := jsMember(response, "choices")
	var choice map[string]any
	if list, ok := choices.([]any); ok && len(list) > 0 {
		choice, _ = list[0].(map[string]any)
	}
	respErrVal, _ := jsMember(response, "error")
	if choice == nil {
		out.StopReason = ImagesStopReasonError
		if msg := formatOpenRouterChoiceError(respErrVal); msg != "" {
			out.ErrorMessage = msg
		} else {
			out.ErrorMessage = "Provider returned no choices"
		}
		return nil
	}
	choiceErrVal, _ := jsMember(choice, "error")
	if msg := formatOpenRouterChoiceError(choiceErrVal); msg != "" {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = msg
		return nil
	}
	if msg := formatOpenRouterChoiceError(respErrVal); msg != "" {
		out.StopReason = ImagesStopReasonError
		out.ErrorMessage = msg
		return nil
	}
	if frVal, ok := jsMember(choice, "finish_reason"); ok {
		if fr, ok := frVal.(string); ok && fr != "" && fr != "stop" && fr != "end" {
			out.StopReason = ImagesStopReasonError
			nativeReason := ""
			if nrVal, ok := jsMember(choice, "native_finish_reason"); ok {
				if nr, ok := nrVal.(string); ok && strings.TrimSpace(nr) != "" {
					nativeReason = strings.TrimSpace(nr)
				}
			}
			if nativeReason != "" && nativeReason != fr {
				out.ErrorMessage = fmt.Sprintf("Provider finish_reason: %s (native_finish_reason: %s)", fr, nativeReason)
			} else {
				out.ErrorMessage = fmt.Sprintf("Provider finish_reason: %s", fr)
			}
			return nil
		}
	}
	messageVal, _ := jsMember(choice, "message")
	message, _ := messageVal.(map[string]any)
	if message == nil {
		return nil
	}
	if content, ok := message["content"].(string); ok && content != "" {
		out.Output = append(out.Output, TextContent{Text: content})
	}
	list, isList := message["images"].([]any)
	if !isList {
		return nil
	}
	for _, item := range list {
		imgObj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var imageURL string
		switch v := imgObj["image_url"].(type) {
		case string:
			imageURL = v
		case map[string]any:
			imageURL, _ = v["url"].(string)
		}
		if imageURL == "" {
			continue
		}
		mediaType, data, ok := parseDataImageURL(imageURL)
		if !ok {
			continue
		}
		out.Output = append(out.Output, ImageContent{MimeType: mediaType, Data: data})
	}
	return nil
}

func mustMarshalJSON(value any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

// parseOpenRouterImagesUsageValue is parseUsage over an untyped usage: absent and null counts are 0, and a usage or details value that is not an object has no counts. A count that is not a whole number is not modeled, as the Go usage holds integers.
func parseOpenRouterImagesUsageValue(value any, model ImageModel, allowDirectCostWithoutByok ...bool) (*Usage, error) {
	count := func(holder any, key string) (int, error) {
		member, ok := jsMember(holder, key)
		if !ok || member == nil {
			return 0, nil
		}
		number, isNumber := member.(float64)
		if !isNumber || number != math.Trunc(number) || math.Abs(number) > 1<<53 {
			return 0, fmt.Errorf("json: cannot unmarshal %s into Go struct field openRouterImagesUsage.%s of type int", jsKind(member), key)
		}
		return int(number), nil
	}
	var raw openRouterImagesUsage
	var err error
	if raw.PromptTokens, err = count(value, "prompt_tokens"); err != nil {
		return nil, err
	}
	if raw.CompletionTokens, err = count(value, "completion_tokens"); err != nil {
		return nil, err
	}
	if raw.TotalTokens, err = count(value, "total_tokens"); err != nil {
		return nil, err
	}
	if details, ok := jsMember(value, "prompt_tokens_details"); ok && details != nil {
		raw.PromptTokensDetails = &struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		}{}
		if raw.PromptTokensDetails.CachedTokens, err = count(details, "cached_tokens"); err != nil {
			return nil, err
		}
		if raw.PromptTokensDetails.CacheWriteTokens, err = count(details, "cache_write_tokens"); err != nil {
			return nil, err
		}
	}
	if details, ok := jsMember(value, "completion_tokens_details"); ok && details != nil {
		raw.CompletionTokensDetails = &struct {
			ReasoningTokens int  `json:"reasoning_tokens"`
			ImageTokens     *int `json:"image_tokens"`
		}{}
		if raw.CompletionTokensDetails.ReasoningTokens, err = count(details, "reasoning_tokens"); err != nil {
			return nil, err
		}
		if imgVal, present := jsMember(details, "image_tokens"); present && imgVal != nil {
			if _, isNum := imgVal.(float64); isNum {
				n, err := count(details, "image_tokens")
				if err != nil {
					return nil, err
				}
				raw.CompletionTokensDetails.ImageTokens = &n
			}
		}
	}
	if cVal, ok := jsMember(value, "cost"); ok {
		raw.Accounting.Cost = mustMarshalJSON(cVal)
	}
	if byokVal, ok := jsMember(value, "is_byok"); ok {
		raw.Accounting.IsBYOK = mustMarshalJSON(byokVal)
	}
	if cdVal, ok := jsMember(value, "cost_details"); ok {
		raw.Accounting.CostDetails = mustMarshalJSON(cdVal)
	}
	return parseOpenRouterImagesUsage(raw, model, allowDirectCostWithoutByok...), nil
}

func jsKind(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	default:
		return "object"
	}
}
