// Package jsonnum decodes JSON objects without rounding large integers.
package jsonnum

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// Object decodes a JSON object like json.Unmarshal into a map, except that an
// integer float64 cannot hold exactly (an ID above 2^53) stays a json.Number.
// All other numbers are float64 as usual. JSON null gives a nil map.
func Object(data []byte) (map[string]any, error) {
	var m map[string]any
	if !hasLongNumber(data) {
		err := json.Unmarshal(data, &m)
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil { // the usual errors, trailing data included
		return nil, err
	}
	m = nil
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	for k, v := range m {
		m[k] = convert(v)
	}
	return m, nil
}

// hasLongNumber reports whether data has a run of 16 digits, the shortest
// integer float64 may round.
func hasLongNumber(data []byte) bool {
	run := 0
	for _, c := range data {
		if c < '0' || c > '9' {
			run = 0
			continue
		}
		if run++; run == 16 {
			return true
		}
	}
	return false
}

func convert(v any) any {
	switch v := v.(type) {
	case json.Number:
		s := v.String()
		f, err := v.Float64()
		if err != nil {
			return v
		}
		if !strings.ContainsAny(s, ".eE") && strconv.FormatFloat(f, 'f', -1, 64) != s {
			return v
		}
		return f
	case map[string]any:
		for k, e := range v {
			v[k] = convert(e)
		}
	case []any:
		for i, e := range v {
			v[i] = convert(e)
		}
	}
	return v
}
