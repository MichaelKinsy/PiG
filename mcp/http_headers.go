package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Ports packages/mcp/src/protocol/http-headers.ts.
// HTTP headers that MCP 2026-07-28 mirrors from the request body: `Mcp-Method`, `Mcp-Name`, and
// `Mcp-Param-*` for tool arguments a tool's input schema marks with `x-mcp-header`.

// ToolHeaderBinding is one tool argument mirrored into a header: the `properties` path to it and the header name part.
type ToolHeaderBinding struct {
	Path   []string
	Header string
}

// ToolHeaderBindingsResult is a tool's header bindings, or why its `x-mcp-header` annotations are invalid.
type ToolHeaderBindingsResult struct {
	Valid    bool
	Bindings []ToolHeaderBinding
	Reason   string
}

const (
	headerAnnotation = "x-mcp-header"
	maxSchemaDepth   = 64
)

var (
	primitiveHeaderTypes = []string{"string", "integer", "boolean"}
	schemaDataKeywords   = []string{"const", "default", "enum", "examples"}
)

func isBase64Sentinel(value string) bool {
	return strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=")
}

// isHeaderToken reports whether value matches RFC 9110 tchar+ (`^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$`).
func isHeaderToken(value string) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

// EncodeHeaderValue encodes a header value: as is when it is plain ASCII without leading or trailing whitespace,
// otherwise Base64 of its UTF-8 in the `=?base64?…?=` form. Values that look like that form are encoded too, so
// they are not mistaken for it.
func EncodeHeaderValue(value string) string {
	plain := strings.TrimSpace(value) == value && !isBase64Sentinel(value)
	for i := 0; plain && i < len(value); i++ {
		c := value[i]
		plain = c >= 0x20 && c <= 0x7e
	}
	if plain {
		return value
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

// StandardRequestHeaders returns `Mcp-Method`, and `Mcp-Name` for the methods that name a tool, prompt, or resource.
func StandardRequestHeaders(method string, params json.RawMessage) map[string]string {
	headers := map[string]string{"Mcp-Method": method}
	if fields, ok := objectFields(params); ok {
		var raw json.RawMessage
		switch method {
		case "resources/read":
			raw = fields["uri"]
		case "tools/call", "prompts/get":
			raw = fields["name"]
		}
		if len(raw) > 0 {
			var name string
			if err := json.Unmarshal(raw, &name); err == nil {
				headers["Mcp-Name"] = EncodeHeaderValue(name)
			}
		}
	}
	return headers
}

// ToolHeaderBindings inspects a tool's inputSchema (wire input) and returns the arguments it mirrors into headers.
// Annotations are valid only on `string`, `integer`, and `boolean` properties reached from the schema root through
// `properties` alone, with non-empty token names that are unique ignoring case.
func ToolHeaderBindings(inputSchema json.RawMessage) ToolHeaderBindingsResult {
	var root any
	if len(inputSchema) > 0 {
		var err error
		root, err = decodeRawJSONValue(inputSchema)
		if err != nil {
			return ToolHeaderBindingsResult{Valid: true}
		}
	}
	rootObj, ok := root.(map[string]any)
	if !ok {
		return ToolHeaderBindingsResult{Valid: true}
	}

	var bindings []ToolHeaderBinding
	seen := make(map[string]struct{})
	var problem string

	var visit func(schema any, path []string, depth int)
	visit = func(schema any, path []string, depth int) {
		if problem != "" || depth > maxSchemaDepth {
			return
		}
		if arr, ok := schema.([]any); ok {
			for _, item := range arr {
				visit(item, nil, depth+1)
			}
			return
		}
		obj, ok := schema.(map[string]any)
		if !ok {
			return
		}
		if rawHeader, has := obj[headerAnnotation]; has {
			if path == nil {
				problem = headerAnnotation + " outside of nested properties"
				return
			}
			header, reason := readHeaderAnnotation(obj, rawHeader, seen)
			if reason != "" {
				problem = reason
				return
			}
			seen[strings.ToLower(header)] = struct{}{}
			pathCopy := append([]string(nil), path...)
			bindings = append(bindings, ToolHeaderBinding{Path: pathCopy, Header: header})
		}
		// Sort keys for deterministic error reporting in Go maps.
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, key := range keys {
			value := obj[key]
			if key == "properties" && path != nil {
				if props, ok := value.(map[string]any); ok {
					propNames := make([]string, 0, len(props))
					for name := range props {
						propNames = append(propNames, name)
					}
					slices.Sort(propNames)
					for _, name := range propNames {
						next := append(append([]string(nil), path...), name)
						visit(props[name], next, depth+1)
					}
				}
			} else if key != headerAnnotation && !slices.Contains(schemaDataKeywords, key) {
				visit(value, nil, depth+1)
			}
		}
	}

	if props, ok := rootObj["properties"].(map[string]any); ok {
		propNames := make([]string, 0, len(props))
		for name := range props {
			propNames = append(propNames, name)
		}
		slices.Sort(propNames)
		for _, name := range propNames {
			visit(props[name], []string{name}, 1)
		}
	}
	rootKeys := make([]string, 0, len(rootObj))
	for k := range rootObj {
		rootKeys = append(rootKeys, k)
	}
	slices.Sort(rootKeys)
	for _, key := range rootKeys {
		if key == headerAnnotation {
			if problem == "" {
				problem = headerAnnotation + " on the schema root"
			}
		} else if key != "properties" && !slices.Contains(schemaDataKeywords, key) {
			visit(rootObj[key], nil, 1)
		}
	}
	if problem != "" {
		return ToolHeaderBindingsResult{Valid: false, Reason: problem}
	}
	return ToolHeaderBindingsResult{Valid: true, Bindings: bindings}
}

func readHeaderAnnotation(schema map[string]any, rawHeader any, seen map[string]struct{}) (string, string) {
	header, ok := rawHeader.(string)
	if !ok || header == "" {
		return "", headerAnnotation + " must be a non-empty string"
	}
	if !isHeaderToken(header) {
		return "", fmt.Sprintf(`%s "%s" is not a valid header name`, headerAnnotation, header)
	}
	if _, exists := seen[strings.ToLower(header)]; exists {
		return "", fmt.Sprintf(`%s "%s" is not unique`, headerAnnotation, header)
	}
	var types []any
	if arr, ok := schema["type"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && s == "null" {
				continue
			}
			types = append(types, item)
		}
	} else {
		types = []any{schema["type"]}
	}
	if len(types) != 1 {
		return "", fmt.Sprintf(`%s "%s" must be on a string, integer, or boolean property`, headerAnnotation, header)
	}
	typ, ok := types[0].(string)
	if !ok || !slices.Contains(primitiveHeaderTypes, typ) {
		return "", fmt.Sprintf(`%s "%s" must be on a string, integer, or boolean property`, headerAnnotation, header)
	}
	return header, ""
}

// ToolParamHeaders computes `Mcp-Param-*` headers for a tool call. Arguments that are absent, null, or not primitive get no header.
func ToolParamHeaders(bindings []ToolHeaderBinding, args any) map[string]string {
	if len(bindings) == 0 || args == nil {
		return nil
	}
	var root map[string]any
	switch v := args.(type) {
	case map[string]any:
		root = v
	default:
		raw, err := json.Marshal(args)
		if err != nil {
			return nil
		}
		val, err := decodeRawJSONValue(raw) //perf:ok cold MCP tool-call argument normalization for _meta header bindings
		if err != nil {
			return nil
		}
		root, _ = val.(map[string]any)
	}
	if root == nil {
		return nil
	}
	headers := make(map[string]string, len(bindings))
	for _, b := range bindings {
		var cur any = root
		for _, key := range b.Path {
			obj, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = obj[key]
		}
		if encoded, ok := paramHeaderValue(cur); ok {
			headers["Mcp-Param-"+b.Header] = encoded
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func paramHeaderValue(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return EncodeHeaderValue(v), true
	case bool:
		return strconv.FormatBool(v), true
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v {
			return strconv.FormatFloat(v, 'f', 0, 64), true
		}
		return "", false
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case json.Number:
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			return strconv.FormatFloat(f, 'f', 0, 64), true
		}
		return "", false
	default:
		return "", false
	}
}

func decodeRawJSONValue(raw json.RawMessage) (any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		out := make(map[string]any, len(obj))
		for k, v := range obj {
			val, err := decodeRawJSONValue(v)
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		return out, nil
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, err
		}
		out := make([]any, len(arr))
		for i, v := range arr {
			val, err := decodeRawJSONValue(v)
			if err != nil {
				return nil, err
			}
			out[i] = val
		}
		return out, nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return s, nil
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		return b, nil
	case 'n':
		var n struct{}
		if trimmed != "null" {
			return nil, json.Unmarshal(raw, &n)
		}
		return nil, nil
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		return f, nil
	}
}
