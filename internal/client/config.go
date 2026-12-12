package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"clivm/internal/protocol"
)

func ParseRecipe(data []byte) (protocol.EnvironmentRecipe, error) {
	var r protocol.EnvironmentRecipe
	err := decodeConfig(data, &r)
	return r, err
}

func ParseBatch(data []byte) (protocol.BatchRequest, error) {
	b := protocol.BatchRequest{FailFast: true}
	if err := decodeConfig(data, &b); err != nil {
		return b, err
	}
	if len(b.Steps) == 0 {
		return b, fmt.Errorf("batch requires steps")
	}
	for i, s := range b.Steps {
		if s.Action == nil && s.Expect == nil {
			return b, fmt.Errorf("step %d requires action or expect", i+1)
		}
		if s.Action != nil && s.Action.Kind == "" || s.Expect != nil && s.Expect.Kind == "" {
			return b, fmt.Errorf("missing kind at step %d", i+1)
		}
	}
	return b, nil
}

// The YAML subset supports block maps and lists, flow collections and
// single-line scalars. Use JSON for arbitrary nested or escaped values.
func decodeConfig(data []byte, out any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return fmt.Errorf("empty configuration")
	}
	if !json.Valid(data) {
		var lines []line
		for n, raw := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimLeft(raw, " ")
			indent := len(raw) - len(trimmed)
			if strings.HasPrefix(trimmed, "\t") {
				return fmt.Errorf("line %d: indent with spaces", n+1)
			}
			t, _, _ := splitYAML(trimmed, '#')
			t = strings.TrimSpace(t)
			if t == "" || t == "---" || t == "..." {
				continue
			}
			if strings.HasPrefix(t, "- ") {
				lines = append(lines, line{n + 1, indent, "-"})
				rest := strings.TrimLeft(t[1:], " ")
				indent += len(t) - len(rest)
				t = rest
			}
			lines = append(lines, line{n + 1, indent, t})
		}
		if len(lines) == 0 {
			return fmt.Errorf("empty configuration")
		}
		y := yamlReader{lines}
		v, err := y.block("", 0)
		if err != nil {
			return err
		}
		if len(y.lines) > 0 {
			return fmt.Errorf("line %d: unexpected indentation", y.lines[0].number)
		}
		data, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	if _, ok := out.(*protocol.BatchRequest); ok && data[0] == '[' {
		data = append(append([]byte(`{"steps":`), data...), '}')
	}
	if data[0] != '{' {
		return fmt.Errorf("expected mapping")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}

type line struct {
	number, indent int
	text           string
}
type yamlReader struct{ lines []line }

func (y *yamlReader) block(field string, depth int) (any, error) {
	if depth > 64 {
		return nil, fmt.Errorf("YAML nesting too deep")
	}
	first := y.lines[0]
	list := first.text == "-"
	var items []any
	fields := map[string]any{}
	for len(y.lines) > 0 {
		l := y.lines[0]
		if l.indent != first.indent || (l.text == "-") != list {
			break
		}
		y.lines = y.lines[1:]
		key, value := field, ""
		if !list {
			k, v, ok := splitYAML(l.text, ':')
			if !ok {
				if len(fields) != 0 {
					return nil, fmt.Errorf("line %d: expected key", l.number)
				}
				return scalar(field, l.text, depth)
			}
			var err error
			key, err = unquote(strings.TrimSpace(k))
			if err != nil || key == "" {
				return nil, fmt.Errorf("line %d: invalid key", l.number)
			}
			if _, exists := fields[key]; exists {
				return nil, fmt.Errorf("line %d: duplicate %s", l.number, key)
			}
			value = strings.TrimSpace(v)
		}
		var v any
		var err error
		if value != "" {
			v, err = scalar(key, value, depth)
		} else if len(y.lines) > 0 && (y.lines[0].indent > l.indent || (!list && y.lines[0].indent == l.indent && y.lines[0].text == "-")) {
			v, err = y.block(key, depth+1)
		} else {
			return nil, fmt.Errorf("line %d: missing value", l.number)
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", l.number, err)
		}
		if list {
			items = append(items, v)
		} else {
			fields[key] = v
		}
	}
	if list {
		return items, nil
	}
	return fields, nil
}

// Ignore separators inside quotes and nested flow collections.
func splitYAML(s string, sep byte) (string, string, bool) {
	var quote byte
	level := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == sep && level == 0 && (sep != '#' || i == 0 || s[i-1] == ' ') && (sep != ':' || i+1 == len(s) || s[i+1] == ' ') {
			return s[:i], s[i+1:], true
		}
		switch c {
		case '"', 39:
			quote = c
		case '[', '{':
			level++
		case ']', '}':
			level--
		}
	}
	return s, "", false
}

func unquote(s string) (string, error) {
	if strings.HasPrefix(s, "\"") {
		var v string
		err := json.Unmarshal([]byte(s), &v)
		return v, err
	}
	if strings.HasPrefix(s, "'") {
		if len(s) < 2 || !strings.HasSuffix(s, "'") {
			return "", fmt.Errorf("unterminated string")
		}
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	return s, nil
}

func scalar(key, s string, depth int) (any, error) {
	if depth > 64 {
		return nil, fmt.Errorf("YAML nesting too deep")
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		if json.Valid([]byte(s)) {
			return json.RawMessage(s), nil
		}
		list := s[0] == '['
		if list && !strings.HasSuffix(s, "]") || !list && !strings.HasSuffix(s, "}") {
			return nil, fmt.Errorf("unclosed collection")
		}
		rest := strings.TrimSpace(s[1 : len(s)-1])
		fields := map[string]any{}
		items := []any{}
		for rest != "" {
			part, tail, _ := splitYAML(rest, ',')
			rest = strings.TrimSpace(tail)
			k := key
			if !list {
				name, val, ok := splitYAML(part, ':')
				if !ok {
					return nil, fmt.Errorf("expected key: value")
				}
				var err error
				k, err = unquote(strings.TrimSpace(name))
				if err != nil {
					return nil, err
				}
				part = val
			}
			v, err := scalar(k, strings.TrimSpace(part), depth+1)
			if err != nil {
				return nil, err
			}
			if list {
				items = append(items, v)
			} else {
				fields[k] = v
			}
		}
		if list {
			return items, nil
		}
		return fields, nil
	}
	switch key {
	case "auto_inject", "fail_fast", "idempotent", "epoch", "lease_ttl_seconds", "timeout_ms", "budget_ms", "x", "y", "w", "h":
		if json.Valid([]byte(s)) {
			return json.RawMessage(s), nil
		}
	}
	return unquote(s)
}
