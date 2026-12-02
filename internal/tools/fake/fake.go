// Package fake is a bundle with no tool behind it: two in-process tools used by
// the gateway's tests and by the demo, so a gateway can be tried before any real
// bundle is installed.
package fake

import (
	"encoding/json"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Bundle returns the fake bundle: fake.echo (scope read) returns its arguments;
// fake.upper (scope write) returns them upper-cased.
func Bundle() gateway.Bundle {
	schema := json.RawMessage(`{"type":"object","properties":{"say":{"type":"string","description":"Anything you like"}}}`)
	return gateway.Bundle{
		Name: "fake",
		Tools: []gateway.Tool{
			{Name: "fake.echo", Description: "Returns what you send, unchanged. For trying the gateway.", InputSchema: schema,
				Handler: func(_ gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					if len(args) == 0 {
						return json.RawMessage(`{}`), nil
					}
					return args, nil
				}},
			{Name: "fake.upper", Description: "Returns what you send, upper-cased. For trying write grants.", InputSchema: schema,
				Handler: func(_ gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					if len(args) == 0 {
						return json.RawMessage(`{}`), nil
					}
					return json.RawMessage(strings.ToUpper(string(args))), nil
				}},
		},
		Scopes: map[string][]string{
			"read":  {"fake.echo"},
			"write": {"fake.echo", "fake.upper"},
		},
	}
}
