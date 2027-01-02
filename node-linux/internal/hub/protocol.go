// SPDX-License-Identifier: Apache-2.0

// Package hub is the node's side of the hub: the WebSocket node protocol (docs/NODE_PROTOCOL.md), pairing
// (docs/PAIRING.md: pairing codes and the RFC 8628-style device flow), the hub pin, and TLS certificate pinning.
package hub

import (
	"context"
	"encoding/json"

	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/sealing"
)

// Frame types (docs/NODE_PROTOCOL.md).
const (
	TypeHello       = "hello"
	TypeWelcome     = "welcome"
	TypeHeartbeat   = "heartbeat"
	TypeRun         = "run"
	TypeResult      = "result"
	TypeBenchmark   = "benchmark"
	TypeRecipes     = "recipes"
	TypeRecipeSt    = "recipeStatus"
	TypeApproval    = "approval"
	TypeTickets     = "tickets"
	TypeRevocations = "revocations" // hub → node, the current signed revocation list (docs/REVOCATION.md)
	TypeChunk       = "chunk"       // node → hub, one partial answer of a streamed run
	TypeCancel      = "cancel"      // hub → node, stop a run
)

// MaxFrame is the largest frame the hub takes from a node; a larger one ends the link (docs/NODE_PROTOCOL.md, "Limits").
const MaxFrame = 16 << 20

// Protocol features this node may announce in hello (docs/NODE_PROTOCOL.md, "Chat models and streaming").
const (
	FeatureChatStream = "chat-stream"
	FeatureCancel     = "cancel"
	// FeatureSealedChat: the node answers sealed runs of its chat models, in one piece (docs/E2E.md §6, "Sealed chat").
	FeatureSealedChat = "sealed-chat"
	// FeatureSealAlias: a sealed run's "bind" says which one name it is bound to, the welcome's node or its
	// sealAlias (docs/E2E.md §3, "Seller alias"); the inner answer never carries this node's configured name.
	FeatureSealAlias = "seal-alias"
	// FeaturePerBuyerKeys: the node answers a jobKeyFor with a job key and device key derived for that buyer
	// pseudonym, and opens a sealed run that carries "buyer" with that buyer's keys, bound to the run's "alias"
	// (docs/E2E.md §3, "Per-buyer keys").
	FeaturePerBuyerKeys = "per-buyer-keys"
	// FeatureRevocations: the node applies signed revocation lists and their max-age rule (docs/REVOCATION.md).
	FeatureRevocations = "revocations"
)

// Sealed-run bindings (Run.Bind).
const (
	BindName  = "name"
	BindAlias = "alias"
)

// Hub close codes after which reconnecting quickly would not help.
const (
	CloseBadHello = 4400
	CloseRevoked  = 4401
	CloseTimeout  = 4408
	CloseReplaced = 4409
	CloseTooMany  = 4429
)

// Model is one model in hello / heartbeat.
type Model struct {
	ID       string          `json:"id"`
	Version  string          `json:"version"`
	Task     string          `json:"task"`
	Backend  *string         `json:"backend"` // null until loaded
	State    string          `json:"state"`   // unloaded | loading | loaded | error
	Name     string          `json:"name,omitempty"`
	MemoryMB int             `json:"memoryMB,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
	// Local marks a chat model that serves only its owner: one of config.json, which no signed package backs, or a
	// package's while its llama-server may not serve others.
	Local bool `json:"local,omitempty"`
	// ManifestSHA256 is the SHA-256 of the signed manifest.json the model was loaded from; the hub shares a chat
	// model with other owners only when it equals the manifest in its package store (docs/LLM.md, "Shared serving").
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
}

// Hello is the first frame. Probe is the optional full device probe (docs/DEVICE_PROBE.md); hubs that do not know
// it ignore it.
type Hello struct {
	Type       string       `json:"type"`
	Name       string       `json:"name"`
	AppVersion string       `json:"appVersion"`
	Models     []Model      `json:"models"`
	Device     probe.Facts  `json:"device"`
	Probe      *probe.Probe `json:"probe,omitempty"`
	// Protections: the guest policy this node enforces (docs/NODE_PROTOCOL.md); the hub's market offers only
	// nodes that report one to other owners.
	Protections *Protections `json:"protections,omitempty"`
	// Features are the optional protocol extensions this node supports (the Feature constants).
	Features []string `json:"features,omitempty"`
	// JobKey: the signed job key for end-to-end sealing (docs/E2E.md); hubs that predate it ignore it.
	JobKey *sealing.JobKey `json:"jobKey,omitempty"`
}

// Protections reports the owner protections (the guest policy) and whether the node serves now.
type Protections struct {
	RequireCharging bool    `json:"requireCharging"` // policy.requireAC
	RequireIdle     bool    `json:"requireIdle"`
	IdleMinutes     float64 `json:"idleMinutes"`
	MaxTempC        float64 `json:"maxTempC,omitempty"`
	AllowMetered    bool    `json:"allowMetered"` // a Linux node does not tell metered links apart: always true
	Serving         bool    `json:"serving"`
	Reason          string  `json:"reason,omitempty"`
}

// Welcome answers hello.
type Welcome struct {
	Type         string `json:"type"`
	Hub          string `json:"hub"`
	HeartbeatSec int    `json:"heartbeatSec"`
	Node         string `json:"node,omitempty"`
	MaxInFlight  int    `json:"maxInFlight,omitempty"`
	Pending      bool   `json:"pending,omitempty"`
	// LAN: the hub's LAN endpoints, dialled before the public URL (docs/NODE_PROTOCOL.md "LAN-first").
	LAN []Endpoint `json:"lan,omitempty"`
	// SealingNonce: sign it with the sealing device key and answer a JobKeyProof (docs/E2E.md §2).
	SealingNonce string `json:"sealingNonce,omitempty"`
	// SealAlias (only when the hello listed FeatureSealAlias): the opaque name other accounts know this node by.
	SealAlias string `json:"sealAlias,omitempty"`
	// Revocations: the hub publishes signed revocation lists; the node then fails closed for other owners while
	// its list is missing or stale (docs/REVOCATION.md).
	Revocations bool `json:"revocations,omitempty"`
	// RoutesOnServing: this hub sends jobs only to nodes whose protections say "serving": true, so a waiting node may
	// report its models to it.
	RoutesOnServing bool `json:"routesOnServing,omitempty"`
}

// JobKeyProof proves the node holds the device key of the job key in its hello (v2: bound to the hub's name).
type JobKeyProof struct {
	Type string `json:"type"`
	KID  string `json:"kid"`
	Sig  string `json:"sig"`
}

// JobKeyStatus is the hub's answer to a JobKeyProof: status "active" or "refused" (with a reason).
type JobKeyStatus struct {
	Type   string `json:"type"`
	KID    string `json:"kid"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// End-to-end sealing frames.
const (
	TypeJobKeyProof  = "jobKeyProof"  // node → hub
	TypeJobKeyStatus = "jobKeyStatus" // hub → node
	TypeJobKeyFor    = "jobKeyFor"    // hub → node: the job key for one buyer pseudonym (FeaturePerBuyerKeys)
	TypeBuyerJobKey  = "buyerJobKey"  // node → hub: the answer, a v2 bundle and its proof
)

// JobKeyFor asks for the job key shown to one buyer pseudonym.
type JobKeyFor struct {
	Type  string `json:"type"`
	Buyer string `json:"buyer"`
	Nonce string `json:"nonce"`
}

// BuyerJobKey answers a JobKeyFor: the v2 bundle signed by the buyer's derived device key and that key's proof of
// possession (sealing.BuyerProofMessage), or Error.
type BuyerJobKey struct {
	Type   string          `json:"type"`
	Buyer  string          `json:"buyer"`
	Nonce  string          `json:"nonce,omitempty"`
	JobKey *sealing.JobKey `json:"jobKey,omitempty"`
	Sig    string          `json:"sig,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Heartbeat refreshes models and queue depth.
type Heartbeat struct {
	Type        string          `json:"type"`
	Models      []Model         `json:"models"`
	Queue       int             `json:"queue"`
	Protections *Protections    `json:"protections,omitempty"`
	JobKey      *sealing.JobKey `json:"jobKey,omitempty"` // only after a rotation (missing = unchanged)
}

// Run is one job.
type Run struct {
	Type        string          `json:"type"`
	ID          json.RawMessage `json:"id"` // a string, or a number
	Model       string          `json:"model"`
	ContentType string          `json:"contentType"`
	BodyB64     string          `json:"bodyB64"`
	// Stream: send Chunk frames before the result (only to nodes that announced FeatureChatStream).
	Stream bool `json:"stream,omitempty"`
	// Bind, on a sealed run: BindAlias = bound to the welcome's sealAlias, anything else = to its node name.
	Bind string `json:"bind,omitempty"`
	// Buyer and Alias (FeaturePerBuyerKeys): the run is sealed to that buyer pseudonym's keys and bound to Alias.
	Buyer string `json:"buyer,omitempty"`
	Alias string `json:"alias,omitempty"`
	// OtherOwner: the job comes from another owner (market, groups, credits; docs/REVOCATION.md).
	// A hub that publishes lists always sends it; a node with a list treats a missing field as true.
	OtherOwner *bool `json:"otherOwner,omitempty"`
}

type otherOwnerKey struct{}

// WithOtherOwner marks ctx with the run frame's "otherOwner" (nil: the frame did not say).
func WithOtherOwner(ctx context.Context, other *bool) context.Context {
	return context.WithValue(ctx, otherOwnerKey{}, other)
}

// OtherOwner reports whether the job ctx belongs to is for another owner; known is false when nobody said.
func OtherOwner(ctx context.Context) (other, known bool) {
	v, _ := ctx.Value(otherOwnerKey{}).(*bool)
	if v == nil {
		return false, false
	}
	return *v, true
}

// Revocations is the hub's revocations frame: the current signed list (null when it has none).
type Revocations struct {
	Type string          `json:"type"`
	List json.RawMessage `json:"list"`
}

// Chunk is one partial answer of a streamed run: Data is an OpenAI chat.completion.chunk object.
type Chunk struct {
	Type string          `json:"type"`
	ID   json.RawMessage `json:"id"`
	Data json.RawMessage `json:"data"`
}

// Cancel asks the node to stop run ID (the hub's caller went away).
type Cancel struct {
	Type string          `json:"type"`
	ID   json.RawMessage `json:"id"`
}

// Usage is the token count of a run (chat models).
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Result answers a run.
type Result struct {
	Type       string          `json:"type"`
	ID         json.RawMessage `json:"id"`
	Status     int             `json:"status"`
	Body       json.RawMessage `json:"body"`
	RetryAfter int             `json:"retryAfter,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
}

// BenchResult is one model × backend measurement.
type BenchResult struct {
	Model   string   `json:"model"`
	Version string   `json:"version"`
	Backend *string  `json:"backend"`
	Status  string   `json:"status"` // works | tweaks | fails
	P50MS   *float64 `json:"p50ms"`
	P95MS   *float64 `json:"p95ms"`
	Notes   string   `json:"notes"`
	Samples int      `json:"samples,omitempty"`
}

// Benchmark reports measurements.
type Benchmark struct {
	Type    string        `json:"type"`
	Results []BenchResult `json:"results"`
}

// Recipes pushes the signed recipes matching the node, best first.
type Recipes struct {
	Type    string            `json:"type"`
	Recipes []json.RawMessage `json:"recipes"`
}

// RecipeStatus reports applying a recipe.
type RecipeStatus struct {
	Type    string `json:"type"`
	Recipe  string `json:"recipe"`
	Version int    `json:"version"`
	Status  string `json:"status"` // applied | failed | skipped
	Notes   string `json:"notes,omitempty"`
}

// Approval tells a pending node it was approved.
type Approval struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// ErrorBody is the API error object.
func ErrorBody(code, msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return b
}
