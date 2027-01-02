package freequota

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Reject duplicate keys instead of allowing the validator and upstream parser to
// disagree about a model, tool or output limit. The depth/body limits bound work.
func decodeRequest(body []byte) (map[string]any, error) {
	if len(body) == 0 || len(body) > 16*1024*1024 {
		return nil, fmt.Errorf("free-only request body is empty or exceeds 16 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	v, err := readValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing or invalid JSON")
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("request must be a JSON object")
	}
	return root, nil
}
func readValue(d *json.Decoder, depth int) (any, error) {
	if depth > 128 {
		return nil, fmt.Errorf("JSON nesting exceeds free-only limit")
	}
	token, err := d.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid request JSON")
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		return token, nil
	}
	switch delimiter {
	case '{':
		m := map[string]any{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, fmt.Errorf("invalid object key")
			}
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("invalid object key")
			}
			if _, duplicate := m[name]; duplicate {
				return nil, fmt.Errorf("duplicate JSON key: %s", name)
			}
			value, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			m[name] = value
		}
		end, err := d.Token()
		if err != nil || end != json.Delim('}') {
			return nil, fmt.Errorf("invalid object ending")
		}
		return m, nil
	case '[':
		a := []any{}
		for d.More() {
			v, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		end, err := d.Token()
		if err != nil || end != json.Delim(']') {
			return nil, fmt.Errorf("invalid array ending")
		}
		return a, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter")
	}
}
