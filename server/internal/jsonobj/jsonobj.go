// SPDX-License-Identifier: Apache-2.0

// Package jsonobj is a JSON object that keeps its key order, so a node's answer can pass through the hub with only
// "servedBy" and "via" changed.
package jsonobj

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Object is an ordered JSON object of raw values.
type Object struct {
	keys []string
	vals map[string]json.RawMessage
}

// New returns an empty object.
func New() *Object { return &Object{vals: map[string]json.RawMessage{}} }

// MaxFields is how many fields Parse reads. Requests and answers have some tens; a body of small fields takes some
// fifteen times its size in memory.
const MaxFields = 10000

// Parse reads a JSON object and nothing but space after it, keeping key order. A later duplicate key replaces the earlier
// value. More than MaxFields fields are an error.
func Parse(b []byte) (*Object, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	o := New()
	for n := 1; dec.More(); n++ {
		if n > MaxFields {
			return nil, fmt.Errorf("at most %d fields", MaxFields)
		}
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := kt.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o.SetRaw(k, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := atEnd(dec); err != nil {
		return nil, err
	}
	return o, nil
}

// DecodeStrict reads a request body into v: one JSON value, no field that v does not have, and nothing but space after
// it.
func DecodeStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	return atEnd(dec)
}

// atEnd checks that nothing but space follows. (Decoder.More does not see a closing bracket too many.)
func atEnd(dec *json.Decoder) error {
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("one JSON object only")
	}
	return nil
}

// Has reports whether key k is present.
func (o *Object) Has(k string) bool { _, ok := o.vals[k]; return ok }

// Raw returns the raw value of k (nil when absent).
func (o *Object) Raw(k string) json.RawMessage { return o.vals[k] }

// SetRaw sets k to an already-encoded value, keeping k's position if it exists.
func (o *Object) SetRaw(k string, v json.RawMessage) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = append(json.RawMessage(nil), v...)
}

// Set encodes v and sets it as k.
func (o *Object) Set(k string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte("null")
	}
	o.SetRaw(k, b)
}

// Delete removes k.
func (o *Object) Delete(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// Get decodes k into v; false when absent or of the wrong type.
func (o *Object) Get(k string, v any) bool {
	r, ok := o.vals[k]
	return ok && json.Unmarshal(r, v) == nil
}

// String returns k as a string ("" when absent or not a string).
func (o *Object) String(k string) string {
	var s string
	o.Get(k, &s)
	return s
}

// MarshalJSON writes the object in key order.
func (o *Object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// Clone returns a deep copy.
func (o *Object) Clone() *Object {
	c := New()
	for _, k := range o.keys {
		c.SetRaw(k, o.vals[k])
	}
	return c
}
