package configschema

// Ports packages/mcp/src/config-schema.ts and packages/coding-agent/src/core/mcp-config-schema.ts
// (Pi 9171697c0d, #12706): JSON Schema for mcp.json (https://pi.dev/schemas/mcp.schema.json).

const mcpLoopbackURL = `(localhost|127\.0\.0\.1|\[::1\])`

func piLit(value any, opts ...Opt) *Schema {
	return withOpts(node(Opt{"const", value}), opts)
}

func piClosedObject(props []Prop, opts ...Opt) *Schema {
	properties := &Schema{}
	var required []any
	for _, p := range props {
		properties.kv = append(properties.kv, Opt{p.Name, p.Schema})
		if !p.Optional {
			required = append(required, p.Name)
		}
	}
	s := node(Opt{"type", "object"}, Opt{"properties", properties})
	if required != nil {
		s.kv = append(s.kv, Opt{"required", required})
	}
	s.kv = append(s.kv, Opt{"additionalProperties", false})
	return withOpts(s, opts)
}

func piMap(value *Schema, opts ...Opt) *Schema {
	return withOpts(node(Opt{"type", "object"}, Opt{"additionalProperties", value}), opts)
}

func mcpExposureSchema(opts ...Opt) *Schema {
	return Union([]*Schema{
		piLit("codemode", D("Callable from codemode scripts, but not declared to the model (default).")),
		piLit("deferred", D("Not declared to the model until tool_search loads it; then called directly.")),
		piLit("direct", D("Declared to the model like a built-in tool.")),
		piLit("hidden", D("Registered but unreachable.")),
		piLit("codemode-deferred", Opt{"deprecated", true}, D(`Alias for "codemode".`)),
	}, opts...)
}

func mcpToolExposureField() Prop {
	return Optional("toolExposure", piMap(
		mcpExposureSchema(D("How tools reach the model.")),
		D(`Exposure of single tools, overriding `+"`exposure`"+`. Keys are tool names as the server offers them, or patterns where `+"`*`"+` matches any characters. An exact name wins over patterns; among patterns, the first match wins. hidden removes tools, so "exposure": "hidden" with overrides for a few tools exposes only those.`),
	))
}

func mcpSharedServerFields() []Prop {
	return []Prop{
		Optional("description", String(D("What the server offers, in a sentence. Lists the server in the system prompt, ranks its tools in tool search, and is returned by codemode's describeNamespace()."))),
		Optional("enabled", Boolean(D("Set to false to keep the entry without connecting."), Default(true))),
		Optional("timeout", Number(Opt{"exclusiveMinimum", 0}, D("Per-request timeout in seconds. Progress notifications from the server reset it."), Default(60))),
		Optional("protocol", Union([]*Schema{
			piLit("auto", D("initialize, and the stateless revision only for servers that reject it (default).")),
			piLit("2026-07-28", D("Only the stateless revision, also for servers that speak both.")),
		}, D("MCP protocol revision to use."), Default("auto"))),
		Optional("exposure", mcpExposureSchema(D("How the server's tools reach the model."), Default("codemode"))),
		mcpToolExposureField(),
	}
}

// McpExposureSchema builds the McpExposure $def schema.
func McpExposureSchema() *Schema {
	return mcpExposureSchema(D("How tools reach the model."))
}

// McpOAuthSchema builds the McpOAuth $def schema.
func McpOAuthSchema() *Schema {
	return piClosedObject([]Prop{
		Optional("clientId", String(D("Pre-registered client id. Without it, the application registers a client with the authorization server."))),
		Optional("clientSecret", String(D("May reference environment variables (${NAME}) or run a command (!cmd)."))),
		Optional("callbackPort", Integer(Opt{"minimum", 1}, Opt{"maximum", 65535}, D("Port of the loopback callback server, for clients registered with a fixed redirect URI. Without callbackUrl, the redirect URI is http://127.0.0.1:<port>/callback."))),
		Optional("callbackUrl", String(Opt{"pattern", `^http://` + mcpLoopbackURL + `(:[0-9]+)?(/[^?#]*)?$`}, D("Redirect URI registered for clientId: an http URI on localhost, 127.0.0.1, or [::1] without query or fragment. Without a port, the callback server listens on callbackPort or a free port, which is added to the URI; when both name a port, they must match."))),
		Optional("scope", String(D("Scopes to request, separated by spaces. Default: the scopes the server advertises."))),
		Optional("clientName", String(Opt{"pattern", `\S`}, D("client_name sent with dynamic client registration, for servers that only accept known clients. Default: pi."))),
		Optional("clientRegistration", Union([]*Schema{
			piLit("auto", D("The application's Client ID Metadata Document when the authorization server supports them for public clients, otherwise dynamic client registration (default).")),
			piLit("dcr", D("Always dynamic client registration.")),
			piLit("cimd", D("Always the Client ID Metadata Document; sign-in fails without support. Cannot be combined with clientId or clientName.")),
		}, D("How pi identifies itself without clientId. auto (default): pi's Client ID Metadata Document on pi.dev when the authorization server supports it, otherwise dynamic client registration; with clientName or a callbackUrl other than /callback on localhost or 127.0.0.1, always dynamic client registration. dcr: always dynamic client registration. cimd: always the document; cannot be combined with clientId or clientName, and callbackUrl must be /callback on localhost or 127.0.0.1."))),
		Optional("authServerMetadataUrl", String(Opt{"pattern", `^(https://\S|http://` + mcpLoopbackURL + `([:/]|$))`}, D("Authorization server metadata document (RFC 8414 or OpenID Connect discovery) to use instead of discovery through the server, for servers that advertise a wrong authorization server or none. The document is trusted as configured. Must use https, except on loopback hosts."))),
	}, D("OAuth client settings for servers that do not support dynamic client registration."))
}

// McpConfigSchema builds the top-level mcp.json JSON Schema.
func McpConfigSchema() *Schema {
	stdioProps := append([]Prop{
		Optional("type", piLit("stdio")),
		P("command", String(D("One executable, not a shell command string; its arguments go in args. A leading ~/ names the home directory."))),
		Optional("args", Array(String(), D("Arguments passed to command."))),
		Optional("env", piMap(String(), D("Added to the server's environment. Values may reference environment variables (${NAME}) or run a command (!cmd)."))),
		Optional("cwd", String(D("Relative paths resolve against the session working directory."))),
	}, mcpSharedServerFields()...)
	stdioEntry := piClosedObject(stdioProps, D("A server started as a local program that speaks MCP over stdin and stdout."))

	httpProps := append([]Prop{
		Optional("type", Union([]*Schema{piLit("http"), piLit("streamable-http")})),
		P("url", String(Opt{"pattern", `^https?://\S`}, D("Streamable HTTP endpoint. The legacy SSE transport is not supported."))),
		Optional("headers", piMap(String(), D("Sent with every request. Values may reference environment variables (${NAME}) or run a command (!cmd)."))),
		Optional("oauth", McpOAuthSchema()),
		Optional("auth", piClosedObject([]Prop{
			P("provider", String(Opt{"minLength", 1}, D("A provider name, as used with /login."))),
		}, D("Send the credential of a pi provider instead of using OAuth. Allowed only in the user-level mcp.json, and requires an https url except on loopback hosts, since the credential is sent to url."))),
	}, mcpSharedServerFields()...)
	httpEntry := piClosedObject(httpProps, D("A server reached over streamable HTTP."))

	overrideEntry := piClosedObject([]Prop{
		Optional("enabled", Boolean(D("Overrides the user-level server's enabled state."))),
		Optional("exposure", mcpExposureSchema(D("Overrides the user-level server's exposure."))),
		mcpToolExposureField(),
	}, D("A project entry without command, url, or type: overrides only enabled, exposure, and toolExposure of the user-level server with the same name and keeps the rest. Only valid in a project mcp.json."))

	entryUnion := Union([]*Schema{stdioEntry, httpEntry, overrideEntry})
	mcpServers := node(
		Opt{"type", "object"},
		Opt{"patternProperties", node(Opt{"^[A-Za-z0-9_-]+$", entryUnion})},
		Opt{"additionalProperties", false},
		D("Servers by name. Names may contain only letters, digits, _, and -; names that differ only in - and _ count as the same server."),
	)

	return piClosedObject([]Prop{
		Optional("$schema", String()),
		Optional("mcpServers", mcpServers),
		Optional("autoEnableCodemode", Boolean(Default(true), D("Activate the codemode tool when a server with codemode exposure connects. A project value overrides the user-level one."))),
	}, Opt{"title", "Pi MCP Servers"}, D("MCP server configuration for the pi coding agent (mcp.json)."))
}

func mcpArtifact() Artifact {
	return Artifact{
		Path:   "schemas/mcp.schema.json",
		Schema: McpConfigSchema(),
		Definitions: []Definition{
			{"McpExposure", McpExposureSchema()},
			{"McpOAuth", McpOAuthSchema()},
		},
	}
}
