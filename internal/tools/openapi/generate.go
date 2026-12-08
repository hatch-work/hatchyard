package openapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"
)

// Param names one input of an operation. In is path, query or body.
type Param struct {
	Name string `json:"name"`
	In   string `json:"in"`
}

// Operation is one generated tool definition.
type Operation struct {
	ID, Name, Description string // Name = SnakeCase(ID), no bundle prefix
	Method, Path          string
	Params                []Param
	InputSchema           json.RawMessage
}

const maxDescription = 500

// Generate builds tool definitions for the included operationIds, in include order.
func Generate(doc []byte, include []string) ([]Operation, error) {
	d, err := load(doc)
	if err != nil {
		return nil, err
	}
	type found struct {
		method, path string
		op           *openapi3.Operation
		item         *openapi3.PathItem
	}
	index := map[string]found{}
	dups := map[string]bool{}
	if d.Paths != nil {
		paths := d.Paths.Map()
		for _, path := range slices.Sorted(maps.Keys(paths)) {
			item := paths[path]
			ops := item.Operations()
			for _, method := range slices.Sorted(maps.Keys(ops)) {
				op := ops[method]
				if op.OperationID == "" {
					continue
				}
				if _, ok := index[op.OperationID]; ok {
					dups[op.OperationID] = true
					continue
				}
				index[op.OperationID] = found{method, path, op, item}
			}
		}
	}
	out := make([]Operation, 0, len(include))
	for _, id := range include {
		f, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("operation %q is not in the OpenAPI document", id)
		}
		if dups[id] {
			return nil, fmt.Errorf("operationId %q appears more than once in the OpenAPI document", id)
		}
		// Calls go to the base URL followed by this path, so a path that does
		// not start with "/" ("{host}") would let an argument change the host.
		if !strings.HasPrefix(f.path, "/") {
			return nil, fmt.Errorf("operation %q has the path %q, which does not start with /", id, f.path)
		}
		o, err := build(d, id, f.method, f.path, f.op, f.item)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func load(doc []byte) (*openapi3.T, error) {
	var probe struct {
		Swagger string `json:"swagger"`
	}
	_ = json.Unmarshal(doc, &probe)
	if strings.HasPrefix(probe.Swagger, "2") {
		var v2 openapi2.T
		if err := json.Unmarshal(doc, &v2); err != nil {
			return nil, fmt.Errorf("parse swagger document: %w", err)
		}
		v3, err := openapi2conv.ToV3(&v2)
		if err != nil {
			return nil, fmt.Errorf("convert swagger document: %w", err)
		}
		return v3, nil
	}
	l := openapi3.NewLoader()
	d, err := l.LoadFromData(doc)
	if err != nil {
		return nil, fmt.Errorf("parse OpenAPI document: %w", err)
	}
	return d, nil
}

func build(d *openapi3.T, id, method, path string, op *openapi3.Operation, item *openapi3.PathItem) (Operation, error) {
	props := map[string]any{}
	var required []string
	var params []Param
	defs := map[string]any{}

	// Path-level parameters first, overridden by operation-level ones.
	var all []*openapi3.Parameter
	idx := map[string]int{}
	add := func(refs openapi3.Parameters) {
		for _, pr := range refs {
			if pr == nil || pr.Value == nil {
				continue
			}
			p := pr.Value
			key := p.In + ":" + p.Name
			if i, ok := idx[key]; ok {
				all[i] = p
				continue
			}
			idx[key] = len(all)
			all = append(all, p)
		}
	}
	add(item.Parameters)
	add(op.Parameters)

	for _, p := range all {
		if p.In != "path" && p.In != "query" {
			continue // header and cookie params are ignored
		}
		prop := map[string]any{}
		if p.Schema != nil {
			m, err := schemaMap(d, p.Schema, defs)
			if err != nil {
				return Operation{}, fmt.Errorf("operation %q: %w", id, err)
			}
			prop = m
		}
		if p.Description != "" {
			prop["description"] = p.Description
		}
		props[p.Name] = prop
		params = append(params, Param{p.Name, p.In})
		if p.Required || p.In == "path" {
			required = append(required, p.Name)
		}
	}

	if rb := op.RequestBody; rb != nil && rb.Value != nil && len(rb.Value.Content) > 0 {
		var mt *openapi3.MediaType
		if m := rb.Value.Content.Get("application/json"); m != nil {
			mt = m
		} else {
			for _, ct := range slices.Sorted(maps.Keys(rb.Value.Content)) {
				if strings.Contains(ct, "json") {
					mt = rb.Value.Content[ct]
					break
				}
			}
		}
		if mt == nil {
			for ct := range rb.Value.Content {
				if strings.HasPrefix(ct, "multipart/") {
					return Operation{}, fmt.Errorf("operation %q uses file upload, which is not supported; remove it from include", id)
				}
			}
			return Operation{}, fmt.Errorf("operation %q does not accept a JSON body, which is not supported; remove it from include", id)
		}
		if _, clash := props["body"]; clash {
			return Operation{}, fmt.Errorf("operation %q has a parameter named \"body\", which clashes with the request body", id)
		}
		body := map[string]any{}
		if mt.Schema != nil {
			m, err := schemaMap(d, mt.Schema, defs)
			if err != nil {
				return Operation{}, fmt.Errorf("operation %q: %w", id, err)
			}
			body = m
		}
		props["body"] = body
		params = append(params, Param{"body", "body"})
		if rb.Value.Required {
			required = append(required, "body")
		}
	}

	if required == nil {
		required = []string{}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
	if len(defs) > 0 {
		schema["$defs"] = defs
	}
	raw, err := marshal(schema)
	if err != nil {
		return Operation{}, err
	}
	desc := op.Summary
	if desc == "" {
		desc = op.Description
	}
	if r := []rune(desc); len(r) > maxDescription {
		desc = string(r[:maxDescription])
	}
	return Operation{
		ID: id, Name: SnakeCase(id), Description: desc,
		Method: method, Path: path, Params: params, InputSchema: raw,
	}, nil
}

// schemaMap renders a schema as a generic map, rewriting component $refs to
// #/$defs/ and collecting every referenced component (transitively) in defs.
func schemaMap(d *openapi3.T, s *openapi3.SchemaRef, defs map[string]any) (map[string]any, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	v, err = rewrite(d, v, defs)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}
	return m, nil
}

const refPrefix = "#/components/schemas/"

func rewrite(d *openapi3.T, v any, defs map[string]any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "$ref" {
				ref, _ := child.(string)
				name, ok := strings.CutPrefix(ref, refPrefix)
				if !ok {
					return nil, fmt.Errorf("unsupported $ref %q", ref)
				}
				x[k] = "#/$defs/" + name
				if _, seen := defs[name]; !seen {
					var comp *openapi3.SchemaRef
					if d.Components != nil {
						comp = d.Components.Schemas[name]
					}
					if comp == nil {
						return nil, fmt.Errorf("$ref %q not found", ref)
					}
					defs[name] = nil // reserve to stop cycles
					cm, err := schemaMap(d, &openapi3.SchemaRef{Value: comp.Value}, defs)
					if err != nil {
						return nil, err
					}
					defs[name] = cm
				}
				continue
			}
			nc, err := rewrite(d, child, defs)
			if err != nil {
				return nil, err
			}
			x[k] = nc
		}
	case []any:
		for i, child := range x {
			nc, err := rewrite(d, child, defs)
			if err != nil {
				return nil, err
			}
			x[i] = nc
		}
	}
	return v, nil
}

func marshal(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // map keys are sorted by encoding/json
		return nil, err
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}
