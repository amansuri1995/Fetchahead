package predict

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/amansuri1995/Fetchahead/internal/canon"
)

// maxDepth matches the research predictor: scalars nested deeper than this
// are ignored.
const maxDepth = 6

// maxPayload caps how much of a tool result is inspected.
const maxPayload = 512 * 1024

// PathVal is one scalar found inside a JSON document: its wildcarded path
// pattern and its canonical JSON text.
type PathVal struct {
	Pattern string
	Value   string
}

// Flatten lists the scalars of a JSON document in document order with
// wildcarded path patterns. A non-JSON or scalar document yields a single
// entry under the path "value", as in the research predictor.
func Flatten(doc []byte) []PathVal {
	doc = bytes.TrimSpace(doc)
	if len(doc) > maxPayload {
		doc = nil
	}
	if len(doc) == 0 {
		return nil
	}
	if doc[0] == '{' || doc[0] == '[' {
		if json.Valid(doc) {
			dec := json.NewDecoder(bytes.NewReader(doc))
			dec.UseNumber()
			var out []PathVal
			if err := walk(dec, "", 0, &out); err == nil || err == io.EOF {
				return out
			}
			return nil
		}
	} else if json.Valid(doc) {
		dec := json.NewDecoder(bytes.NewReader(doc))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil {
			if c, err := canon.Value(v); err == nil {
				return []PathVal{{Pattern: "value", Value: string(c)}}
			}
		}
	}
	return []PathVal{{Pattern: "value", Value: canon.String(string(doc))}}
}

// walk consumes one JSON value from dec. Scalars at depth 1..maxDepth with a
// non-empty path are recorded.
func walk(dec *json.Decoder, path string, depth int, out *[]PathVal) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				k, _ := kt.(string)
				child := k
				if path != "" {
					child = path + "." + k
				}
				if depth+1 > maxDepth {
					if err := skip(dec); err != nil {
						return err
					}
					continue
				}
				if err := walk(dec, child, depth+1, out); err != nil {
					return err
				}
			}
			_, err = dec.Token() // '}'
			return err
		case '[':
			i := 0
			for dec.More() {
				child := path + "[" + strconv.Itoa(i) + "]"
				i++
				if depth+1 > maxDepth {
					if err := skip(dec); err != nil {
						return err
					}
					continue
				}
				if err := walk(dec, child, depth+1, out); err != nil {
					return err
				}
			}
			_, err = dec.Token() // ']'
			return err
		}
	default:
		if path == "" {
			return nil
		}
		c, err := canon.Value(t)
		if err != nil {
			return err
		}
		*out = append(*out, PathVal{Pattern: Pattern(path), Value: string(c)})
	}
	return nil
}

func skip(dec *json.Decoder) error {
	var v json.RawMessage
	return dec.Decode(&v)
}

// Pattern wildcards a path: list indexes become [*] and any dotted segment
// holding four or more digits (an ID-like key) becomes *.
func Pattern(path string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '[' {
			j := i + 1
			for j < len(path) && path[j] >= '0' && path[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(path) && path[j] == ']' {
				b.WriteString("[*]")
				i = j
				continue
			}
		}
		b.WriteByte(path[i])
	}
	segs := strings.Split(b.String(), ".")
	for i, s := range segs {
		n := 0
		for j := 0; j < len(s); j++ {
			if s[j] >= '0' && s[j] <= '9' {
				n++
			}
		}
		if n >= 4 {
			segs[i] = "*"
		}
	}
	return strings.Join(segs, ".")
}
