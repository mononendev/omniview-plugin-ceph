package cephcmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// pathError is a decoder failure at a JSON location.
type pathError struct {
	Path string
	Msg  string
}

func (e *pathError) Error() string {
	if e.Path == "" {
		return e.Msg
	}
	return e.Path + ": " + e.Msg
}

func perr(path, format string, args ...any) error {
	return &pathError{Path: path, Msg: fmt.Sprintf(format, args...)}
}

func joinPath(base, field string) string {
	if base == "" {
		return field
	}
	if field == "" {
		return base
	}
	return base + "." + field
}

func index(base string, i int) string { return base + "[" + strconv.Itoa(i) + "]" }

// jsonErr converts an encoding/json error on raw into a pathError below
// base. The message never quotes input values.
func jsonErr(err error, base string, raw []byte) error {
	var fe *flexTypeError
	var te *json.UnmarshalTypeError
	var se *json.SyntaxError
	switch {
	case errors.As(err, &fe):
		return &pathError{Path: joinPath(base, refinePath(raw, "", fe.Type, fe.item)), Msg: fmt.Sprintf("expected %s, found JSON %s", typeName(fe.Type), fe.Value)}
	case errors.As(err, &te):
		return &pathError{Path: joinPath(base, refinePath(raw, te.Field, te.Type, nil)), Msg: fmt.Sprintf("expected %s, found JSON %s", typeName(te.Type), te.Value)}
	case errors.As(err, &se):
		return &pathError{Path: base, Msg: fmt.Sprintf("invalid JSON at byte %d", se.Offset)}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return &pathError{Path: base, Msg: "truncated JSON"}
	}
	var pe *pathError
	if errors.As(err, &pe) {
		return err
	}
	return &pathError{Path: base, Msg: "invalid JSON"}
}

// unmarshal decodes one JSON value into v, rejecting trailing data.
func unmarshal(data []byte, v any, path string) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return jsonErr(err, path, data)
	}
	if _, err := dec.Token(); err != io.EOF {
		return &pathError{Path: path, Msg: "trailing data after JSON value"}
	}
	return nil
}

// eachElem decodes a JSON array element by element, so that errors name the
// index. raw must be present (callers check for absence).
func eachElem[T any](raw json.RawMessage, path string, fn func(i int, v *T) error) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return jsonErr(err, path, nil)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return perr(path, "expected array")
	}
	for i := 0; dec.More(); i++ {
		var v T
		start := dec.InputOffset()
		if err := dec.Decode(&v); err != nil {
			var elem []byte
			if end := dec.InputOffset(); end > start && end <= int64(len(raw)) {
				elem = bytes.TrimLeft(raw[start:end], " \t\r\n,")
			}
			return jsonErr(err, index(path, i), elem)
		}
		if err := fn(i, &v); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return jsonErr(err, path, nil)
	}
	return nil
}

func typeName(t reflect.Type) string {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case nil:
		return "value"
	case reflect.TypeFor[flexUint](), reflect.TypeFor[uint64]():
		return "non-negative integer"
	case reflect.TypeFor[pyQty]():
		return "non-negative number"
	case reflect.TypeFor[pyInt]():
		return "integer"
	case reflect.TypeFor[flexBool](), reflect.TypeFor[bool]():
		return "boolean"
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "integer (" + t.Kind().String() + ")"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "non-negative integer (" + t.Kind().String() + ")"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.String:
		return "string"
	case reflect.Struct, reflect.Map:
		return "object"
	case reflect.Slice, reflect.Array:
		return "array"
	}
	return t.String()
}

// refinePath finds the exact location (with array indices) of the value
// that failed to decode into t. field is the dotted path encoding/json
// reports (array indices as numbers; empty for errors of custom decoders);
// item, when known, is the bad value's text. The first matching value in
// document order wins. It returns field when it finds none.
func refinePath(raw []byte, field string, t reflect.Type, item []byte) string {
	if len(raw) == 0 {
		return field
	}
	var segs []string
	if field != "" {
		segs = strings.Split(field, ".")
	}
	type frame struct {
		array bool
		idx   int
		key   string
		inKey bool // object frame expects a key next
	}
	var stack []frame
	render := func() string {
		var b strings.Builder
		for _, f := range stack {
			if f.array {
				b.WriteString("[" + strconv.Itoa(f.idx) + "]")
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(f.key)
		}
		return b.String()
	}
	matches := func() bool {
		if segs == nil {
			return true
		}
		if len(stack) != len(segs) {
			return false
		}
		for i, f := range stack {
			if f.array {
				if segs[i] != strconv.Itoa(f.idx) {
					return false
				}
			} else if segs[i] != f.key {
				return false
			}
		}
		return true
	}
	itemTrim := bytes.TrimSpace(item)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// advance marks that a value at the top frame was consumed.
	advance := func() {
		if n := len(stack); n > 0 {
			if stack[n-1].array {
				stack[n-1].idx++
			} else {
				stack[n-1].inKey = true
			}
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return field
		}
		if n := len(stack); n > 0 && !stack[n-1].array && stack[n-1].inKey {
			if d, ok := tok.(json.Delim); ok && d == '}' {
				stack = stack[:n-1]
				advance()
				continue
			}
			k, _ := tok.(string)
			stack[n-1].key, stack[n-1].inKey = k, false
			continue
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{', '[':
				if len(stack) > 0 && matches() {
					bad := !fits(map[string]any{}, t)
					if v == '[' {
						bad = !fits([]any{}, t)
					}
					if len(itemTrim) > 0 {
						bad = itemTrim[0] == byte(v)
					}
					if bad {
						return render()
					}
				}
				stack = append(stack, frame{array: v == '[', inKey: v == '{'})
			case ']', '}':
				stack = stack[:len(stack)-1]
				advance()
			}
		default:
			if len(stack) > 0 && matches() && !fits(v, t) {
				if len(itemTrim) == 0 || sameScalar(v, itemTrim) {
					return render()
				}
			}
			advance()
		}
	}
}

// sameScalar compares a decoded scalar with JSON text.
func sameScalar(v any, item []byte) bool {
	var w any
	d := json.NewDecoder(bytes.NewReader(item))
	d.UseNumber()
	if d.Decode(&w) != nil {
		return false
	}
	return v == w
}

// fits reports whether a decoded JSON value (UseNumber) can be stored in t.
func fits(v any, t reflect.Type) bool {
	if t == nil {
		return true
	}
	if v == nil {
		k := t.Kind()
		return k == reflect.Pointer || k == reflect.Slice || k == reflect.Map || k == reflect.Interface
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case reflect.TypeFor[flexUint]():
		switch x := v.(type) {
		case json.Number:
			_, err := strconv.ParseUint(string(x), 10, 64)
			return err == nil
		case string:
			_, err := strconv.ParseUint(x, 10, 64)
			return err == nil
		}
		return false
	case reflect.TypeFor[flexBool]():
		switch x := v.(type) {
		case bool:
			return true
		case json.Number:
			return x == "0" || x == "1"
		}
		return false
	case reflect.TypeFor[pyQty](), reflect.TypeFor[pyInt]():
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if t == reflect.TypeFor[pyQty]() {
			return new(pyQty).UnmarshalJSON([]byte(n)) == nil
		}
		return new(pyInt).UnmarshalJSON([]byte(n)) == nil
	case reflect.TypeFor[json.RawMessage]():
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.String:
		_, ok := v.(string)
		return ok
	case reflect.Bool:
		_, ok := v.(bool)
		return ok
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		_, err := strconv.ParseInt(string(n), 10, t.Bits())
		return err == nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		_, err := strconv.ParseUint(string(n), 10, t.Bits())
		return err == nil
	case reflect.Float32, reflect.Float64:
		_, ok := v.(json.Number)
		return ok
	case reflect.Struct, reflect.Map:
		_, ok := v.(map[string]any)
		return ok
	case reflect.Slice, reflect.Array:
		_, ok := v.([]any)
		return ok
	}
	return true
}

// isNull reports a JSON null or absent value.
func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

func need[T any](p *T, path string) (T, error) {
	if p == nil {
		var z T
		return z, perr(path, "missing")
	}
	return *p, nil
}

// finite rejects NaN and infinities (Ceph never prints them in valid JSON;
// they would come from a broken encoder).
func finite(v float64, path string) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return perr(path, "not a finite number")
	}
	return nil
}

// osdID checks an OSD id read from the cluster.
func osdID(v int64, path string) (int32, error) {
	if v < 0 || v >= maxOSDID {
		return 0, perr(path, "OSD id out of range")
	}
	return int32(v), nil
}

// NoOSD marks a hole in an erasure-coded PG set (CRUSH_ITEM_NONE).
const NoOSD int32 = 0x7fffffff

const maxOSDID = 1 << 22

// osdSet checks a PG up or acting set: ids or NoOSD holes.
func osdSet(v []int64, path string) ([]int32, error) {
	out := make([]int32, len(v))
	for i, x := range v {
		if x == int64(NoOSD) {
			out[i] = NoOSD
			continue
		}
		id, err := osdID(x, index(path, i))
		if err != nil {
			return nil, err
		}
		out[i] = id
	}
	return out, nil
}

// flexTypeError is the error of the flexible decoders; it keeps the bad
// value's text so that jsonErr can locate it (never shown).
type flexTypeError struct {
	json.UnmarshalTypeError
	item []byte
}

// typeErr reports a bad value of a flexible decoder.
func typeErr(b []byte, t reflect.Type) error {
	kind := "value"
	switch {
	case len(b) == 0:
	case b[0] == '"':
		kind = "string"
	case b[0] == 't' || b[0] == 'f':
		kind = "bool"
	case b[0] == 'n':
		kind = "null"
	case b[0] == '{':
		kind = "object"
	case b[0] == '[':
		kind = "array"
	default:
		kind = "number"
	}
	return &flexTypeError{UnmarshalTypeError: json.UnmarshalTypeError{Value: kind, Type: t}, item: append([]byte(nil), b...)}
}

// flexUint decodes a non-negative integer printed as a JSON number or as a
// decimal string (Ceph prints some epochs and versions as strings).
type flexUint uint64

func (f *flexUint) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) >= 2 && s[0] == '"' {
		s = s[1 : len(s)-1]
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return typeErr(b, reflect.TypeFor[uint64]())
	}
	*f = flexUint(v)
	return nil
}

// flexBool decodes true/false or 0/1.
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "true", "1":
		*f = true
	case "false", "0":
		*f = false
	default:
		return typeErr(b, reflect.TypeFor[bool]())
	}
	return nil
}

// Manager modules written in Python compute some integers as floats and
// print them so (autoscale-status logical_used on Squid 19.2.2). pyQty
// takes a quantity (bytes, counts): any finite non-negative number, rounded
// to the nearest integer. pyInt takes an identifier or a PG count: an
// integer, or a float without a fractional part.
type (
	pyQty uint64
	pyInt int64
)

// maxExact is the largest float64 that still holds every integer exactly.
const maxExact = 1 << 53

func (q *pyQty) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseUint(string(b), 10, 64); err == nil {
		*q = pyQty(v)
		return nil
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > math.MaxUint64 {
		return typeErr(b, reflect.TypeFor[pyQty]())
	}
	*q = pyQty(math.Round(f))
	return nil
}

func (q *pyInt) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*q = pyInt(v)
		return nil
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil || f != math.Trunc(f) || math.Abs(f) > maxExact {
		return typeErr(b, reflect.TypeFor[pyInt]())
	}
	*q = pyInt(f)
	return nil
}

func qtyp(p *pyQty) *uint64 {
	if p == nil {
		return nil
	}
	v := uint64(*p)
	return &v
}

func intp(p *pyInt) *int64 {
	if p == nil {
		return nil
	}
	v := int64(*p)
	return &v
}

// pgCount converts a PG count of a Python module.
func pgCount(p *pyInt, path string) (*uint32, error) {
	if p == nil {
		return nil, nil
	}
	if *p < 0 || *p > maxPGNum {
		return nil, perr(path, "PG count out of range")
	}
	v := uint32(*p)
	return &v, nil
}

func u64p(p *flexUint) *uint64 {
	if p == nil {
		return nil
	}
	v := uint64(*p)
	return &v
}

func boolp(p *flexBool) *bool {
	if p == nil {
		return nil
	}
	v := bool(*p)
	return &v
}
