package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

var errAmbiguousJSON = errors.New("expected one unambiguous JSON value")

// canonicalArguments snapshots the decoded value once. The schema checker
// uses that value, and both preview and invocation receive its encoding.
func canonicalArguments(raw []byte) (any, string, error) {
	if !utf8.Valid(raw) {
		return nil, "", errAmbiguousJSON
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readArgumentValue(decoder)
	if err != nil {
		return nil, "", errAmbiguousJSON
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, "", errAmbiguousJSON
	}
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, "", errAmbiguousJSON
	}
	canonicalBytes := bytes.TrimSuffix(canonical.Bytes(), []byte("\n"))
	return value, string(canonicalBytes), nil
}

func readArgumentValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			token, err := decoder.Token()
			key, isKey := token.(string)
			if err != nil || !isKey {
				return nil, errAmbiguousJSON
			}
			if _, exists := object[key]; exists {
				return nil, errAmbiguousJSON
			}
			value, err := readArgumentValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		return object, closeArguments(decoder, '}')
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			value, err := readArgumentValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		return array, closeArguments(decoder, ']')
	default:
		if _, delimiter := token.(json.Delim); delimiter {
			return nil, errAmbiguousJSON
		}
		return token, nil
	}
}

func closeArguments(decoder *json.Decoder, want json.Delim) error {
	if token, err := decoder.Token(); err != nil || token != want {
		return errAmbiguousJSON
	}
	return nil
}
