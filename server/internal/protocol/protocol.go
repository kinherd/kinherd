// SPDX-License-Identifier: Apache-2.0

// Package protocol defines the JSON text frames exchanged over the node WebSocket (GET /v1/nodes/connect). The
// shapes are fixed by docs/NODE_PROTOCOL.md, which the Android node implements: fields may be added (optional,
// omitted when empty) but never renamed or removed.
package protocol

import (
	"encoding/json"
	"errors"

	"kinherd.dev/hub/server/sealing"
)

// Message types.
const (
	TypeHello       = "hello"        // node → hub, first frame
	TypeWelcome     = "welcome"      // hub → node, answer to hello
	TypeHeartbeat   = "heartbeat"    // node → hub, every heartbeatSec
	TypeRun         = "run"          // hub → node, one inference request
	TypeResult      = "result"       // node → hub, answer to run
	TypeBenchmark   = "benchmark"    // node → hub, compatibility results
	TypeRecipes     = "recipes"      // hub → node, signed recipes matching the node's device (best first)
	TypeRecipeSt    = "recipeStatus" // node → hub, outcome of applying a recipe
	TypeApproval    = "approval"     // hub → node, a pending node was approved
	TypeTickets     = "tickets"      // hub → node, the ticket keys changed (docs/DIRECT.md)
	TypeDirectUse   = "directUsage"  // node → hub, requests served directly for tickets (docs/DIRECT.md)
	TypeRevocations = "revocations"  // hub → node, the current signed revocation list (docs/REVOCATION.md)
	TypeTrust       = "trust"        // hub → node, the signed trust-update chain (docs/RECIPES.md, key rotation)
	TypeChunk       = "chunk"        // node → hub, one partial result of a streamed run (feature FeatureChatStream)
	TypeCancel      = "cancel"       // hub → node, the caller of a run went away: stop it (optional; nodes may ignore it)
)

// Features a node may list in hello "features" (docs/NODE_PROTOCOL.md, "Chat models and streaming"). A hub uses a
// feature only with nodes that announced it, so older nodes keep working unchanged.
const (
	// FeatureChatStream: the node answers a run with "stream": true by "chunk" frames before its "result".
	FeatureChatStream = "chat-stream"
	// FeatureCancel: the node stops a run when the hub sends {"type":"cancel","id":…}.
	FeatureCancel = "cancel"
	// FeatureSealAlias: the node opens a sealed run bound to the welcome's "sealAlias" when the run's "bind" says
	// "alias", and to its name otherwise, never both (docs/E2E.md §3, "Seller alias"); inside a sealed answer it
	// reports as "servedBy" the name the request was bound to.
	FeatureSealAlias = "seal-alias"
	// FeaturePerBuyerKeys: the node answers "jobKeyFor" with a v2 bundle and proof for that buyer pseudonym, and
	// opens a sealed run that carries "buyer" with that buyer's derived job keys, bound to the run's "alias"
	// (docs/E2E.md §3, "Per-buyer keys"). The hub uses it only together with FeatureSealAlias.
	FeaturePerBuyerKeys = "per-buyer-keys"
	// FeatureRevocations: the node applies signed revocation lists and their max-age rule (docs/REVOCATION.md). Once
	// the hub publishes lists, other owners' jobs go only to nodes that announced it.
	FeatureRevocations = "revocations"
	// FeatureSealedOthers: the node runs a chat of another owner only when it came sealed, and refuses an unsealed one
	// with 403. The hub sends it none.
	FeatureSealedOthers = "sealed-others"
)

// TaskChat is the model task of chat (LLM) models: run bodies are OpenAI chat completion requests
// (ContentTypeChat) and answers OpenAI chat.completion objects.
const TaskChat = "chat"

// ContentTypeChat is the run content type of a chat completion request.
const ContentTypeChat = "application/json"

// End-to-end sealing frames (docs/E2E.md §2).
const (
	TypeJobKeyProof  = "jobKeyProof"  // node → hub, proof of possession of the sealing device key
	TypeJobKeyStatus = "jobKeyStatus" // hub → node, the answer to a jobKeyProof
	TypeJobKeyFor    = "jobKeyFor"    // hub → node, asks for the job key of one buyer pseudonym (FeaturePerBuyerKeys)
	TypeBuyerJobKey  = "buyerJobKey"  // node → hub, the answer to a jobKeyFor: a v2 bundle and its proof
)

// Envelope reads only the type of a frame.
type Envelope struct {
	Type string `json:"type"`
}

// Model is one model a node offers. id, version, task, backend and state are the protocol fields; name, memoryMB,
// input and output are optional extras (the phone hub's /v1/models carries them).
type Model struct {
	ID       string          `json:"id"`
	Version  string          `json:"version"`
	Task     string          `json:"task"`
	Backend  string          `json:"backend"`
	State    string          `json:"state"`
	Name     string          `json:"name,omitempty"`
	MemoryMB int             `json:"memoryMB,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
	// Local (optional) marks a model that is for the node's owner only now: one from a local file that no signed package
	// backs, or a package's chat model that is not loaded or whose llama-server may not serve others.
	Local bool `json:"local,omitempty"`
	// ManifestSHA256 (optional) is the SHA-256 of the signed manifest.json the node loaded the model from. A chat
	// model is offered to other owners only when it equals the manifest of id@version in the hub's package store
	// (docs/LLM.md, "Shared serving").
	ManifestSHA256 string `json:"manifestSha256,omitempty"`
}

// Device describes the node's hardware. abi, osVersion, sdkInt, cpus and diskReadMBps are optional extras used to match recipes
// (docs/RECIPES.md): abi is the primary ABI (Build.SUPPORTED_ABIS[0]) or the whole list, osVersion the OS release
// ("14"), sdkInt the Android API level.
type Device struct {
	Manufacturer string     `json:"manufacturer"`
	Model        string     `json:"model"`
	SoC          string     `json:"soc"`
	OS           string     `json:"os"`
	RAMMB        int        `json:"ramMB"`
	Accelerators []string   `json:"accelerators"`
	ABI          StringList `json:"abi,omitempty"`
	OSVersion    string     `json:"osVersion,omitempty"`
	SDKInt       int        `json:"sdkInt,omitempty"`
	CPUs         int        `json:"cpus,omitempty"`
	// DiskReadMBps (optional) is the sequential read speed of the volume of the node's model files (MB/s).
	DiskReadMBps int `json:"diskReadMBps,omitempty"`
}

// StringList accepts a JSON string or an array of strings (and is written as an array).
type StringList []string

// UnmarshalJSON accepts "x", ["x", …] or null.
func (l *StringList) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*l = nil
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*l = StringList{s}
		return nil
	}
	var a []string
	if err := json.Unmarshal(b, &a); err != nil {
		return errors.New("want a string or an array of strings")
	}
	*l = a
	return nil
}

// Hello is the node's first frame.
type Hello struct {
	Type       string  `json:"type"`
	Name       string  `json:"name"`
	AppVersion string  `json:"appVersion"`
	Models     []Model `json:"models"`
	Device     Device  `json:"device"`
	Direct     *Direct `json:"direct,omitempty"`
	// Probe is the node's device probe (docs/DEVICE_PROBE.md), parsed and sanitised by internal/probe.
	Probe json.RawMessage `json:"probe,omitempty"`
	// Protections are the owner protections the node enforces (docs/NODE_PROTOCOL.md); nil = none reported (an
	// older node): its market listings are not offered to other owners.
	Protections *Protections `json:"protections,omitempty"`
	// Features are optional protocol extensions the node supports (FeatureChatStream, …); unknown ones are ignored.
	Features []string `json:"features,omitempty"`
	// JobKey is the node's signed job key for end-to-end sealing (docs/E2E.md); nil = the node takes no sealed runs.
	JobKey *sealing.JobKey `json:"jobKey,omitempty"`
}

// Protections describes when a node pauses serving to protect its owner's device, and whether it serves now.
// Every field is optional; a node reports the rules it actually enforces.
type Protections struct {
	RequireCharging bool    `json:"requireCharging"`      // serves only on external power (Linux: requireAC)
	RequireIdle     bool    `json:"requireIdle"`          // serves only while the owner is away
	IdleMinutes     float64 `json:"idleMinutes"`          // … for this long (Android: screen off; Linux: no input, no CPU load)
	ScreenOff       bool    `json:"screenOff,omitempty"`  // idle means the screen is off (Android)
	MaxThermal      string  `json:"maxThermal,omitempty"` // pauses at this PowerManager thermal status or worse (Android)
	MaxTempC        float64 `json:"maxTempC,omitempty"`   // pauses at this temperature (Linux)
	AllowMetered    bool    `json:"allowMetered"`         // also serves on metered / mobile data
	Serving         bool    `json:"serving"`              // the rules are met now
	Reason          string  `json:"reason,omitempty"`     // why paused
}

// Direct advertises the node's LAN HTTPS endpoints for direct connections (docs/DIRECT.md), in hello and
// heartbeat. In a heartbeat nil means unchanged and an empty endpoint list withdraws the advertisement.
type Direct struct {
	Endpoints  []string `json:"endpoints"`
	CertSha256 string   `json:"certSha256"`
	Subnets    []string `json:"subnets,omitempty"`
}

// TicketKey is one Ed25519 ticket public key: keyId (first 16 hex of SHA-256 of the raw key) and the raw key in
// standard base64.
type TicketKey struct {
	KeyID     string `json:"keyId"`
	PublicKey string `json:"publicKey"`
}

// Tickets tells connected nodes that the ticket keys changed (hub → node, optional; the welcome carries the same
// fields).
type Tickets struct {
	Type       string      `json:"type"`
	Tickets    *TicketKey  `json:"tickets,omitempty"`
	TicketKeys []TicketKey `json:"ticketKeys"`
}

// DirectUsage reports requests a node served directly for tickets (node → hub, batched).
type DirectUsage struct {
	Type  string            `json:"type"`
	Items []DirectUsageItem `json:"items"`
}

// DirectUsageItem is one direct request. At is unix seconds (an RFC 3339 string is accepted too); IP is optional.
// Seq is the use number (1 … uses) of a multi-use ticket, assigned by the node; absent means 1.
type DirectUsageItem struct {
	Jti    string `json:"jti"`
	Seq    int    `json:"seq,omitempty"`
	Sub    string `json:"sub"`
	Model  string `json:"model"`
	Status int    `json:"status"`
	MS     int64  `json:"ms"`
	Bytes  int64  `json:"bytes"`
	// BytesOut (optional): the size of the response body the node sent.
	BytesOut int64           `json:"bytesOut,omitempty"`
	At       json.RawMessage `json:"at,omitempty"`
	IP       string          `json:"ip,omitempty"`
	// Receipt is the client's X-Use-Receipt header of this use, verbatim, and BodySha256 the hex SHA-256 of the
	// request body the node received (docs/DIRECT.md §5); required for priced tickets to be charged.
	Receipt    string `json:"receipt,omitempty"`
	BodySha256 string `json:"bodySha256,omitempty"`
	// Usage (optional): tokens of this use, counted against the key's token limits like relayed runs.
	Usage *Usage `json:"usage,omitempty"`
}

// Welcome answers a valid hello. Node (the name the hub registered it under, from its key) and MaxInFlight are
// optional extras.
type Welcome struct {
	Type         string `json:"type"`
	Hub          string `json:"hub"`
	HeartbeatSec int    `json:"heartbeatSec"`
	Node         string `json:"node,omitempty"`
	MaxInFlight  int    `json:"maxInFlight,omitempty"`
	// Pending: the node was paired but an admin has not approved it yet; it gets no jobs or recipes until an
	// {"type":"approval","status":"approved"} frame arrives.
	Pending bool `json:"pending,omitempty"`
	// Tickets is the key that signs direct-connection tickets now; TicketKeys every key a node should accept
	// (active first). Both omitted when direct connections are off (docs/DIRECT.md).
	Tickets    *TicketKey  `json:"tickets,omitempty"`
	TicketKeys []TicketKey `json:"ticketKeys,omitempty"`
	// LAN lists the hub's LAN endpoints (lan.urls), best first: nodes remember them and dial them before the
	// public URL, pinning certSha256 when given (docs/NODE_PROTOCOL.md "LAN-first"). Omitted when none.
	LAN []LANEndpoint `json:"lan,omitempty"`
	// SealingNonce (only when the hello carried a valid jobKey): the node signs it with its device key and sends a
	// JobKeyProof; the job key is routed to only after that (docs/E2E.md §2).
	SealingNonce string `json:"sealingNonce,omitempty"`
	// SealAlias (only for a node that announced FeatureSealAlias): the opaque, stable name other accounts know this
	// node by. A sealed run with "bind": "alias" is bound to it, any other to Node (docs/E2E.md §3, "Seller alias").
	SealAlias string `json:"sealAlias,omitempty"`
	// RoutesOnServing: this hub routes jobs (and lists market offers) only to nodes whose protections say
	// "serving": true, so a paused node may keep reporting its models. Absent on older hubs, which route to any node
	// that lists a model: a paused node reports none to them (docs/NODE_PROTOCOL.md, "Owner protections").
	RoutesOnServing bool `json:"routesOnServing,omitempty"`
	// Revocations: this hub publishes signed revocation lists (docs/REVOCATION.md). A node then refuses runs for
	// other owners while its list is missing, expired or not confirmed by the hub for longer than its max age.
	Revocations bool `json:"revocations,omitempty"`
}

// JobKeyProof proves a node holds the device key of the job key it advertised: Sig is base64 of the device key's
// signature over sealing.ProofMessage(welcome.hub, welcome.sealingNonce, KID) (v2: bound to the hub's name).
type JobKeyProof struct {
	Type string `json:"type"`
	KID  string `json:"kid"`
	Sig  string `json:"sig"`
}

// JobKeyStatus answers a JobKeyProof (hub → node): Status JobKeyActive (sealed runs are routed to the key) or
// JobKeyRefused with a Reason. Nodes show it and retry a refused or unanswered proof once.
type JobKeyStatus struct {
	Type   string `json:"type"`
	KID    string `json:"kid"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// JobKeyFor asks a node with FeaturePerBuyerKeys for the job key it shows one buyer (hub → node). Buyer is the
// pseudonym the hub made for that buyer account and this node (16–64 of [a-z0-9]); Nonce (16 random bytes,
// base64) is what the proof must sign.
type JobKeyFor struct {
	Type  string `json:"type"`
	Buyer string `json:"buyer"`
	Nonce string `json:"nonce"`
}

// BuyerJobKey answers a JobKeyFor (node → hub): JobKey is the v2 bundle signed by the device key derived for Buyer,
// Sig that key's signature over sealing.BuyerProofMessage(welcome.hub, Nonce, Buyer, JobKey.KID). Error (instead
// of both) says why the node has none.
type BuyerJobKey struct {
	Type   string          `json:"type"`
	Buyer  string          `json:"buyer"`
	Nonce  string          `json:"nonce,omitempty"`
	JobKey *sealing.JobKey `json:"jobKey,omitempty"`
	Sig    string          `json:"sig,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// JobKeyStatus values.
const (
	JobKeyActive  = "active"
	JobKeyRefused = "refused"
)

// LANEndpoint is one LAN address of the hub's node endpoint (always wss://).
type LANEndpoint struct {
	URL        string `json:"url"`
	CertSha256 string `json:"certSha256,omitempty"`
}

// Approval tells a pending node that an admin approved it (hub → node, optional).
type Approval struct {
	Type   string `json:"type"`
	Status string `json:"status"` // approved
}

// Heartbeat refreshes the node's models and queue depth. Models nil = unchanged.
type Heartbeat struct {
	Type   string  `json:"type"`
	Models []Model `json:"models"`
	Queue  int     `json:"queue"`
	Direct *Direct `json:"direct,omitempty"`
	// Protections: nil = unchanged (the current state, e.g. after the owner changed a rule or the node paused).
	Protections *Protections `json:"protections,omitempty"`
	// JobKey: nil = unchanged (a node sends it after rotating its job key, docs/E2E.md).
	JobKey *sealing.JobKey `json:"jobKey,omitempty"`
}

// Run asks the node to run one model on one body.
type Run struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	Model       string `json:"model"`
	ContentType string `json:"contentType"`
	BodyB64     string `json:"bodyB64"`
	// Path is how the request reached this node through the hub: PathHubLAN (client → hub and hub → node both
	// on the owner's LAN) or PathHubPublic. Informational (the node may show "Local ✓ / Not on your network"); absent
	// from hubs before it.
	Path string `json:"path,omitempty"`
	// Stream asks for "chunk" frames before the result; sent only to nodes with FeatureChatStream.
	Stream bool `json:"stream,omitempty"`
	// Bind, on a sealed run sent to a node with FeatureSealAlias, is the one name the request was bound to:
	// BindName (the welcome's node) or BindAlias (the welcome's sealAlias). The node opens the request with that
	// name only and never falls back to the other (docs/E2E.md §3, "Seller alias"). Absent means BindName.
	Bind string `json:"bind,omitempty"`
	// Buyer, on a sealed run to a node with FeaturePerBuyerKeys, is the buyer pseudonym whose derived job keys the
	// request is sealed to; Alias is then the name the request is bound to (Bind is BindAlias), that buyer's alias
	// for the node. The node opens it with that buyer's keys and that name only (docs/E2E.md §3, "Per-buyer keys").
	Buyer string `json:"buyer,omitempty"`
	Alias string `json:"alias,omitempty"`
	// OtherOwner: the request comes from another owner than the node's (market, groups, credits). A node whose
	// revocation list is missing or stale refuses such runs (docs/REVOCATION.md).
	OtherOwner bool `json:"otherOwner"` // always sent: a node that holds a list treats a missing field as true
}

// Sealed-run bindings (Run.Bind).
const (
	BindName  = "name"
	BindAlias = "alias"
)

// Chunk is one partial answer of a streamed run (node → hub). Data is one OpenAI chat.completion.chunk object;
// the final "result" with the same id ends the run.
type Chunk struct {
	Type string          `json:"type"`
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

// Cancel tells the node that the hub no longer waits for run ID (hub → node).
type Cancel struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// How a request was served (docs/SERVER.md, "Local only and the path indicator"). The first three are local: the
// request and the node path never left the owner's LAN.
const (
	PathIPC           = "ipc"            // same device, Binder IPC (Android client library)
	PathDirectLAN     = "direct-lan"     // straight to a node's private LAN endpoint with a hub ticket
	PathHubLAN        = "hub-lan"        // relayed by the hub; client → hub and hub → node both over the LAN
	PathHubPublic     = "hub-public"     // relayed by the hub, but the client or the node link used the public URL
	PathDirectPublic  = "direct-public"  // a direct endpoint that is not a private address
	PathCloudProvider = "cloud-provider" // the OpenAI-compatible passthrough to a configured upstream provider
)

// PathLocal reports whether detail is one of the local paths.
func PathLocal(detail string) bool {
	return detail == PathIPC || detail == PathDirectLAN || detail == PathHubLAN
}

// PathClass is "local" or "cloud" for a path detail.
func PathClass(detail string) string {
	if PathLocal(detail) {
		return "local"
	}
	return "cloud"
}

// Result answers a Run with the HTTP status and JSON body the node's own API would have returned.
// RetryAfter (seconds, optional) becomes the Retry-After header of a 429/503.
type Result struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Status     int             `json:"status"`
	Body       json.RawMessage `json:"body"`
	RetryAfter int             `json:"retryAfter,omitempty"`
	// Usage (optional) is the tokens the run consumed, for token limits and the OpenAI "usage" object. Nodes that
	// do not count tokens (vision models) omit it; such runs count no tokens.
	Usage *Usage `json:"usage,omitempty"`
}

// Usage is the token count of one run.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// MaxTokens bounds one reported count (larger values are ignored as bogus).
const MaxTokens = 100_000_000

// Valid reports whether u is a usable count (both parts 0 … MaxTokens).
func (u *Usage) Valid() bool {
	return u != nil && u.InputTokens >= 0 && u.OutputTokens >= 0 && u.InputTokens <= MaxTokens && u.OutputTokens <= MaxTokens
}

// Total is input + output tokens.
func (u *Usage) Total() int64 { return u.InputTokens + u.OutputTokens }

// BenchResult is one model × backend measurement on the node's own device.
type BenchResult struct {
	Model    string   `json:"model"`
	Version  string   `json:"version"`
	Backend  string   `json:"backend"`
	Status   string   `json:"status"` // works | tweaks | fails
	P50MS    *float64 `json:"p50ms"`
	P95MS    *float64 `json:"p95ms"`
	Notes    string   `json:"notes"`
	Accuracy string   `json:"accuracy,omitempty"`
	Tweaks   string   `json:"tweaks,omitempty"`
}

// Benchmark reports measurements; the hub files them in the compatibility registry.
type Benchmark struct {
	Type    string        `json:"type"`
	Results []BenchResult `json:"results"`
}

// Recipes pushes the signed recipes that match the node's device, best match first (after the welcome, and again
// whenever the hub's recipes change). Each element is the recipe document exactly as signed.
type Recipes struct {
	Type    string            `json:"type"`
	Recipes []json.RawMessage `json:"recipes"`
}

// Trust carries the hub's signed trust updates (publisher key rotation), oldest first. The node applies the ones
// newer than its own serial that its trusted keys signed; sent after the welcome (before recipes) and again when
// an admin uploads an update.
type Trust struct {
	Type    string            `json:"type"`
	Updates []json.RawMessage `json:"updates"`
}

// Revocations carries the hub's current signed revocation list (docs/REVOCATION.md): after the welcome (after
// trust, before recipes) and again when an admin uploads one. List is null when the hub has none.
type Revocations struct {
	Type string          `json:"type"`
	List json.RawMessage `json:"list"`
}

// RecipeStatus reports the outcome of applying one recipe: applied | failed | skipped.
type RecipeStatus struct {
	Type    string `json:"type"`
	Recipe  string `json:"recipe"`
	Version int    `json:"version"`
	Status  string `json:"status"`
	Notes   string `json:"notes,omitempty"`
}

// WebSocket close codes the hub uses (4000-4999 are application codes).
const (
	CloseBadHello = 4400 // first frame was not a valid hello
	CloseReplaced = 4409 // the same node connected again; this connection is superseded
	CloseTimeout  = 4408 // no traffic for offlineSec
	CloseTooMany  = 4429 // node limit reached
	CloseHubStops = 1001 // going away (hub shutting down)
)
