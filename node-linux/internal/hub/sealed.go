// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/node-linux/internal/sealing"
)

// JobKeys is the node's sealing key store (internal/jobkey).
type JobKeys interface {
	sealing.KeyRing
	Bundle() *sealing.JobKey
	Rotate() (bool, error)
	// Proof signs the welcome's hub name, sealingNonce and kid with the device key (base64, sealing.ProofMessage).
	Proof(hub, nonce, kid string) string
}

// BuyerJobKeys is the optional per-buyer part of JobKeys (FeaturePerBuyerKeys, docs/E2E.md §3 "Per-buyer keys"):
// a job key and device key for each buyer pseudonym the hub names, derived, so nothing grows with buyers.
type BuyerJobKeys interface {
	BuyerBundle(buyer string) (*sealing.JobKey, error)
	BuyerProof(hub, nonce, buyer, kid string) (string, error)
	BuyerRing(buyer string) sealing.KeyRing
}

func (l *Link) buyerKeys() BuyerJobKeys {
	if l.JobKeys == nil {
		return nil
	}
	b, _ := l.JobKeys.(BuyerJobKeys)
	return b
}

// answerJobKeyFor answers the hub's jobKeyFor with the buyer's v2 bundle and its proof for this hub and nonce.
// Only the pseudonym is learnt; nothing is logged about it or kept beyond the bounded key cache.
func (l *Link) answerJobKeyFor(data []byte, send func(any) error) {
	var f JobKeyFor
	b := l.buyerKeys()
	if json.Unmarshal(data, &f) != nil || f.Buyer == "" || b == nil {
		return
	}
	l.mu.Lock()
	hub := l.st.HubName
	l.mu.Unlock()
	a := BuyerJobKey{Type: TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce}
	jk, err := b.BuyerBundle(f.Buyer)
	if err == nil {
		if f.Nonce == "" || hub == "" {
			err = errors.New("no nonce or hub name")
		} else {
			a.Sig, err = b.BuyerProof(hub, f.Nonce, f.Buyer, jk.KID)
		}
	}
	if err != nil {
		a.Error = err.Error()
	} else {
		a.JobKey = jk
	}
	if err := send(a); err != nil {
		l.Log.Warn("answering a per-buyer job key request failed", "err", err)
	}
}

// heartbeatJobKey rotates the job key when due and returns the current bundle for every heartbeat: the hub treats
// an unchanged kid as a no-op, so a rotation announced in a heartbeat that was lost is simply sent again.
func (l *Link) heartbeatJobKey() *sealing.JobKey {
	if l.JobKeys == nil {
		return nil
	}
	if rot, err := l.JobKeys.Rotate(); err != nil {
		l.Log.Warn("rotating the sealing job key failed", "err", err)
	} else if rot {
		l.Log.Info("sealing job key rotated", "kid", l.JobKeys.Bundle().KID)
	}
	return l.JobKeys.Bundle()
}

// proofState is the job key proof of one connection: what was signed, whether the hub answered, one retry.
type proofState struct {
	mu      sync.Mutex
	frame   *JobKeyProof
	state   string // "pending proof", "active", "refused: …"
	retried bool
}

func (l *Link) setSealing(state string) {
	l.proof.state = state
	l.set(func(s *LinkStatus) { s.Sealing = state })
}

// proveJobKey answers the welcome's sealingNonce with the device key's signature over the hub's name, the nonce
// and the hello bundle's kid (the hub routes sealed runs only after it verifies).
func (l *Link) proveJobKey(w Welcome, hello *sealing.JobKey, send func(any) error) {
	l.proof.mu.Lock()
	defer l.proof.mu.Unlock()
	l.proof.frame, l.proof.retried = nil, false
	if l.JobKeys == nil || hello == nil {
		l.setSealing("")
		return
	}
	if w.SealingNonce == "" {
		l.setSealing("off (the hub asked for no proof: it predates sealing or refused the job key)")
		return
	}
	l.proof.frame = &JobKeyProof{Type: TypeJobKeyProof, KID: hello.KID, Sig: l.JobKeys.Proof(w.Hub, w.SealingNonce, hello.KID)}
	l.setSealing("pending proof")
	if err := send(*l.proof.frame); err != nil {
		l.Log.Warn("sending the sealing key proof failed; retrying with the next heartbeat", "err", err)
	}
}

// jobKeyStatus handles the hub's answer to the proof.
func (l *Link) jobKeyStatus(data []byte) {
	var st JobKeyStatus
	if json.Unmarshal(data, &st) != nil {
		return
	}
	l.proof.mu.Lock()
	defer l.proof.mu.Unlock()
	if l.proof.frame == nil || st.KID != l.proof.frame.KID {
		return
	}
	if st.Status == "active" {
		l.setSealing("active")
		l.Log.Info("sealing job key active on the hub", "kid", st.KID)
		return
	}
	l.setSealing("refused: " + st.Reason)
	l.Log.Warn("the hub refused the sealing key proof", "kid", st.KID, "reason", st.Reason, "retry", !l.proof.retried)
}

// retryProof resends a refused or unanswered proof once, with the next heartbeat.
func (l *Link) retryProof(send func(any) error) {
	l.proof.mu.Lock()
	defer l.proof.mu.Unlock()
	if l.proof.frame == nil || l.proof.state == "active" || l.proof.retried {
		return
	}
	l.proof.retried = true
	l.Log.Warn("sealing key proof unanswered or refused; sending it once more", "kid", l.proof.frame.KID, "state", l.proof.state)
	_ = send(*l.proof.frame)
}

// runSealed opens a sealed run (binding: the one name the run's bind names, the welcome's node or its sealAlias,
// never a fallback to the other; the model; no jti), runs the inner body on the Backend, or in one piece on chat for
// a chat model (nil for the others), and seals its answer to the client's response key (docs/E2E.md §3 and §6),
// without servedBy: the configured name never goes inside. Only the token usage of a chat stays outside. Nothing
// about the content is logged.
//
// A run with a buyer pseudonym (FeaturePerBuyerKeys) opens with that buyer's derived job keys only, bound to the
// run's alias only.
func (l *Link) runSealed(ctx context.Context, chat ChatBackend, model, bind, buyer, alias string, env []byte) (int, json.RawMessage, int, *Usage) {
	if l.JobKeys == nil {
		return 409, ErrorBody("job_key_unknown", "this node takes no sealed runs"), 0, nil
	}
	var keys sealing.KeyRing = l.JobKeys
	if buyer != "" {
		b := l.buyerKeys()
		if b == nil || bind != BindAlias || alias == "" {
			return 409, ErrorBody("job_key_unknown", "no per-buyer job key for this run"), 0, nil
		}
		keys = b.BuyerRing(buyer)
	}
	l.replayOnce.Do(func() {
		l.replay = sealing.NewReplayGuard(0)
		// Defence in depth: nothing issued before this process (whose replay cache is new) is fresh anyway.
		l.replay.NotBefore = time.Now().Add(-sealing.MaxSkew)
	})
	l.mu.Lock()
	node := l.st.NodeName
	if bind == BindAlias {
		node = l.sealAlias // none known: opens nothing
	}
	if buyer != "" {
		node = alias
	}
	l.mu.Unlock()
	req, err := sealing.OpenRequest(keys, sealing.Binding{Node: node, Model: model}, env)
	if err == nil {
		err = l.replay.Check(req, time.Now())
	}
	if err != nil {
		retry := 0
		if sealing.Status(err) == 429 {
			retry = 1
		}
		return sealing.Status(err), ErrorBody(sealing.Code(err), err.Error()), retry, nil
	}
	var status, retry int
	var out json.RawMessage
	var usage *Usage
	if chat == nil {
		status, out, retry = l.Backend.Run(ctx, model, req.ContentType, req.Body)
	} else if err := checkSealedChat(req.Body); err != nil {
		status, out = 400, ErrorBody("bad_request", err.Error())
	} else {
		a := chat.Chat(ctx, model, req.Body, nil)
		status, out, retry, usage = a.Status, a.Body, a.RetryAfter, a.Usage
	}
	if len(out) == 0 {
		status, out = 500, ErrorBody("internal", "job failed on the node")
	}
	ans := SealAnswer(req, status, withoutServedBy(out))
	if len(ans) > MaxFrame-4<<10 { // 4 KiB for the rest of the frame; refused here, so that the error is sealed too
		status, retry = 502, 0
		ans = SealAnswer(req, status, answerTooLarge())
	}
	return status, ans, retry, usage
}

// maxChatImages is the hub's limit for one chat request.
const maxChatImages = 16

// checkSealedChat holds the rules of a chat request that only the hub checks, and cannot check when it is sealed: one
// answer per request, and contents of text and inline images, so that the model server never fetches a URL. It reads
// the exact field names, as the model server does. What is no chat request at all is left to the backend to refuse.
func checkSealedChat(body []byte) error {
	var req map[string]json.RawMessage
	if json.Unmarshal(body, &req) != nil || len(req["messages"]) == 0 {
		return nil
	}
	if n := string(req["n"]); n != "" && n != "null" && n != "1" {
		return errors.New("n: only 1 is supported for chat models on nodes")
	}
	var msgs []map[string]json.RawMessage
	if json.Unmarshal(req["messages"], &msgs) != nil {
		return errors.New("messages: an array of {role, content}")
	}
	images := 0
	for i, m := range msgs {
		if c := m["content"]; len(c) == 0 || c[0] == '"' || string(c) == "null" {
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(m["content"], &parts) != nil {
			return fmt.Errorf("messages[%d].content: a string or an array of content parts", i)
		}
		for j, p := range parts {
			var typ, url string
			_ = json.Unmarshal(p["type"], &typ)
			switch typ {
			case "text":
				continue
			case "image_url":
			default:
				return fmt.Errorf("messages[%d].content[%d].type: use \"text\" or \"image_url\"", i, j)
			}
			if json.Unmarshal(p["image_url"], &url) != nil {
				var o map[string]json.RawMessage
				_ = json.Unmarshal(p["image_url"], &o)
				_ = json.Unmarshal(o["url"], &url)
			}
			if !strings.HasPrefix(url, "data:") {
				return fmt.Errorf("messages[%d].content[%d]: send the image inline as a data:image/…;base64 URL", i, j)
			}
			if images++; images > maxChatImages {
				return fmt.Errorf("messages: at most %d images per request", maxChatImages)
			}
		}
	}
	return nil
}

// SealAnswer wraps a node answer as {"sealed": …}, plus the readable error code for a non-200 status.
func SealAnswer(req *sealing.Request, status int, out json.RawMessage) json.RawMessage {
	renv, err := req.SealResponse("application/json", out)
	if err != nil {
		return ErrorBody("internal", "sealing the answer failed")
	}
	ans := map[string]any{"sealed": base64.StdEncoding.EncodeToString(renv)}
	if status != 200 {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(out, &e)
		if e.Error.Code == "" {
			e.Error.Code = "internal"
		}
		ans["error"] = map[string]string{"code": e.Error.Code, "message": "sealed"}
	}
	b, _ := json.Marshal(ans)
	return b
}

// withoutServedBy drops "servedBy" from a JSON object answer: a sealed answer may reach another account's buyer,
// and the hub cannot rewrite what is sealed, so this node's configured name never goes inside it.
func withoutServedBy(out json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(out, &m) != nil {
		return out
	}
	if _, ok := m["servedBy"]; !ok {
		return out
	}
	delete(m, "servedBy")
	b, err := json.Marshal(m)
	if err != nil {
		return out
	}
	return b
}
