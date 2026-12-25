// Package canon turns JSON values into a canonical byte form and builds the
// keyed hashes that Fetchahead uses for exact-match lookups.
//
// Two tool calls are "the same call" only if their canonical forms are equal:
// object keys are sorted, insignificant whitespace is removed and numbers are
// written in one normal form. Keys are HMAC-SHA256 digests under a secret the
// operator holds, so raw argument values never appear in logs or stores.
package canon

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
)

// Canonical returns the canonical encoding of a JSON document.
// Empty input is treated as an empty object, which is how MCP clients send
// tool calls that take no arguments.
func Canonical(raw []byte) ([]byte, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return []byte("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("canon: %w", err)
	}
	if dec.More() {
		return nil, errors.New("canon: trailing data after JSON value")
	}
	var buf bytes.Buffer
	if err := write(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Value returns the canonical encoding of a decoded Go value
// (as produced by encoding/json with UseNumber, or plain Go scalars).
func Value(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := write(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func write(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeString(buf, t)
	case json.Number:
		s, err := Number(string(t))
		if err != nil {
			return err
		}
		buf.WriteString(s)
	case float64:
		buf.WriteString(formatFloat(t))
	case int:
		buf.WriteString(strconv.Itoa(t))
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := write(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeString(buf, k)
			buf.WriteByte(':')
			if err := write(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("canon: unsupported type %T", v)
	}
	return nil
}

// Number normalises a JSON number literal: integers that fit in int64 are
// written without a fraction or exponent; everything else uses the shortest
// float64 form. So 1, 1.0 and 1e0 are equal, and 0.10 equals 0.1.
func Number(s string) (string, error) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10), nil
	}
	if isIntegerLiteral(s) {
		// Too large for int64: keep every digit so that two different
		// large IDs can never collapse into one float64.
		neg := s[0] == '-'
		d := s
		if neg {
			d = s[1:]
		}
		d = trimLeadingZeros(d)
		if neg && d != "0" {
			return "-" + d, nil
		}
		return d, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", fmt.Errorf("canon: bad number %q", s)
	}
	return formatFloat(f), nil
}

func isIntegerLiteral(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func trimLeadingZeros(s string) string {
	for len(s) > 1 && s[0] == '0' {
		s = s[1:]
	}
	return s
}

func formatFloat(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func writeString(buf *bytes.Buffer, s string) {
	// json.Marshal of a string never fails; HTML escaping is disabled so
	// that "<" and ">" stay as written.
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	// Encode appends a newline; drop it.
	buf.Truncate(buf.Len() - 1)
}

// Object builds the canonical encoding of a JSON object whose values are
// already canonical JSON texts.
func Object(fields map[string]string) []byte {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeString(&buf, k)
		buf.WriteByte(':')
		buf.WriteString(fields[k])
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// String returns the canonical JSON text of a Go string.
func String(s string) string {
	var buf bytes.Buffer
	writeString(&buf, s)
	return buf.String()
}

// Hasher builds keyed digests. The zero value is not usable; call NewHasher.
type Hasher struct {
	secret []byte
}

// NewHasher returns a Hasher using the given secret. An empty secret is
// rejected because digests would then be guessable from known values.
func NewHasher(secret []byte) (*Hasher, error) {
	if len(secret) < 16 {
		return nil, errors.New("canon: hashing secret must be at least 16 bytes")
	}
	s := make([]byte, len(secret))
	copy(s, secret)
	return &Hasher{secret: s}, nil
}

// Sum returns the hex HMAC-SHA256 of the parts, separated by zero bytes so
// that ("ab","c") and ("a","bc") differ.
func (h *Hasher) Sum(parts ...[]byte) string {
	m := hmac.New(sha256.New, h.secret)
	for i, p := range parts {
		if i > 0 {
			m.Write([]byte{0})
		}
		m.Write(p)
	}
	return hex.EncodeToString(m.Sum(nil))
}

// CallKey is the exact-match key of a tool call within a scope (a
// conversation plus the caller's identity). canonArgs must already be
// canonical.
func (h *Hasher) CallKey(scope, tool string, canonArgs []byte) string {
	return h.Sum([]byte(scope), []byte(tool), canonArgs)
}

// Short returns the first 12 hex characters of a digest, for logs.
func Short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}
