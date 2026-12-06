export const LATEST_PROTOCOL_VERSION = "2025-11-25";
/**
 * Versions the client accepts from a server. Servers that do not support the requested version answer
 * with their own latest one, so older versions stay accepted for servers built on older SDKs.
 */
export const SUPPORTED_PROTOCOL_VERSIONS = [LATEST_PROTOCOL_VERSION, "2025-06-18", "2025-03-26", "2024-11-05"];
/**
 * The stateless protocol revision: no `initialize` handshake and no session; every request carries the
 * protocol version and the client's info and capabilities in `_meta`.
 */
export const STATELESS_PROTOCOL_VERSION = "2026-07-28";
//# sourceMappingURL=types.js.map