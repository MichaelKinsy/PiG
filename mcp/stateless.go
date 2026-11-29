package mcp

import (
	"encoding/json"
	"fmt"
)

// Ports packages/mcp/src/protocol/stateless.ts.
// Wire rules of the stateless MCP revision (2026-07-28): request metadata, result types, and the
// `server/discover` result.

// HeaderMismatchErrorCode is the error code of a request whose `Mcp-*` headers do not match its body (MCP 2026-07-28).
const HeaderMismatchErrorCode = -32020

// StatelessErrorCodes are error codes MCP 2026-07-28 reserves: header mismatch, missing required client capability,
// and unsupported protocol version. Only servers of that revision send them.
var StatelessErrorCodes = []int{HeaderMismatchErrorCode, -32021, -32022}

// StatelessRequestMeta is what every stateless request declares about the client in its `_meta`.
type StatelessRequestMeta struct {
	ProtocolVersion    string
	ClientInfo         Implementation
	ClientCapabilities ClientCapabilities
	LogLevel           LoggingLevel
}

// WithStatelessMeta returns params with the stateless request metadata added to its `_meta`,
// keeping any `_meta` keys already present in params.
func WithStatelessMeta(params map[string]any, meta StatelessRequestMeta) map[string]any {
	out := make(map[string]any, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	metaObj := make(map[string]any, 6)
	if existing, ok := out["_meta"].(map[string]any); ok {
		for k, v := range existing {
			metaObj[k] = v
		}
	}
	metaObj["io.modelcontextprotocol/protocolVersion"] = meta.ProtocolVersion
	metaObj["io.modelcontextprotocol/clientInfo"] = meta.ClientInfo
	metaObj["io.modelcontextprotocol/clientCapabilities"] = meta.ClientCapabilities
	if meta.LogLevel != "" {
		metaObj["io.modelcontextprotocol/logLevel"] = string(meta.LogLevel)
	}
	out["_meta"] = metaObj
	return out
}

// StatelessResultKind discriminates [StatelessResult].
type StatelessResultKind string

const (
	StatelessResultComplete      StatelessResultKind = "complete"
	StatelessResultInputRequired StatelessResultKind = "input_required"
	StatelessResultExtension     StatelessResultKind = "extension"
)

// StatelessResult is a parsed stateless MCP response by `resultType`.
type StatelessResult struct {
	Kind          StatelessResultKind
	Result        json.RawMessage
	InputRequests map[string]InputRequest
	RequestState  *string
	ResultType    string
}

// ReadStatelessResult reads the `resultType` of a stateless result (wire input).
// A result without one is complete; other result types than the base protocol's are returned as
// Kind == StatelessResultExtension for the caller's OnExtensionResult handler.
func ReadStatelessResult(method string, raw json.RawMessage) (StatelessResult, error) {
	fields, ok := objectFields(raw)
	if !ok {
		return StatelessResult{}, invalidError(fmt.Sprintf("Invalid MCP %s result", method))
	}
	rtRaw, hasRT := fields["resultType"]
	if !hasRT {
		return StatelessResult{Kind: StatelessResultComplete, Result: raw}, nil
	}
	var rt string
	if err := json.Unmarshal(rtRaw, &rt); err != nil {
		return StatelessResult{}, invalidError(fmt.Sprintf("Unsupported MCP %s result type: %s", method, string(rtRaw)))
	}
	if rt == "complete" {
		return StatelessResult{Kind: StatelessResultComplete, Result: raw}, nil
	}
	if rt != "input_required" {
		return StatelessResult{
			Kind:       StatelessResultExtension,
			ResultType: rt,
			Result:     raw,
		}, nil
	}

	reqRaw, hasReqs := fields["inputRequests"]
	stateRaw, hasState := fields["requestState"]
	if !hasReqs && !hasState {
		return StatelessResult{}, invalidError(fmt.Sprintf("MCP %s result requires input but names neither input requests nor request state", method))
	}

	inputReqs := map[string]InputRequest{}
	if hasReqs {
		reqMap, ok := objectFields(reqRaw)
		if !ok {
			return StatelessResult{}, invalidError(fmt.Sprintf("Invalid input requests in MCP %s result", method))
		}
		for k, entryRaw := range reqMap {
			entryFields, ok := objectFields(entryRaw)
			if !ok {
				return StatelessResult{}, invalidError(fmt.Sprintf("Invalid input requests in MCP %s result", method))
			}
			methodRaw, hasMethod := entryFields["method"]
			if !hasMethod || !isJSONString(methodRaw) {
				return StatelessResult{}, invalidError(fmt.Sprintf("Invalid input requests in MCP %s result", method))
			}
			var reqMethod string
			if err := json.Unmarshal(methodRaw, &reqMethod); err != nil {
				return StatelessResult{}, invalidError(fmt.Sprintf("Invalid input requests in MCP %s result", method))
			}
			var reqParams json.RawMessage
			if pRaw, hasP := entryFields["params"]; hasP {
				if _, ok := objectFields(pRaw); !ok {
					return StatelessResult{}, invalidError(fmt.Sprintf("Invalid input requests in MCP %s result", method))
				}
				reqParams = pRaw
			}
			inputReqs[k] = InputRequest{Method: reqMethod, Params: reqParams}
		}
	}

	var reqState *string
	if hasState {
		if !isJSONString(stateRaw) {
			return StatelessResult{}, invalidError(fmt.Sprintf("Invalid request state in MCP %s result", method))
		}
		var s string
		if err := json.Unmarshal(stateRaw, &s); err != nil {
			return StatelessResult{}, invalidError(fmt.Sprintf("Invalid request state in MCP %s result", method))
		}
		reqState = &s
	}

	return StatelessResult{
		Kind:          StatelessResultInputRequired,
		InputRequests: inputReqs,
		RequestState:  reqState,
	}, nil
}

// ValidateDiscoverResult validates a `server/discover` result (wire input) and extracts optional
// serverInfo from `_meta["io.modelcontextprotocol/serverInfo"]`.
func ValidateDiscoverResult(raw json.RawMessage) (*DiscoverResult, *Implementation, error) {
	fields, ok := objectFields(raw)
	if !ok {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	versionsRaw, hasVersions := fields["supportedVersions"]
	capsRaw, hasCaps := fields["capabilities"]
	if !hasVersions || !hasCaps {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	var rawVersions []json.RawMessage
	if err := json.Unmarshal(versionsRaw, &rawVersions); err != nil {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	for _, v := range rawVersions {
		if !isJSONString(v) {
			return nil, nil, invalidError("Invalid MCP server/discover result")
		}
	}
	if _, ok := objectFields(capsRaw); !ok {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	if instrRaw, hasInstr := fields["instructions"]; hasInstr && !isJSONString(instrRaw) {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	var result DiscoverResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, nil, invalidError("Invalid MCP server/discover result")
	}
	var serverInfo *Implementation
	if metaRaw, hasMeta := fields["_meta"]; hasMeta {
		if metaFields, ok := objectFields(metaRaw); ok {
			if infoRaw, hasInfo := metaFields["io.modelcontextprotocol/serverInfo"]; hasInfo {
				if infoFields, ok := objectFields(infoRaw); ok && isJSONString(infoFields["name"]) && isJSONString(infoFields["version"]) {
					var name, version string
					_ = json.Unmarshal(infoFields["name"], &name)
					_ = json.Unmarshal(infoFields["version"], &version)
					info := Implementation{Name: name, Version: version}
					if titleRaw, hasTitle := infoFields["title"]; hasTitle && isJSONString(titleRaw) {
						_ = json.Unmarshal(titleRaw, &info.Title)
					}
					serverInfo = &info
				}
			}
		}
	}
	return &result, serverInfo, nil
}

// subscriptionIDOf returns the subscription ID from `_meta["io.modelcontextprotocol/subscriptionId"]`.
func subscriptionIDOf(params json.RawMessage) (JSONRPCID, bool) {
	fields, ok := objectFields(params)
	if !ok {
		return JSONRPCID{}, false
	}
	metaRaw, hasMeta := fields["_meta"]
	if !hasMeta {
		return JSONRPCID{}, false
	}
	metaFields, ok := objectFields(metaRaw)
	if !ok {
		return JSONRPCID{}, false
	}
	idRaw, hasID := metaFields["io.modelcontextprotocol/subscriptionId"]
	if !hasID {
		return JSONRPCID{}, false
	}
	var id JSONRPCID
	if err := json.Unmarshal(idRaw, &id); err != nil {
		return JSONRPCID{}, false
	}
	return id, true
}

// ReadSubscriptionFilter reads the notification types a `notifications/subscriptions/acknowledged` agrees to.
func ReadSubscriptionFilter(params json.RawMessage) SubscriptionFilter {
	fields, ok := objectFields(params)
	if !ok {
		return SubscriptionFilter{}
	}
	notifRaw, hasNotif := fields["notifications"]
	if !hasNotif {
		return SubscriptionFilter{}
	}
	notifFields, ok := objectFields(notifRaw)
	if !ok {
		return SubscriptionFilter{}
	}
	var filter SubscriptionFilter
	if raw, ok := notifFields["toolsListChanged"]; ok {
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			filter.ToolsListChanged = &b
		}
	}
	if raw, ok := notifFields["promptsListChanged"]; ok {
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			filter.PromptsListChanged = &b
		}
	}
	if raw, ok := notifFields["resourcesListChanged"]; ok {
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			filter.ResourcesListChanged = &b
		}
	}
	if raw, ok := notifFields["resourceSubscriptions"]; ok {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err == nil {
			uris := make([]string, 0, len(items))
			allStrings := true
			for _, item := range items {
				if !isJSONString(item) {
					allStrings = false
					break
				}
				var s string
				_ = json.Unmarshal(item, &s)
				uris = append(uris, s)
			}
			if allStrings {
				filter.ResourceSubscriptions = uris
			}
		}
	}
	return filter
}
