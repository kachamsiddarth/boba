package tools

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type offlineLoader struct{}

func (offlineLoader) Load(string) (any, error) {
	return nil, errors.New("external schema resources are disabled")
}

func compileSchema(raw json.RawMessage) (func(any) error, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	object, ok := doc.(map[string]any)
	if err != nil || !ok || !json.Valid(raw) || object["type"] != "object" {
		return nil, errors.New("tool schema must be a valid JSON Schema object with type object")
	}
	const draft = "https://json-schema.org/draft/2020-12/schema"
	if version, present := object["$schema"]; present && version != draft {
		return nil, errors.New("tool schema must use JSON Schema Draft 2020-12")
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(offlineLoader{})
	const resource = "https://boba.invalid/tool.schema.json"
	if err := compiler.AddResource(resource, doc); err != nil {
		return nil, errors.New("could not load tool schema")
	}
	schema, err := compiler.Compile(resource)
	if err != nil {
		return nil, errors.New("invalid tool schema or unresolved schema reference")
	}
	return schema.Validate, nil
}
