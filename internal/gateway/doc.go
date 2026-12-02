// Package gateway is the part of Hatchyard an AI client talks to. It serves
// the MCP endpoint, checks the bearer key on every request, applies the
// permissions granted to that key, records every call in the audit log, and
// keeps the installed tools' tokens encrypted at rest so they never leave the
// gateway. It knows nothing about any particular tool; the adapters in
// internal/tools register their MCP tools with it.
package gateway
