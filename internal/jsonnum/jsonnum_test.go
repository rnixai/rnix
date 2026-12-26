package jsonnum

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestObjectKeepsLargeIntegers(t *testing.T) {
	const in = `{"big":9007199254740993,"list":[12345678901234567890,1],"nested":{"neg":-9007199254740993},"exact":9007199254740992,"f":0.1234567890123456789,"n":3}`
	m, err := Object([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if m["n"] != float64(3) || m["exact"] != float64(9007199254740992) {
		t.Errorf("ordinary numbers must stay float64: %#v", m)
	}
	if _, ok := m["f"].(float64); !ok {
		t.Errorf("f = %#v, want float64", m["f"])
	}
	delete(m, "f")
	out, _ := json.Marshal(m)
	const want = `{"big":9007199254740993,"exact":9007199254740992,"list":[12345678901234567890,1],"n":3,"nested":{"neg":-9007199254740993}}`
	if string(out) != want {
		t.Errorf("round trip\n got %s\nwant %s", out, want)
	}
}

func TestObjectMatchesUnmarshal(t *testing.T) {
	for _, in := range []string{`{"a":1,"b":[1.5,"x",null]}`, `null`, `{}`, `{"s":"1234567890123456789"}`} {
		var want map[string]any
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatal(err)
		}
		got, err := Object([]byte(in))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %#v, %v", in, got, err)
		}
	}
	for _, in := range []string{`{"a":`, `[1]`, `{"id":1234567890123456789}x`} {
		if _, err := Object([]byte(in)); err == nil {
			t.Errorf("%s: want an error", in)
		}
	}
}
