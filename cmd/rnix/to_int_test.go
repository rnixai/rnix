package main

import (
	"testing"

	"github.com/goccy/go-yaml"
)

// Integers of config.yaml arrive as the types the YAML decoder chooses.
func TestToInt_AcceptsYAMLIntegers(t *testing.T) {
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte("a: 30\nb: 0\nc: -1\nd: 1.5\ne: x\n"), &parsed); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int{"a": 30, "b": 0, "c": -1} {
		if got, ok := toInt(parsed[key]); !ok || got != want {
			t.Errorf("toInt(%T %v) = %d, %v; want %d", parsed[key], parsed[key], got, ok, want)
		}
	}
	for _, key := range []string{"d", "e"} {
		if got, ok := toInt(parsed[key]); ok {
			t.Errorf("toInt(%v) = %d, want it rejected", parsed[key], got)
		}
	}
}
