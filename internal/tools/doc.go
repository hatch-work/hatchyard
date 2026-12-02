// Package tools holds one adapter per tool: how its API becomes MCP tools the
// gateway exposes. Where the tool publishes an OpenAPI description, as Gitea
// does, the adapter is generated from it with an allowlist of operations; the
// rest is written by hand. Each adapter also declares the permission scopes
// (read, write, admin) a client key can be granted for that tool.
package tools
