package ai

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func retryFaux(text string, stopReason StopReason, errorMessage string) AssistantMessage {
	message := AssistantMessage{Content: []AssistantContentBlock{}, StopReason: stopReason, ErrorMessage: errorMessage}
	if text != "" {
		message.Content = append(message.Content, TextContent{Text: text})
	}
	if stopReason == "" {
		message.StopReason = StopReasonStop
	}
	return message
}

func errorFaux(errorMessage string) AssistantMessage {
	return retryFaux("", StopReasonError, errorMessage)
}

func TestIsRetryableAssistantErrorClassification(t *testing.T) {
	retryable := []struct{ name, message string }{
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:19
		{"matches explicit provider retry guidance/OpenAI", "An error occurred while processing your request. You can retry your request, or contact us through our help center at help.openai.com if the error persists. Please include the request ID req_******** in your message."},
		{"matches explicit provider retry guidance/Bedrock", `{"message":"The system encountered an unexpected error during processing. Try your request again."}`},
		{"matches explicit provider retry guidance/NVIDIA", "ResourceExhausted: Worker local total request limit reached (288/48)"},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:37
		{"matches Bun fetch socket drop wording", "The socket connection was closed unexpectedly. For more information, pass `verbose: true` in the second argument to fetch()"},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:45
		{"matches upstream request buffer exhaustion wording", "Error: exceeded request buffer limit while retrying upstream"},
		// Pi 7efebff1 (#10920): gateway stream relay failure.
		{"matches gateway upstream stream forwarding failure", "Unable to forward upstream stream"},
		// Pi 0fbdbd3f retry.test.ts:82-88 (#10996, both rows): node-fetch errors from the google-vertex OAuth token refresh.
		{"matches node-fetch request failure wording/empty reason", "request to https://oauth2.googleapis.com/token failed, reason:"},
		{"matches node-fetch request failure wording/ECONNREFUSED", "request to https://oauth2.googleapis.com/token failed, reason: connect ECONNREFUSED 127.0.0.1:9"},
		// Pi 698a2d23 retry.test.ts:90-98 (#10920, all four rows): gateway upstream failures sent as response.failed error codes.
		{"matches gateway upstream failure wording/forward", "unknown: Unable to forward upstream stream"},
		{"matches gateway upstream failure wording/request failed", "upstream_error: Upstream request failed"},
		{"matches gateway upstream failure wording/stream interrupted", "upstream_stream_read_error: Upstream response stream was interrupted"},
		{"matches gateway upstream failure wording/HTTP/2", "Upstream HTTP/2 stream failed"},
		// Pi e67240c1fb (#12605): gateway upstream SSE stream failure.
		{"matches gateway upstream failure wording/SSE stream failed", "upstream_error: upstream SSE stream failed"},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:56 (all four table rows)
		{"matches DNS transport failure wording/wrapped", "The pending stream has been canceled (caused by: getaddrinfo ENOTFOUND bedrock-runtime.us-east-1.amazonaws.com)"},
		{"matches DNS transport failure wording/ENOTFOUND", "connect ENOTFOUND api.example.com"},
		{"matches DNS transport failure wording/EAI_AGAIN", "EAI_AGAIN api.example.com"},
		{"matches DNS transport failure wording/getaddrinfo", "getaddrinfo failed for api.example.com"},
		// .upstream/v1.0.4/packages/ai/test/retry.test.ts:65 (both rows, #10379)
		{"matches HTTP/2 pending stream cancellation/bare", "The pending stream has been canceled"},
		{"matches HTTP/2 pending stream cancellation/caused by", "The pending stream has been canceled (caused by: socket closed)"},
		// Pi 550f1f3e retry.test.ts:73-81 (#10965, both rows): the wording carries no status code and no provider.
		{"matches service unavailable wording/The service is temporarily unavailable", "The service is temporarily unavailable. Please retry later."},
		{"matches service unavailable wording/Bedrock ServiceUnavailableException", "Service unavailable: The service is temporarily unavailable."},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:65
		{"matches OpenAI Responses streams that end before terminal events", "OpenAI Responses stream ended before a terminal response event"},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:73
		{"matches Azure peak-load capacity errors", "The system is currently experiencing high demand and cannot process your request. Your request exceeds the maximum usage size allowed during peak load. For improved capacity reliability, consider switching to Provisioned Throughput."},
		// .upstream/v1.0.1/packages/ai/src/utils/retry.ts:34 (#10278): "Selected model is at capacity" ends the turn without this pattern.
		{"matches provider model capacity errors", "Selected model is at capacity. Please try a different model."},
		// Pi 9b88b94e2 packages/ai/test/retry.test.ts:106 (#12064): a gateway ends the stream with an Anthropic-style error event (type changed from api_error to gateway_notice so the row still isolates connection.?closed after Pi a00a5048d).
		{"matches gateway wording for a closed connection", `{"type":"error","error":{"type":"gateway_notice","message":"Connection closed."}}`},
		// Pi 9b88b94e2 (#12064): packages/agent/src/proxy.ts's own message for a proxy stream that hit EOF before a done or error event matches too.
		{"matches the agent proxy closed-connection message", "Connection closed by proxy server before the response completed"},
		// Pi 9b88b94e2 (#12064): the plain text of the same event, and the separators `.?` accepts.
		{"matches bare closed-connection text", "Connection closed."},
		{"matches closed-connection text with an underscore", "connection_closed"},
		{"matches closed-connection text without a separator", "ConnectionClosed"},
		// .upstream/v1.2.0/packages/ai/src/utils/retry.ts:51-53 (#10842): gateway wording "The upstream provider returned an error".
		{"matches gateway provider-returned-an-error wording", "The upstream provider returned an error"},
		{"matches provider-returned-error wording", "Provider returned error"},
		// .upstream/v0.87.1/packages/ai/test/retry.test.ts:88
		{"classifies assistant error messages/overloaded", "overloaded_error"},
		{"classifies assistant error messages/520", "520 status code (no body)"},
		{"classifies assistant error messages/524", "524 status code (no body)"},
		// .upstream/v0.99.1/packages/ai/test/retry.test.ts:97 (both rows)
		{"retries temporary ChatGPT subscription errors/usage_unavailable", "subscription_sharing_usage_unavailable: Usage cannot be checked."},
		{"retries temporary ChatGPT subscription errors/user_unavailable", "subscription_sharing_user_unavailable: User cannot be loaded."},
		// Pi 29057ece (#11057): the Codex CLI mid-stream disconnect, relayed by a proxy.
		{"matches Codex CLI stream disconnects relayed by proxies", "stream disconnected before completion: stream closed before response.completed"},
		// .upstream/current/packages/ai/test/retry.test.ts:100 (#11879)
		{"matches gateway wording for a stream cut short mid-reply", "Claude Code's stream from Anthropic was cut short after the reply had begun"},
		// Pi 6e491cfa: a status code stays retryable next to punctuation, whitespace and at either end.
		{"matches standalone status codes/prefix", "429"},
		{"matches standalone status codes/in parentheses", "OpenAI API error (503): upstream"},
		{"matches standalone status codes/trailing", "status: 504"},
	}
	for _, tc := range retryable {
		t.Run(tc.name, func(t *testing.T) {
			if !IsRetryableAssistantError(errorFaux(tc.message)) {
				t.Errorf("expected retryable: %q", tc.message)
			}
		})
	}
	// .upstream/v0.87.1/packages/ai/test/retry.test.ts:80
	if IsRetryableAssistantError(errorFaux("429 quota exceeded")) {
		t.Error("provider limit error must stay non-retryable")
	}
	// .upstream/v0.99.1/packages/ai/test/retry.test.ts:88
	if IsRetryableAssistantError(errorFaux(`OpenAI API error (429): {"code":"subscription_sharing_usage_limit_exceeded","message":"Usage limit reached."}`)) {
		t.Error("the ChatGPT subscription usage limit must stay non-retryable")
	}
	// Pi cedefc5326 retry.test.ts: the ChatGPT Business workspace usage limit is not retried.
	if IsRetryableAssistantError(errorFaux(`OpenAI API error (429): {"code":"subscription_sharing_workplace_individual_usage_limit_exceeded","message":"Usage limit reached."}`)) {
		t.Error("the ChatGPT Business workspace usage limit must stay non-retryable")
	}
	// Pi 9b88b94e2 (#12064): the quota/limit pattern is still checked first, so a closed connection that carries quota wording stays non-retryable.
	if IsRetryableAssistantError(errorFaux(`{"type":"error","error":{"type":"api_error","message":"Connection closed. insufficient_quota"}}`)) {
		t.Error("a closed connection with quota exhaustion wording must stay non-retryable")
	}
	// Pi's pattern is connection.?closed, not every wording of a closed connection.
	if IsRetryableAssistantError(errorFaux("The connection was closed by the user")) {
		t.Error("\"connection was closed\" is not Pi's closed-connection pattern")
	}
	// Pi c719d5b0 (#11572, #11537): Zhipu/Z.ai usage limit code 1308 arrives as HTTP 429 and resets after hours.
	for _, message := range []string{
		`429 {"error":{"code":"1308","message":"Usage limit reached for 5 hour. Your limit will reset at 2026-10-29 18:00:00"}}`,
		`429 {"error":{"code":1308,"message":"Usage limit reached"}}`,
	} {
		if IsRetryableAssistantError(errorFaux(message)) {
			t.Errorf("Zhipu usage limit code 1308 must stay non-retryable: %s", message)
		}
	}
	if !IsRetryableAssistantError(errorFaux(`429 {"error":{"code":"13081","message":"Too many requests"}}`)) {
		t.Error("a code that merely starts with 1308 must stay retryable")
	}
	// Pi 6e491cfa retry.test.ts (#11057): status codes inside ids or longer numbers are not status codes.
	for _, message := range []string{
		`401 {"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_011CU503xyz"}`,
		"400 image exceeds 5 MB maximum: 5316784 bytes > 5242880 bytes",
	} {
		if IsRetryableAssistantError(errorFaux(message)) {
			t.Errorf("status code inside an id or number matched: %q", message)
		}
	}
	if IsRetryableAssistantError(retryFaux("not an error", "", "")) {
		t.Error("successful message classified retryable")
	}
}

// packages/ai/test/retry.test.ts:128 (retryDelayMs) — caps agent retry delay.
func TestRetryDelayMsCapsAgentRetryDelay(t *testing.T) {
	// Below the cap the delay doubles per attempt: baseDelayMs * 2 ** (attempt - 1) (utils/retry.ts:128-135 retryDelayMs).
	for attempt, want := range map[int]int{1: 2000, 2: 4000, 3: 8000, 5: 32000} {
		if got := RetryDelayMs(RetryPolicy{BaseDelayMs: 2000}, attempt); got != want {
			t.Fatalf("attempt %d delay = %d, want %d", attempt, got, want)
		}
	}
	if got := RetryDelayMs(RetryPolicy{BaseDelayMs: 2000}, 6); got != 60000 {
		t.Fatalf("default cap = %d", got)
	}
	if got := RetryDelayMs(RetryPolicy{BaseDelayMs: 2000, MaxAgentDelayMs: new(5000)}, 5); got != 5000 {
		t.Fatalf("explicit cap = %d", got)
	}
	if got := RetryDelayMs(RetryPolicy{BaseDelayMs: 2000, MaxAgentDelayMs: new(0)}, 5); got != 0 {
		t.Fatalf("zero cap = %d", got)
	}
	if got := RetryDelayMs(RetryPolicy{BaseDelayMs: 1 << 40, MaxAgentDelayMs: new(maxSafeInteger)}, 40); got != maxSafeInteger {
		t.Fatalf("saturated delay = %d", got)
	}
}

type retryRecorder struct {
	scheduled     [][4]any
	attemptStarts int
	finished      [][3]any
	events        []string
}

func (recorder *retryRecorder) callbacks() RetryCallbacks {
	return RetryCallbacks{
		OnRetryScheduled: func(attempt, maxAttempts, delayMs int, errorMessage string) error {
			recorder.scheduled = append(recorder.scheduled, [4]any{attempt, maxAttempts, delayMs, errorMessage})
			recorder.events = append(recorder.events, fmt.Sprintf("retry:%d", attempt))
			return nil
		},
		OnRetryAttemptStart: func() error {
			recorder.attemptStarts++
			recorder.events = append(recorder.events, "attempt-start")
			return nil
		},
		OnRetryFinished: func(success bool, attempt int, finalError string) error {
			recorder.finished = append(recorder.finished, [3]any{success, attempt, finalError})
			return nil
		},
	}
}

var (
	retryDisabled = &RetryPolicy{Enabled: false, MaxRetries: 3}
	retryEnabled  = &RetryPolicy{Enabled: true, MaxRetries: 3}
)

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:120 — returns a successful response immediately without retrying.
func TestRetryAssistantCallReturnsSuccessImmediately(t *testing.T) {
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		return retryFaux("ok", "", ""), nil
	}, retryEnabled, RetryCallbacks{})
	if err != nil || calls != 1 || !reflect.DeepEqual(response.Content, []AssistantContentBlock{TextContent{Text: "ok"}}) {
		t.Fatalf("response=%#v err=%v calls=%d", response, err, calls)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:127 — does not retry an aborted message.
func TestRetryAssistantCallDoesNotRetryAbortedMessage(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		return retryFaux("", StopReasonAborted, ""), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonAborted || calls != 1 || len(recorder.scheduled) != 0 {
		t.Fatalf("response=%#v err=%v calls=%d scheduled=%v", response, err, calls, recorder.scheduled)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:136 — does not retry a non-retryable error (quota/billing).
func TestRetryAssistantCallDoesNotRetryNonRetryableError(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		return errorFaux("insufficient_quota"), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonError || calls != 1 || len(recorder.scheduled) != 0 || len(recorder.finished) != 0 {
		t.Fatalf("response=%#v err=%v calls=%d recorder=%#v", response, err, calls, recorder)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:149 — retries a transient error up to maxRetries then returns the final error.
func TestRetryAssistantCallRetriesUpToMaxRetries(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		return errorFaux("terminated"), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonError || calls != 4 || len(recorder.scheduled) != 3 {
		t.Fatalf("response=%#v err=%v calls=%d scheduled=%v", response, err, calls, recorder.scheduled)
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{false, 3, "terminated"}}) {
		t.Fatalf("finished = %v", recorder.finished)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:160 — reports capped retry delays.
func TestRetryAssistantCallReportsCappedRetryDelays(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	policy := &RetryPolicy{Enabled: true, MaxRetries: 4, BaseDelayMs: 10, MaxAgentDelayMs: new(15)}
	if _, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		if calls < 5 {
			return errorFaux("terminated"), nil
		}
		return retryFaux("recovered", "", ""), nil
	}, policy, recorder.callbacks()); err != nil {
		t.Fatal(err)
	}
	var delays []int
	for _, call := range recorder.scheduled {
		delays = append(delays, call[2].(int))
	}
	if !reflect.DeepEqual(delays, []int{10, 15, 15, 15}) {
		t.Fatalf("delays = %v", delays)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:177 — stops retrying once a call succeeds.
func TestRetryAssistantCallStopsOnceACallSucceeds(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		if calls < 3 {
			return errorFaux("terminated"), nil
		}
		return retryFaux("recovered", "", ""), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || calls != 3 || !reflect.DeepEqual(response.Content, []AssistantContentBlock{TextContent{Text: "recovered"}}) {
		t.Fatalf("response=%#v err=%v calls=%d", response, err, calls)
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{true, 2, ""}}) {
		t.Fatalf("finished = %v", recorder.finished)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:192 — reports an aborted retried call as unsuccessful.
func TestRetryAssistantCallReportsAbortedRetriedCallAsUnsuccessful(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		if calls == 1 {
			return errorFaux("terminated"), nil
		}
		return retryFaux("", StopReasonAborted, ""), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonAborted || calls != 2 {
		t.Fatalf("response=%#v err=%v calls=%d", response, err, calls)
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{false, 1, ""}}) {
		t.Fatalf("finished = %v", recorder.finished)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:207 — does not retry when policy is disabled.
func TestRetryAssistantCallDoesNotRetryWhenPolicyDisabled(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		return errorFaux("terminated"), nil
	}, retryDisabled, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonError || calls != 1 || len(recorder.scheduled) != 0 || len(recorder.finished) != 0 {
		t.Fatalf("response=%#v err=%v calls=%d recorder=%#v", response, err, calls, recorder)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:218 — emits onRetryAttemptStart after backoff before each retried call.
func TestRetryAssistantCallEmitsAttemptStartAfterBackoffBeforeEachRetry(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		recorder.events = append(recorder.events, fmt.Sprintf("produce:%d", calls))
		calls++
		if calls < 3 {
			return errorFaux("terminated"), nil
		}
		return retryFaux("recovered", "", ""), nil
	}, retryEnabled, recorder.callbacks())
	if err != nil || !reflect.DeepEqual(response.Content, []AssistantContentBlock{TextContent{Text: "recovered"}}) || len(recorder.scheduled) != 2 || recorder.attemptStarts != 2 {
		t.Fatalf("response=%#v err=%v recorder=%#v", response, err, recorder)
	}
	want := []string{"produce:0", "retry:1", "attempt-start", "produce:1", "retry:2", "attempt-start", "produce:2"}
	if !reflect.DeepEqual(recorder.events, want) {
		t.Fatalf("events = %v", recorder.events)
	}
}

// .upstream/v0.87.1/packages/ai/test/retry.test.ts:249 — aborts backoff sleep via signal, returns an aborted message, and emits onRetryFinished(false).
func TestRetryAssistantCallAbortsBackoffSleepViaContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &retryRecorder{}
	var calls atomic.Int32
	policy := &RetryPolicy{Enabled: true, MaxRetries: 5, BaseDelayMs: 10_000}
	done := make(chan AssistantMessage, 1)
	go func() {
		response, err := RetryAssistantCall(ctx, func() (AssistantMessage, error) {
			calls.Add(1)
			return errorFaux("terminated"), nil
		}, policy, RetryCallbacks{
			OnRetryScheduled: func(int, int, int, string) error {
				cancel()
				return nil
			},
			OnRetryFinished: recorder.callbacks().OnRetryFinished,
		})
		if err != nil {
			t.Error(err)
		}
		done <- response
	}()
	select {
	case response := <-done:
		if response.StopReason != StopReasonAborted || response.ErrorMessage != "" || calls.Load() != 1 {
			t.Fatalf("response=%#v calls=%d", response, calls.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backoff sleep did not observe cancellation")
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{false, 1, "terminated"}}) {
		t.Fatalf("finished = %v", recorder.finished)
	}
}

func TestRetryAssistantCallPropagatesCallbackAndProduceErrors(t *testing.T) {
	failure := fmt.Errorf("callback failed")
	if _, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		return errorFaux("terminated"), nil
	}, retryEnabled, RetryCallbacks{OnRetryScheduled: func(int, int, int, string) error { return failure }}); !errors.Is(err, failure) {
		t.Fatalf("callback err = %v", err)
	}
	if _, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		return AssistantMessage{}, failure
	}, retryEnabled, RetryCallbacks{}); !errors.Is(err, failure) {
		t.Fatalf("produce err = %v", err)
	}
}

func TestRetryAssistantCallMatchesNodeTimerOverflow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const delay = 2147483648
	calls := 0
	scheduled := 0
	response, err := RetryAssistantCall(ctx, func() (AssistantMessage, error) {
		calls++
		if calls == 1 {
			return errorFaux("terminated"), nil
		}
		return retryFaux("recovered", StopReasonStop, ""), nil
	}, &RetryPolicy{Enabled: true, MaxRetries: 1, BaseDelayMs: delay, MaxAgentDelayMs: new(delay)}, RetryCallbacks{
		OnRetryScheduled: func(_, _, delayMs int, _ string) error { scheduled = delayMs; return nil },
	})
	if err != nil || response.StopReason != StopReasonStop || calls != 2 || scheduled != delay {
		t.Fatalf("response=%#v err=%v calls=%d scheduled=%d", response, err, calls, scheduled)
	}
}

func TestRetryTimerDurationMatchesNodeBoundaries(t *testing.T) {
	for _, test := range []struct {
		delay int
		want  time.Duration
	}{
		{-1, time.Millisecond},
		{0, time.Millisecond},
		{1, time.Millisecond},
		{2147483647, 2147483647 * time.Millisecond},
		{2147483648, time.Millisecond},
		{9223372036855, time.Millisecond},
		{maxSafeInteger, time.Millisecond},
	} {
		if got := retryTimerDuration(test.delay); got != test.want {
			t.Errorf("timer(%d)=%v, want %v", test.delay, got, test.want)
		}
	}
}

func TestRetryDelayMsUsesSafeIntegerMagnitude(t *testing.T) {
	for _, test := range []struct{ base, attempt, want int }{
		{-2, 54, maxSafeInteger},
		{-1, 1, -1},
		{-2, 1025, maxSafeInteger},
		{2, -1 << 63, 2},
	} {
		if got := RetryDelayMs(RetryPolicy{BaseDelayMs: test.base, MaxAgentDelayMs: new(maxSafeInteger)}, test.attempt); got != test.want {
			t.Errorf("base=%d attempt=%d delay=%d want=%d", test.base, test.attempt, got, test.want)
		}
	}
}

// Upstream RETRYABLE_PROVIDER_ERROR_PATTERN (packages/ai/src/utils/retry.ts) lists
// "connection reset by peer" since Pi 4699b5b26 (#12128), so a message carrying only
// Go's text of a reset is retried, as in pi-ai. Before that commit neither retried it.
// Port of Pi main 51ba3ab5b98ec93b4cc8f97335a2fe38698e1ec7 (#12348) and 0888fd79a9dc3a064b164e95b1402119218948f0 (#12434).
func TestRetryAssistantCallRequestRateIncreasedTooQuickly(t *testing.T) {
	for _, msg := range []string{
		"Your request rate increased too quickly",
		"Request rate increased too quickly. To ensure system stability, please adjust your client logic to scale requests more smoothly over time.",
	} {
		if !IsRetryableAssistantError(errorFaux(msg)) {
			t.Errorf("IsRetryableAssistantError(%q) = false, want true", msg)
		}
	}
}

func TestRetryAssistantCallSucceedsAfterThreeBackoffsWithCallerContext(t *testing.T) {
	ctx := t.Context()
	calls := 0
	recorder := &retryRecorder{}
	policy := &RetryPolicy{Enabled: true, MaxRetries: 4, BaseDelayMs: 1}
	res, err := RetryAssistantCall(ctx, func() (AssistantMessage, error) {
		calls++
		if calls < 4 {
			return errorFaux("terminated"), nil
		}
		return FauxAssistantMessage(FauxText("recovered"), FauxAssistantMessageOptions{}), nil
	}, policy, recorder.callbacks())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 4 {
		t.Fatalf("calls = %d, want 4", calls)
	}
	if res.StopReason != StopReasonStop {
		t.Fatalf("stopReason = %q, want stop", res.StopReason)
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{true, 3, ""}}) {
		t.Fatalf("finished = %v, want [[true 3 empty]]", recorder.finished)
	}
}

func TestConnectionResetTextIsRetryable(t *testing.T) {
	message := "github-copilot: request: read tcp 100.64.0.1:50817->140.82.112.22:443: read: connection reset by peer"
	if !IsRetryableAssistantError(errorFaux(message)) {
		t.Fatalf("IsRetryableAssistantError(%q) = false; pi-ai's pattern list retries it", message)
	}
}

func TestRetryAssistantCallCustomDeciderAndFailureResponse(t *testing.T) {
	recorder := &retryRecorder{}
	calls := 0
	policy := &RetryPolicy{
		Enabled:    true,
		MaxRetries: 5,
		Decide: func(attempt, maxAttempts int, response AssistantMessage) RetryDecision {
			if maxAttempts != 5 {
				t.Errorf("maxAttempts = %d, want 5", maxAttempts)
			}
			if response.FailureResponse != nil && response.FailureResponse.Status == 401 {
				if attempt <= 2 {
					return RetryDecision{Retry: true, DelayMs: 1}
				}
				return RetryDecision{Retry: false}
			}
			return RetryDecision{Retry: false}
		},
	}
	response, err := RetryAssistantCall(context.Background(), func() (AssistantMessage, error) {
		calls++
		msg := errorFaux("401 unauthorized")
		msg.FailureResponse = &FailureResponse{Status: 401, Headers: map[string]string{"retry-after": "2"}}
		return msg, nil
	}, policy, recorder.callbacks())
	if err != nil || response.StopReason != StopReasonError || calls != 3 {
		t.Fatalf("response=%#v err=%v calls=%d, want 3 calls", response, err, calls)
	}
	if len(recorder.scheduled) != 2 || recorder.scheduled[0][2] != 1 || recorder.scheduled[1][2] != 1 {
		t.Fatalf("scheduled = %v, want two 1ms retries", recorder.scheduled)
	}
	if !reflect.DeepEqual(recorder.finished, [][3]any{{false, 2, "401 unauthorized"}}) {
		t.Fatalf("finished = %v", recorder.finished)
	}
}

// Ports packages/ai/test/retry.test.ts (#12573, #12574, Pi 84975815b4):
// Bedrock ThrottlingException ("Throttling error: ...") is retryable for both token and request throttles,
// while a mid-message mention ("Validation error: unexpected Throttling error: prefix") is not.
func TestIsRetryableAssistantErrorBedrockThrottling(t *testing.T) {
	for _, msg := range []string{
		"Throttling error: Too many tokens, please wait before trying again.",
		"Throttling error: Too many requests, please wait before trying again.",
	} {
		if !IsRetryableAssistantError(AssistantMessage{StopReason: StopReasonError, ErrorMessage: msg}) {
			t.Errorf("IsRetryableAssistantError(%q) = false, want true", msg)
		}
	}
	if IsRetryableAssistantError(AssistantMessage{
		StopReason:   StopReasonError,
		ErrorMessage: "Validation error: unexpected Throttling error: prefix",
	}) {
		t.Error("mid-message Throttling error prefix should not be retryable")
	}
}
