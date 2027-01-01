// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// A key that is revoked or disabled while it is used for the first time stops working at once: the lookup that began
// before must not put the old key back into the cache. KEY_RACES sets another number of keys.
func TestFirstUseDuringRevoke(t *testing.T) {
	st, a := setup(t)
	owner := account(t, st, store.Limits{})
	n := 300
	if v, err := strconv.Atoi(os.Getenv("KEY_RACES")); err == nil {
		n = v
	}
	accepted, late := 0, 0
	for i := range n {
		k, secret, err := st.CreateKey("pepper", store.NewKey{Name: fmt.Sprint("k", i), Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		var first [4]*Principal
		for j := range first { // first uses spread over the time the revoke takes
			wg.Go(func() {
				<-start
				time.Sleep(time.Duration(j*(i%20)) * 10 * time.Microsecond)
				first[j] = a.Authenticate(secret)
			})
		}
		close(start)
		if i%2 == 0 {
			err = st.RevokeKey(k.ID)
		} else {
			_, err = st.SetOwnerKeysEnabled(owner, false)
		}
		if err != nil {
			t.Fatal(err)
		}
		a.Invalidate()
		wg.Wait()
		for _, p := range first {
			if p != nil {
				accepted++
			}
		}
		if a.Authenticate(secret) != nil {
			late++
		}
	}
	t.Logf("%d keys, %d first uses were in time, %d keys worked afterwards", n, accepted, late)
	if late > 0 {
		t.Fatalf("%d of %d keys still worked after they were revoked or disabled", late, n)
	}
	if accepted == 0 {
		t.Fatal("no first use was in time: the race was not tested")
	}
}

func BenchmarkAuthenticate(b *testing.B) {
	st, err := store.Open(b.TempDir()+"/a.db", "")
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	a := New(st, "pepper", "", 60)
	_, secret, err := st.CreateKey("pepper", store.NewKey{Name: "k"})
	if err != nil {
		b.Fatal(err)
	}
	b.Run("cached", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if a.Authenticate(secret) == nil {
				b.Fatal("refused")
			}
		}
	})
	b.Run("first", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			a.Invalidate()
			if a.Authenticate(secret) == nil {
				b.Fatal("refused")
			}
		}
	})
}
