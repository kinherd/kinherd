// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

// While a node redeems a pairing code, GET /v1/admin/pairings/{id} must never report it redeemed by a key that
// is not (yet) pending approval, or by no key at all: kinherd device add would skip the approval, or compare an
// empty fingerprint. The redeem writes the key, its approval row and the pairing's link in one transaction.
func TestPairingStatusNeverShowsKeyBeforeItsApproval(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Pairing.AttemptsPer10Min = 1000 })
	for i := 0; i < 25; i++ {
		r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"tv`+strconv.Itoa(i)+`"}`))
		var pc struct {
			ID   int64
			Code string
		}
		_ = json.Unmarshal(r.body, &pc)
		path := e.ts.URL + "/v1/admin/pairings/" + strconv.FormatInt(pc.ID, 10)
		stop := make(chan struct{})
		var mu sync.Mutex
		var bad []string
		var wg sync.WaitGroup
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					req, _ := http.NewRequest("GET", path, nil)
					req.Header.Set("Authorization", "Bearer "+adminKey)
					res, err := http.DefaultClient.Do(req)
					if err != nil {
						continue
					}
					var st struct {
						Status        string
						RedeemedKeyID int64 `json:"redeemedKeyId"`
						Approval      string
					}
					_ = json.NewDecoder(res.Body).Decode(&st)
					res.Body.Close()
					if st.Status == "redeemed" && (st.RedeemedKeyID == 0 || st.Approval != "pending") {
						mu.Lock()
						bad = append(bad, st.Status+" key="+strconv.FormatInt(st.RedeemedKeyID, 10)+" approval="+st.Approval)
						mu.Unlock()
					}
				}
			}()
		}
		pr := e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","device":{"manufacturer":"TCL","model":"Smart TV Pro","soc":"mt5879"}}`))
		close(stop)
		wg.Wait()
		if pr.status != 201 {
			t.Fatalf("pair: %d %s", pr.status, pr.body)
		}
		if len(bad) > 0 {
			t.Fatalf("redeem %d: status showed a key outside its pending approval: %v", i, bad)
		}
	}
}
