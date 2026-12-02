// Package openapi turns an OpenAPI or Swagger document and an allowlist of
// operationIds into deterministic MCP tool definitions.
package openapi

import (
	"strings"
	"unicode"
)

// SnakeCase converts a camelCase operationId to snake_case, treating runs of
// capitals (HTTPS, ID) as one word.
func SnakeCase(op string) string {
	r := []rune(op)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) && i > 0 {
			prev := r[i-1]
			nextLower := i+1 < len(r) && unicode.IsLower(r[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}
