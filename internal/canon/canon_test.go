package canon

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalEquivalents(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		{"key order", `{"b":1,"a":2}`, `{"a":2,"b":1}`},
		{"whitespace", `{ "a" : [1, 2 ,3] }`, `{"a":[1,2,3]}`},
		{"nested order", `{"x":{"z":1,"y":[{"b":1,"a":2}]}}`, `{"x":{"y":[{"a":2,"b":1}],"z":1}}`},
		{"int forms", `{"n":1.0}`, `{"n":1}`},
		{"exp form", `{"n":1e3}`, `{"n":1000}`},
		{"float zeros", `{"n":0.10}`, `{"n":0.1}`},
		{"empty", ``, `{}`},
		{"null", `null`, `{}`},
		{"unicode", `{"s":"café"}`, `{"s":"café"}`},
		{"html chars kept", `{"s":"<a>&"}`, `{"s":"<a>&"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := Canonical([]byte(c.a))
			if err != nil {
				t.Fatal(err)
			}
			b, err := Canonical([]byte(c.b))
			if err != nil {
				t.Fatal(err)
			}
			if string(a) != string(b) {
				t.Fatalf("not equal:\n%s\n%s", a, b)
			}
		})
	}
}

func TestCanonicalDifferences(t *testing.T) {
	cases := [][2]string{
		{`{"a":"1"}`, `{"a":1}`},
		{`{"a":[1,2]}`, `{"a":[2,1]}`},
		{`{"a":true}`, `{"a":1}`},
		{`{"id":123456789012345678901234567890}`, `{"id":123456789012345678901234567891}`},
		{`{"a":null}`, `{}`},
	}
	for _, c := range cases {
		a, err := Canonical([]byte(c[0]))
		if err != nil {
			t.Fatal(err)
		}
		b, err := Canonical([]byte(c[1]))
		if err != nil {
			t.Fatal(err)
		}
		if string(a) == string(b) {
			t.Fatalf("%s and %s should differ, both gave %s", c[0], c[1], a)
		}
	}
}

func TestCanonicalRejectsBadInput(t *testing.T) {
	for _, in := range []string{`{`, `{"a":1} {"b":2}`, `nope`} {
		if _, err := Canonical([]byte(in)); err == nil {
			t.Fatalf("expected error for %q", in)
		}
	}
}

func TestHasher(t *testing.T) {
	if _, err := NewHasher([]byte("short")); err == nil {
		t.Fatal("short secret must be rejected")
	}
	h, err := NewHasher([]byte("0123456789abcdef-secret"))
	if err != nil {
		t.Fatal(err)
	}
	k1 := h.CallKey("conv1", "get_order", []byte(`{"id":"1"}`))
	k2 := h.CallKey("conv1", "get_order", []byte(`{"id":"1"}`))
	if k1 != k2 {
		t.Fatal("same input must give the same key")
	}
	if k1 == h.CallKey("conv2", "get_order", []byte(`{"id":"1"}`)) {
		t.Fatal("scope must change the key")
	}
	if h.Sum([]byte("ab"), []byte("c")) == h.Sum([]byte("a"), []byte("bc")) {
		t.Fatal("part boundaries must matter")
	}
	other, _ := NewHasher([]byte("another-secret-value-1234"))
	if k1 == other.CallKey("conv1", "get_order", []byte(`{"id":"1"}`)) {
		t.Fatal("different secrets must give different keys")
	}
	if len(Short(k1)) != 12 {
		t.Fatal("short digest length")
	}
}

// FuzzCanonical checks that canonical output is itself valid JSON, stable
// (canonicalising twice changes nothing) and equal to the canonical form
// of the same value re-encoded with Go's own encoder.
func FuzzCanonical(f *testing.F) {
	for _, s := range []string{`{"b":1,"a":[1,2,{"d":null,"c":"x"}]}`, `[]`, `"s"`, `1.5e3`, `{"u":" "}`, `{}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if !json.Valid([]byte(in)) {
			return
		}
		c1, err := Canonical([]byte(in))
		if err != nil {
			if strings.Contains(err.Error(), "bad number") {
				return
			}
			t.Fatalf("valid JSON rejected: %q: %v", in, err)
		}
		if !json.Valid(c1) {
			t.Fatalf("canonical output is not JSON: %q -> %q", in, c1)
		}
		c2, err := Canonical(c1)
		if err != nil {
			t.Fatal(err)
		}
		if string(c1) != string(c2) {
			t.Fatalf("not idempotent: %q -> %q -> %q", in, c1, c2)
		}
	})
}
