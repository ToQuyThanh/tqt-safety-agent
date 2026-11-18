// Package jsonx encodes JSON the way the result files always looked: UTF-8 kept as is
// (no \u escapes, no HTML escaping), two-space indent.
package jsonx

import (
	"bytes"
	"encoding/json"
)

// Indent encodes v with a two-space indent (no trailing newline).
func Indent(v any) ([]byte, error) { return encode(v, "  ") }

// Compact encodes v on one line (no trailing newline).
func Compact(v any) ([]byte, error) { return encode(v, "") }

func encode(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MustIndent is Indent for values that always encode (maps of plain data).
func MustIndent(v any) string {
	b, err := Indent(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
