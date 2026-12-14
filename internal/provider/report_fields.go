package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Inspect wire keys before unmarshalling a struct. Go otherwise accepts case
// variants and lets a later occurrence overwrite the original classification.
func requiredReportFields(contents []byte, location string, required ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("%s must be an object", location)
	}
	fields := make(map[string]json.RawMessage, len(required))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		field, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("%s contains unknown field %q", location, field)
		}
		for _, name := range required {
			if field != name && strings.EqualFold(field, name) {
				return nil, fmt.Errorf("%s requires exact field name %q, got %q", location, name, field)
			}
		}
		if _, found := fields[field]; found {
			return nil, fmt.Errorf("%s contains duplicate field %q", location, field)
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, err
		}
		fields[field] = raw
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, fmt.Errorf("%s has an invalid object boundary", location)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s has trailing content", location)
	}
	for _, field := range required {
		if _, found := fields[field]; !found {
			return nil, fmt.Errorf("%s is missing required field %q", location, field)
		}
	}
	return fields, nil
}
