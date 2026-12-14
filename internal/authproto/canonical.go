package authproto

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// CanonicalProtocolJSON encodes the ASCII string and safe integer subset of
// RFC 8785 used by the broker messages. It deliberately rejects other types.
func CanonicalProtocolJSON(message any) ([]byte, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, ErrRequest
	}
	defer clear(raw)
	var object map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&object); err != nil || object == nil || !canonicalValues(object) {
		return nil, ErrRequest
	}
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(object); err != nil {
		return nil, ErrRequest
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func canonicalValues(object map[string]any) bool {
	for key, item := range object {
		if !protocolASCII(key) {
			return false
		}
		switch v := item.(type) {
		case string:
			if !protocolASCII(v) {
				return false
			}
		case json.Number:
			n, err := strconv.ParseInt(v.String(), 10, 64)
			const maxSafeInteger = 1<<53 - 1
			if err != nil || n < -maxSafeInteger || n > maxSafeInteger || strconv.FormatInt(n, 10) != v.String() {
				return false
			}
		case bool, nil:
		case map[string]any:
			if !canonicalValues(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func protocolASCII(value string) bool {
	for i := range len(value) {
		if value[i] < 32 || value[i] > 126 {
			return false
		}
	}
	return true
}

func DecodeCanonicalProtocol(data []byte, out any) error {
	if err := Decode(data, out); err != nil {
		return err
	}
	expected, err := CanonicalProtocolJSON(out)
	defer clear(expected)
	if err != nil || !bytes.Equal(data, expected) {
		return ErrRequest
	}
	return nil
}
