package ai

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/internal/lazyregexp"
)

// buildProviderErrorPattern is retry.ts buildProviderErrorPattern: new RegExp(patterns.join("|"), "i").
func buildProviderErrorPattern(patterns []string) *lazyregexp.Regexp {
	return lazyregexp.NewJSIgnoreCase(strings.Join(patterns, "|"))
}

var nonRetryableProviderLimitErrorPattern = buildProviderErrorPattern([]string{
	// OpenCode Go/free-tier limits returned as 429 JSON error types by
	// OpenCode's Zen API are subscription/account limits.
	"GoUsageLimitError",
	"FreeUsageLimitError",
	"Monthly usage limit reached",
	"available balance",
	// Generic quota/budget/billing exhaustion.
	"insufficient_quota",
	"out of budget",
	"quota exceeded",
	"billing",
	// Sign in with ChatGPT: the subscription's shared usage limit, which resets after hours rather than seconds (utils/retry.ts).
	"subscription_sharing_usage_limit_exceeded",
	// Sign in with ChatGPT on a ChatGPT Business plan: a usage limit set by the workspace admin. Only the admin can raise it (utils/retry.ts, Pi cedefc5326).
	"subscription_sharing_workplace_individual_usage_limit_exceeded",
	// Zhipu/Z.ai (open.bigmodel.cn) error code 1308: the plan's usage limit is reached, sent as HTTP 429. It resets after hours, not seconds (utils/retry.ts, #11537).
	// Upstream's `(?![0-9])` lookahead is `([^0-9]|$)` under RE2; \s is the JavaScript class (Go's is ASCII-only).
	`"code"` + jsSpaceClass + `*:` + jsSpaceClass + `*"?1308([^0-9]|$)`,
})

var retryableProviderErrorPattern = buildProviderErrorPattern([]string{
	// Generic provider load, HTTP status, and server-side transient failures.
	"overloaded",
	// #10543: a provider that answers server_busy or "servers are currently busy" is transient (utils/retry.ts).
	"server_busy",
	"servers are currently busy",
	"currently experiencing high demand",
	"model is at capacity",
	// A request that waited too long in the provider's queue, e.g. sference's "waited 73.4s in
	// queue, reaching this model's admission ceiling of 60s; retry after the hinted delay" (Pi a00a5048d).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"admission ceiling",
	"rate.?limit",
	"too many requests",
	// formatBedrockError uses this prefix for ThrottlingException (#12573, Pi 84975815b4).
	"^throttling error:",
	// OpenAI 429 `slow_down` (Codex) and Alibaba Qwen throttle wording (#12240, #2952).
	"rate increased too quickly",
	// Status codes must not be part of a longer word or number, e.g. a request id or byte count (#11057, Pi 6e491cfa).
	// 520, 524 and 525 are Cloudflare's: an unknown error, a timeout, and a failed TLS
	// handshake between Cloudflare and the provider's origin, usually while it restarts (Pi fb62c069b).
	// Pi spells it (?<![a-z0-9])(?:429|500|502|503|504|520|524|525)(?![a-z0-9]); RE2 has no lookaround, so the neighbours are matched, which a boolean test cannot tell apart.
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"(?:^|[^a-z0-9])(?:429|500|502|503|504|520|524|525)(?:[^a-z0-9]|$)",
	// Also matches "The service is temporarily unavailable" (#10965, utils/retry.ts).
	"service.?(?:is.?)?(?:temporarily.?)?unavailable",
	// Gateway wording such as "The provider is temporarily unavailable. Retry shortly." (#12227, Pi 25190b72c).
	// "temporarily" is required: a plain "provider unavailable" is often a lasting routing error.
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"provider.?(?:is.?)?temporarily.?unavailable",
	"server.?error",
	"internal.?error",
	// Wrapper/provider text for transient upstream failures: "Provider returned error" (#2264) and gateway wording such as
	// "The upstream provider returned an error" (#10842, utils/retry.ts).
	"provider.?returned.?(?:an.?)?error",
	// Anthropic's internal error, which it sends as HTTP 500 before streaming and as an event
	// without a status once the stream has started, e.g. {"type":"error","error":{"type":
	// "api_error","message":"Unable to complete this request right now. Please try again."}} (Pi a00a5048d).
	// Gateways that copy Anthropic's format use it for their own upstream failures as well.
	// \s is the JavaScript class (Go's is ASCII-only).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	`"type"` + jsSpaceClass + `*:` + jsSpaceClass + `*"api_error"`,
	"exceeded request buffer limit while retrying upstream",
	// Gateway failure relaying the upstream response stream, sent as an OpenAI Responses response.failed event without an error code (#10920, Pi 7efebff1).
	"unable to forward upstream",
	// Other gateway upstream failures relayed as response.failed error codes (#10920, Pi 698a2d23).
	"upstream.?request.?failed",
	"upstream_stream_read_error",
	"stream was interrupted",
	"http/?2 stream failed",
	// e.g. "upstream_error: upstream SSE stream failed" (#12605, Pi e67240c1fb).
	"upstream.?sse.?stream.?failed",
	// Network, proxy, and fetch transport failures.
	"network.?error",
	"connection.?error",
	"connection.?refused",
	"connection.?lost",
	// A gateway's mid-stream drop, e.g. "Connection closed."; also the agent proxy's "Connection closed by proxy server before the response completed" (#12064, Pi 9b88b94e2, comment updated in Pi a00a5048d).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"connection.?closed",
	"other side closed",
	"fetch failed",
	// node-fetch system errors, e.g. the Google ADC OAuth token refresh used by google-vertex; the reason is often empty (#10996, Pi 0fbdbd3f).
	"request to \\S+ failed, reason:",
	"getaddrinfo",
	// Bare Node socket error codes, e.g. "read ECONNRESET", "write EPIPE", or "connect ETIMEDOUT 1.2.3.4:443" when a transport reports only the code (#12128, Pi 4699b5b26). The codes must not be part of a longer identifier.
	// Pi spells it (?<![a-z0-9_])(?:ECONNRESET|ECONNABORTED|ECONNREFUSED|ETIMEDOUT|EPIPE)(?![a-z0-9_]); RE2 has no lookaround, so the neighbours are matched, as for the status codes above.
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"(?:^|[^a-z0-9_])(?:ECONNRESET|ECONNABORTED|ECONNREFUSED|ETIMEDOUT|EPIPE)(?:[^a-z0-9_]|$)",
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"connection reset by peer",
	"ENOTFOUND",
	"EAI_AGAIN",
	"upstream.?connect",
	"reset before headers",
	"socket hang up",
	"socket connection was closed",
	"timed? out",
	"timeout",
	"terminated",
	// WebSocket transports can report close/error text.
	"websocket.?closed",
	"websocket.?error",
	// Codex 60-minute WebSocket lifetime limit, as code `websocket_connection_limit_reached` or as text "Responses websocket connection limit reached". A retry opens a fresh connection (#12124, Pi bb1a2b3542b5).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"websocket.?connection.?limit.?reached",
	// Premature stream endings from SDKs and transports.
	"ended without",
	"stream ended before message_stop",
	"stream ended before a terminal response event",
	"http2 request did not get a response",
	// An OpenAI-compatible stream that ended with `finish_reason: "error"`, which OpenRouter
	// sends when its provider fails mid-stream; see `mapStopReason` in openai-completions.ts (Pi a00a5048d).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"provider finish_reason: error",
	// OpenRouter: "Provider returned an empty response", and its wrapper for a provider that
	// gave up, e.g. "Upstream error from Relace: The model stopped before completing the response." (Pi a00a5048d).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"returned an empty response",
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"stopped before completing the response",
	// Codex CLI mid-stream disconnect, relayed by proxies that wrap the Codex CLI, e.g. "stream disconnected before completion: stream closed before response.completed" (#11057, Pi 29057ece).
	"stream disconnected before completion",
	// Magpie gateway relaying a dropped upstream Anthropic stream, for example "Claude Code's stream from Anthropic was cut short after the reply had begun" (#11879, Pi 566344046).
	"cut short after the reply had begun",
	// Gateway mid-stream failures relayed as SSE `event: error` frames without a
	// status code, e.g. "The provider ended the response before it was complete." (#12227, Pi 25190b72c).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"ended the response before it was complete",
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"connection to the provider was reset",
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"reported a failure while generating the response",
	// Node ERR_HTTP2_STREAM_CANCEL: the HTTP/2 session died before the request was sent, for example after the Bedrock SDK's 5-minute session timeout (utils/retry.ts, #10379).
	"pending stream has been canceled",
	// Provider-requested retry delay cap failures flow through the outer policy.
	"retry delay",
	// Explicit retry guidance emitted mid-stream.
	"you can retry your request",
	"try your request again",
	"please retry your request",
	// recursive: "Unable to process request. Repeat the request later." (Pi a00a5048d).
	// upstream: packages/ai/src/utils/retry.ts:RETRYABLE_PROVIDER_ERROR_PATTERN
	"repeat the request later",
	// gRPC based providers.
	"ResourceExhausted",
	// Sign in with ChatGPT: usage or user data temporarily unavailable. Usage failures can arrive mid-stream without an HTTP 503 in the message (utils/retry.ts).
	"subscription_sharing_usage_unavailable",
	"subscription_sharing_user_unavailable",
	// Mistral's `finish_reason: "error"` for a transient server failure; see `mapMistralStopReason` in mistral.go (#10487, #12455).
	"provider stopped with: error",
	// Gemini's transient `MALFORMED_RESPONSE` stop on native google-generative-ai and google-vertex adapters (#12622, Pi db5ee1b18e).
	"provider stopped with: malformed_response",
})

// RetryDecision is what a custom RetryDecider chooses for one failed assistant call.
type RetryDecision struct {
	Retry   bool
	DelayMs int
}

// RetryDecider classifies a failed assistant response and chooses the backoff delay before attempt (1-based).
type RetryDecider func(attempt, maxAttempts int, response AssistantMessage) RetryDecision

// RetryPolicy bounds attempts with exponential backoff
// (baseDelayMs * 2^(attempt-1)). MaxAgentDelayMs caps each computed delay and
// defaults to DefaultMaxAgentRetryDelayMs when nil. Decide, when non-nil,
// replaces IsRetryableAssistantError and RetryDelayMs.
type RetryPolicy struct {
	Enabled bool `json:"enabled"`
	// MaxRetries is the retry budget; the initial call never counts as a retry.
	MaxRetries      int          `json:"maxRetries"`
	BaseDelayMs     int          `json:"baseDelayMs"`
	MaxAgentDelayMs *int         `json:"maxAgentDelayMs,omitempty"`
	Decide          RetryDecider `json:"-"`
}

// DefaultMaxAgentRetryDelayMs is the default cap for one agent retry delay.
const DefaultMaxAgentRetryDelayMs = 60_000

// maxSafeInteger is JavaScript's Number.MAX_SAFE_INTEGER.
const maxSafeInteger = 1<<53 - 1

// RetryDelayMs returns the capped exponential delay for a 1-based attempt from the policy base delay and agent cap (only BaseDelayMs and MaxAgentDelayMs are read).
// Overflowing products saturate at Number.MAX_SAFE_INTEGER before the cap.
func RetryDelayMs(policy RetryPolicy, attempt int) int {
	delay := float64(policy.BaseDelayMs) * math.Pow(2, max(0, float64(attempt)-1))
	safeDelay := maxSafeInteger
	if math.Abs(delay) <= maxSafeInteger && delay == math.Trunc(delay) {
		safeDelay = int(delay)
	}
	limit := DefaultMaxAgentRetryDelayMs
	if policy.MaxAgentDelayMs != nil {
		limit = *policy.MaxAgentDelayMs
	}
	return min(safeDelay, limit)
}

// RetryCallbacks are emitted by RetryAssistantCall around each retry. A nil
// field is skipped; a returned error fails the retry call.
type RetryCallbacks struct {
	// OnRetryScheduled runs before the backoff sleep of each 1-indexed retry.
	OnRetryScheduled func(attempt, maxAttempts, delayMs int, errorMessage string) error
	// OnRetryAttemptStart runs after the backoff sleep, before the retried call.
	OnRetryAttemptStart func() error
	// OnRetryFinished runs once when a retried loop ends. finalError is empty
	// when upstream passes no final error.
	OnRetryFinished func(success bool, attempt int, finalError string) error
}

// RetryAssistantCall runs one assistant-producing call with bounded retry on
// transient errors. Successful and aborted responses return immediately; a
// non-retryable error or an exhausted budget returns the final error message.
// Cancellation during a backoff sleep returns the failed response normalized
// to stopReason "aborted" without its error message. A nil or disabled policy
// returns the first response unchanged.
func RetryAssistantCall(ctx context.Context, produce func() (AssistantMessage, error), policy *RetryPolicy, callbacks RetryCallbacks) (AssistantMessage, error) {
	maxAttempts := 0
	if policy != nil && policy.Enabled {
		maxAttempts = policy.MaxRetries
	}
	attempt := 0
	lastRetryAttempt := 0
	lastRetryMessage := ""
	for {
		response, err := produce()
		if err != nil {
			return AssistantMessage{}, err
		}
		if response.StopReason == StopReasonAborted {
			if lastRetryAttempt > 0 {
				if err := callFinished(callbacks, false, lastRetryAttempt, ""); err != nil {
					return AssistantMessage{}, err
				}
			}
			return response, nil
		}
		if response.StopReason != StopReasonError {
			if lastRetryAttempt > 0 {
				if err := callFinished(callbacks, true, lastRetryAttempt, ""); err != nil {
					return AssistantMessage{}, err
				}
			}
			return response, nil
		}
		var delayMs int
		// pig additive (D654): a decider replaces isRetryableAssistantError and retryDelayMs (retry.ts:238, :149).
		if policy != nil && policy.Decide != nil {
			decision := policy.Decide(attempt+1, maxAttempts, response)
			if attempt >= maxAttempts || !decision.Retry {
				if lastRetryAttempt > 0 {
					if err := callFinished(callbacks, false, lastRetryAttempt, response.ErrorMessage); err != nil {
						return AssistantMessage{}, err
					}
				}
				return response, nil
			}
			delayMs = decision.DelayMs
		} else {
			if attempt >= maxAttempts || !IsRetryableAssistantError(response) {
				if lastRetryAttempt > 0 {
					if err := callFinished(callbacks, false, lastRetryAttempt, response.ErrorMessage); err != nil {
						return AssistantMessage{}, err
					}
				}
				return response, nil
			}
			delayMs = RetryDelayMs(*policy, attempt+1)
		}

		attempt++
		lastRetryAttempt = attempt
		lastRetryMessage = response.ErrorMessage
		if lastRetryMessage == "" {
			lastRetryMessage = "Unknown error"
		}
		if callbacks.OnRetryScheduled != nil {
			if err := callbacks.OnRetryScheduled(attempt, maxAttempts, delayMs, lastRetryMessage); err != nil {
				return AssistantMessage{}, err
			}
		}
		if err := sleepContext(ctx, retryTimerDuration(delayMs)); err != nil {
			if finishErr := callFinished(callbacks, false, attempt, lastRetryMessage); finishErr != nil {
				return AssistantMessage{}, finishErr
			}
			response.ErrorMessage = ""
			response.StopReason = StopReasonAborted
			return response, nil
		}
		if callbacks.OnRetryAttemptStart != nil {
			if err := callbacks.OnRetryAttemptStart(); err != nil {
				return AssistantMessage{}, err
			}
		}
	}
}

func callFinished(callbacks RetryCallbacks, success bool, attempt int, finalError string) error {
	if callbacks.OnRetryFinished == nil {
		return nil
	}
	return callbacks.OnRetryFinished(success, attempt, finalError)
}

var errRetrySleepAborted = errors.New("Aborted")

// Node setTimeout uses one millisecond for delays outside its signed 32-bit
// millisecond range. Normalize before converting to nanoseconds to avoid overflow.
func retryTimerDuration(delayMs int) time.Duration {
	if delayMs < 1 || delayMs > 1<<31-1 {
		return time.Millisecond
	}
	return time.Duration(delayMs) * time.Millisecond
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if ctx.Err() != nil {
		return errRetrySleepAborted
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return errRetrySleepAborted
	}
}

// IsRetryableAssistantError classifies whether a failed assistant message looks
// like a transient provider or transport error. It does not implement retry
// policy; callers handle context overflow first.
// The socket error codes of the pattern are Node's text; a Go transport error (a syscall.Errno in a *net.OpError) reaches this text form through nodeNetErrorMessage, nodeConnectionFailure and WithCauseDetail, which name it with the same code, so there is no typed match here.
func IsRetryableAssistantError(message AssistantMessage) bool {
	if message.StopReason != StopReasonError || message.ErrorMessage == "" {
		return false
	}
	if nonRetryableProviderLimitErrorPattern.MatchString(message.ErrorMessage) {
		return false
	}
	return retryableProviderErrorPattern.MatchString(message.ErrorMessage)
}
