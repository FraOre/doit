package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// ValidationError reports an input problem with a field path.
type ValidationError struct {
	Path   string
	Reason string
}

func (e *ValidationError) Error() string {
	if e.Path == "" {
		return e.Reason
	}
	return e.Path + ": " + e.Reason
}

func fail(path, reason string) *ValidationError {
	return &ValidationError{Path: path, Reason: reason}
}

// decodeTop decodes a single top-level JSON value and rejects trailing data.
func decodeTop(data []byte, what string) (json.RawMessage, error) {
	if !utf8.Valid(data) {
		return nil, fail("", what+" is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		if err == io.EOF {
			return nil, fail("", what+" is empty or malformed")
		}
		return nil, fail("", what+" is malformed: "+shortJSONErr(err))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fail("", what+" has trailing JSON content")
		}
		return nil, fail("", what+" is malformed: "+shortJSONErr(err))
	}
	if len(bytes.TrimSpace(v)) == 0 {
		return nil, fail("", what+" is empty")
	}
	return v, nil
}

func shortJSONErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// objectFields decodes an object value, rejecting duplicates and non-objects.
func objectFields(raw json.RawMessage, path string) (map[string]json.RawMessage, []string, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, nil, fail(path, "must not be null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, fail(path, "must be an object")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return nil, nil, fail(path, "must be an object")
	}
	fields := make(map[string]json.RawMessage)
	var order []string
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, nil, fail(path, "malformed object")
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, nil, fail(path, "malformed object key")
		}
		if _, exists := fields[key]; exists {
			return nil, nil, fail(joinPath(path, key), "duplicate key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, fail(joinPath(path, key), "malformed value: "+shortJSONErr(err))
		}
		fields[key] = v
		order = append(order, key)
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, fail(path, "malformed object")
	}
	// Ensure no trailing bytes inside this raw value.
	if dec.More() {
		return nil, nil, fail(path, "malformed object")
	}
	return fields, order, nil
}

// arrayElements decodes an array value.
func arrayElements(raw json.RawMessage, path string) ([]json.RawMessage, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, fail(path, "must not be null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fail(path, "must be an array")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return nil, fail(path, "must be an array")
	}
	var out []json.RawMessage
	for dec.More() {
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fail(path, "malformed array element: "+shortJSONErr(err))
		}
		out = append(out, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, fail(path, "malformed array")
	}
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, nil
}

func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// expectString decodes a JSON string, rejecting other types and NUL bytes.
func expectString(raw json.RawMessage, path string) (string, error) {
	if isNull(raw) {
		return "", fail(path, "must not be null")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fail(path, "must be a string")
	}
	if !utf8.ValidString(s) {
		return "", fail(path, "is not valid UTF-8")
	}
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return "", fail(path, "must not contain NUL")
		}
	}
	return s, nil
}

// expectInt decodes a JSON integer exactly (no floats, no exponents with fractions).
func expectInt(raw json.RawMessage, path string) (int64, error) {
	if isNull(raw) {
		return 0, fail(path, "must not be null")
	}
	trim := string(bytes.TrimSpace(raw))
	if trim == "" {
		return 0, fail(path, "must be an integer")
	}
	// Must look like an integer literal.
	p := trim
	if p[0] == '-' || p[0] == '+' {
		p = p[1:]
	}
	if p == "" {
		return 0, fail(path, "must be an integer")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, fail(path, "must be an integer")
		}
	}
	var n json.Number = json.Number(trim)
	i64, err := n.Int64()
	if err != nil {
		return 0, fail(path, "must be an integer")
	}
	return i64, nil
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

func indexPath(base string, i int) string {
	return fmt.Sprintf("%s[%d]", base, i)
}
