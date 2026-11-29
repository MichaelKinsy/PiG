### Fixed

- MCP OAuth discovery and RFC 9207 callback validation now accept Microsoft Entra ID's documented multi-tenant v2.0 issuer templates (`/{tenantid}/v2.0` and the `/consumers/v2.0` consumer GUID) on `https://login.microsoftonline.com`, fixing sign-in against Work IQ, Fabric, and Azure MCP servers while keeping strict issuer validation everywhere else (D662). <!-- fix: ef0f081809 --> <!-- cause: mcp/oauth/discovery.go and mcp/oauth/flow.go enforced literal issuer equality without allowing Entra's documented multi-tenant v2.0 template and concrete tenant GUID callback issuer -->

### Added

- `pig mcp add` now accepts `--oauth-auth-server-metadata-url <url>` and `--oauth-scope <scope>` on HTTP servers to populate the existing `oauth.authServerMetadataUrl` and `oauth.scope` fields in `mcp.json` (D663).
