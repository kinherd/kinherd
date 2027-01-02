// SPDX-License-Identifier: Apache-2.0

package jsonobj

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func manyFields(n int) []byte {
	var b strings.Builder
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%s":1`, strconv.FormatInt(int64(i), 36))
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func TestParseLimitsTheFields(t *testing.T) {
	if o, err := Parse(manyFields(MaxFields)); err != nil || len(o.keys) != MaxFields {
		t.Fatalf("%d fields: %v", MaxFields, err)
	}
	for name, b := range map[string][]byte{
		"one more": manyFields(MaxFields + 1),
		"the same": []byte(`{` + strings.Repeat(`"":1,`, MaxFields) + `"":1}`),
	} {
		if _, err := Parse(b); err == nil || err.Error() != "at most 10000 fields" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The largest body a hub can be set to take (maxBodyMB: 100) with nothing but small fields costs little memory.
func TestParseMemoryOfManyFields(t *testing.T) {
	b := manyFields(11_000_000)
	b = append(b[:min(len(b), 100<<20-1)], '}')
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	o, err := Parse(b)
	runtime.ReadMemStats(&after)
	n := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d MB of fields: %d KB allocated, %v", len(b)>>20, n>>10, err)
	if err == nil || n > 8<<20 {
		t.Errorf("%d bytes allocated for a body of %d, error %v", n, len(b), err)
	}
	runtime.KeepAlive(o)
}
