// SPDX-License-Identifier: Apache-2.0

// Package config loads the hub's YAML config file and applies AIGW_* environment overrides. Every option is
// documented in docs/SERVER.md and config.example.yaml.
package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/net/publicsuffix"

	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/signing"
)

// Config is the whole hub configuration.
type Config struct {
	Name string `yaml:"name"`
	// BrandName is the product name the account and admin pages show (default "Kinherd"). A hosted
	// service sets its own name here; the hub's own name (Name) stays an internal identifier.
	BrandName             string        `yaml:"brandName"`
	Listen                string        `yaml:"listen"`
	TLS                   TLS           `yaml:"tls"`
	LAN                   LAN           `yaml:"lan"`
	DataDir               string        `yaml:"dataDir"`
	DBPath                string        `yaml:"dbPath"`
	AdminKey              string        `yaml:"adminKey"`
	OperatorKeys          []OperatorKey `yaml:"operatorKeys"`
	KeyPepper             string        `yaml:"keyPepper"`
	TrustedProxies        []string      `yaml:"trustedProxies"`
	TrustCFConnectingIP   bool          `yaml:"trustCFConnectingIP"`
	CloudflarePrefixes    []string      `yaml:"cloudflarePrefixes"`
	MaxBodyMB             int           `yaml:"maxBodyMB"`
	DefaultRatePerMinute  int           `yaml:"defaultRatePerMinute"`
	DefaultEmbeddingModel string        `yaml:"defaultEmbeddingModel"`
	Timeouts              Timeouts      `yaml:"timeouts"`
	Nodes                 Nodes         `yaml:"nodes"`
	Audit                 Audit         `yaml:"audit"`
	Log                   Log           `yaml:"log"`
	Admin                 Admin         `yaml:"admin"`
	OpenAI                OpenAI        `yaml:"openai"`
	SeedPath              string        `yaml:"seedPath"`
	MetricsAddr           string        `yaml:"metricsAddr"`
	Public                Public        `yaml:"public"`
	PublicBase            string        `yaml:"publicBase"`
	Packages              Packages      `yaml:"packages"`
	Releases              Releases      `yaml:"releases"`
	Trust                 Trust         `yaml:"trust"`
	Pairing               Pairing       `yaml:"pairing"`
	RequireNodeApproval   bool          `yaml:"requireNodeApproval"`
	Direct                Direct        `yaml:"direct"`
	Market                Market        `yaml:"market"`
	Accounts              Accounts      `yaml:"accounts"`
	Groups                Groups        `yaml:"groups"`
	Alerts                Alerts        `yaml:"alerts"`
	Events                Events        `yaml:"events"`
	Web                   Web           `yaml:"web"`
	Sealing               Sealing       `yaml:"sealing"`
	Tokens                Tokens        `yaml:"tokens"`
	// Hosted is the privacy mode for a hub that serves accounts of people who do not run it (docs/SERVER.md,
	// "Hosted mode"): payloads are relayed sealed only, the plaintext OpenAI- and Anthropic-compatible endpoints,
	// the LAN listener, mDNS, the marketplace and audit.jsonl are off, stored client IPs are truncated and
	// retention is short. It also changes the defaults HostedDefaults lists.
	Hosted bool `yaml:"hosted"`

	// Parsed by Validate.
	TrustedPrefixes    []netip.Prefix      `yaml:"-"`
	CloudflareNetworks []netip.Prefix      `yaml:"-"` // nil unless TrustCFConnectingIP
	PublisherKeys      []ed25519.PublicKey `yaml:"-"`
}

// Direct configures direct connections: POST /v1/route hands clients signed tickets for nearby nodes
// (docs/DIRECT.md).
type Direct struct {
	Enabled  bool `yaml:"enabled"`
	MaxNodes int  `yaml:"maxNodes"` // direct nodes per route answer
	// AllowCrossSite offers subnet-matched nodes even when the client's public IP differs from the node's (off:
	// a client must come from the node's site, so it cannot learn LAN endpoints by asserting addresses).
	AllowCrossSite bool `yaml:"allowCrossSite"`
	// TicketUses is how many requests one ticket is good for within its 60 s lifetime (1 = single use). The
	// hub lowers it per ticket to what the key's rate limit, quota and credits leave.
	TicketUses int `yaml:"ticketUses"`
}

// Market configures the credits marketplace. Prices are in credits (six decimals).
type Market struct {
	// Enabled turns the cross-owner marketplace on. Off (the default): requests only ever
	// reach the caller's own owner's nodes, nothing is offered to other owners and the market endpoints answer
	// 403 market_disabled. Credits, listings and the ledger are kept either way.
	Enabled     bool                  `yaml:"enabled"`
	FeePercent  float64               `yaml:"feePercent"`  // platform fee on every sale (changeable at runtime by the admin)
	MinPrice    float64               `yaml:"minPrice"`    // platform floor per request
	MaxPrice    float64               `yaml:"maxPrice"`    // platform ceiling per request
	ModelLimits map[string]PriceLimit `yaml:"modelLimits"` // per model id overrides of minPrice/maxPrice
	// Suggested price: credits per second of device time × class factor + energy.
	CreditsPerSecond float64            `yaml:"creditsPerSecond"`
	ClassFactors     map[string]float64 `yaml:"classFactors"` // npu, gpu, cpu
	Watts            map[string]float64 `yaml:"watts"`        // power draw while serving, per class
	EurPerKWh        float64            `yaml:"eurPerKWh"`
	CreditsPerEuro   float64            `yaml:"creditsPerEuro"`
	// HoldGraceSeconds: the unused rest of a direct ticket's hold goes back to the buyer this long after the ticket
	// expires (late usage reports still settle, against a fresh charge).
	HoldGraceSeconds int `yaml:"holdGraceSeconds"`

	// Credits (docs/CREDITS.md). PriceTable: the table the operator pushes (PUT /v1/admin/credits/prices) per model and
	// size class suggests the prices, and the owner of a device may set its own within MinPrice, MaxPrice and ModelLimits;
	// a priced listing of a model without a table price is not offered.
	PriceTable bool `yaml:"priceTable"`
	// EarnPendingHours: an earn stays pending (not spendable, reversible) this long; 0 = available at once.
	// EarnPendingYoungDays applies instead while the seller's account is younger than YoungAccountDays.
	EarnPendingHours     int `yaml:"earnPendingHours"`
	EarnPendingYoungDays int `yaml:"earnPendingYoungDays"`
	YoungAccountDays     int `yaml:"youngAccountDays"`
	// MaxEarnPerDay: credits one owner can earn per UTC day (0 = no cap); PairSharePercent: the share of it one
	// buyer can pay one seller per UTC day (0 = no per-pair cap).
	MaxEarnPerDay    float64 `yaml:"maxEarnPerDay"`
	PairSharePercent int     `yaml:"pairSharePercent"`
	// NodeInFlight: market requests of other owners one node serves at once (0 = only nodes.maxInFlight).
	NodeInFlight int `yaml:"nodeInFlight"`
	// RequireSealAlias: other accounts' devices are offered only when they bind sealed requests to their opaque
	// alias (hello feature "seal-alias", docs/E2E.md §3 "Seller alias"). Off (the default): an older node is still
	// offered, and GET /v1/sealing/keys must then name it by its real name, the only binding it opens.
	RequireSealAlias bool `yaml:"requireSealAlias"`
	// PerBuyerKeys: other accounts' devices that list the hello feature "per-buyer-keys" show each buyer account a
	// job key, device key and alias of its own (docs/E2E.md §3, "Per-buyer keys"), so buyers who compare what they
	// were given cannot link a device. Off (the default): every buyer gets the same bundle and alias, as before.
	PerBuyerKeys bool `yaml:"perBuyerKeys"`
	// RequirePerBuyerKeys (with PerBuyerKeys): other accounts' devices are offered only when they list
	// "per-buyer-keys". Own devices and devices shared in a trusted group are not affected.
	RequirePerBuyerKeys bool `yaml:"requirePerBuyerKeys"`
	// PerBuyerCache bounds the per-buyer bundles the hub keeps per node connection (default 1024);
	// PerBuyerTimeoutMS is how long a buyer's first request to a device waits for its bundle (default 3000).
	PerBuyerCache     int `yaml:"perBuyerCache"`
	PerBuyerTimeoutMS int `yaml:"perBuyerTimeoutMs"`
	// RequirePackageDigest: other accounts' devices are offered only when they say which signed package they run
	// (docs/CREDITS.md, "Only the hub's packages"). Off (the default): an Android app that does not say it is still offered.
	RequirePackageDigest bool `yaml:"requirePackageDigest"`
}

// Alerts configures budget alert webhooks (docs/SERVER.md, "Budgets, teams and alerts").
type Alerts struct {
	// AllowPrivateWebhooks lets webhook URLs use http:// and private, loopback or link-local addresses. Development
	// only: in production it would let an owner make the hub call internal services (SSRF).
	AllowPrivateWebhooks bool `yaml:"allowPrivateWebhooks"`
}

// Events configures the event outbox and its signed webhook (docs/SERVER.md, "Events and webhooks").
type Events struct {
	// RetentionDays: events older than this are pruned from the outbox and the pull feed, delivered or not.
	RetentionDays int           `yaml:"retentionDays"`
	Webhook       EventsWebhook `yaml:"webhook"`
}

// EventsWebhook is the receiver of signed events. Without a URL events are only recorded (for the pull feed).
type EventsWebhook struct {
	URL string `yaml:"url"`
	// AllowPrivate lets this one URL use http:// and a private, loopback or link-local address: the operator's own
	// receiver on an internal network. It never applies to account alert webhooks (alerts.allowPrivateWebhooks).
	AllowPrivate bool `yaml:"allowPrivate"`
	// SecretFile holds the signing secret: "whsec_" and base64 (the Standard Webhooks form), or raw text; at
	// least 24 bytes either way.
	SecretFile string `yaml:"secretFile"`

	Secret []byte `yaml:"-" json:"-"` // the HMAC key, read from SecretFile by Validate
}

// Tokens bounds how node-reported token usage counts against token limits (docs/SERVER.md, "Budgets, teams and
// alerts"): usage is the node's word, so one report never counts more than MaxPerRequest tokens.
type Tokens struct {
	MaxPerRequest int `yaml:"maxPerRequest"`
}

// PriceLimit bounds one model's price.
type PriceLimit struct {
	Min float64 `yaml:"min"`
	Max float64 `yaml:"max"`
}

// Limits returns the platform min and max price (credits) for model id.
func (m Market) Limits(id string) (float64, float64) {
	lo, hi := m.MinPrice, m.MaxPrice
	if l, ok := m.ModelLimits[id]; ok {
		if l.Min > 0 {
			lo = l.Min
		}
		if l.Max > 0 {
			hi = l.Max
		}
	}
	return lo, hi
}

// Packages configures the model package store (docs/RECIPES.md).
type Packages struct {
	Dir         string `yaml:"dir"`         // default <dataDir>/packages
	MaxUploadMB int    `yaml:"maxUploadMB"` // per file
}

// Releases configures the release store the hub distributes node installs and updates from (docs/UPDATES.md).
type Releases struct {
	Dir               string `yaml:"dir"`               // default <dataDir>/releases
	MaxFileMB         int    `yaml:"maxFileMB"`         // per file of an upload
	MaxTotalMB        int    `yaml:"maxTotalMB"`        // per upload
	DownloadsPer10Min int    `yaml:"downloadsPer10Min"` // per client IP: /downloads, /install.sh
	ManifestPer10Min  int    `yaml:"manifestPer10Min"`  // per client IP: /updates/manifest.json
}

// Web serves a static website (the product site, website/dist) from the public listener for every path no hub
// route claims (site.go). Empty SiteDir (the default), or a missing or empty directory: off, the hub answers as
// without it.
type Web struct {
	SiteDir string `yaml:"siteDir"` // read-only directory with the built site (index.html, 404.html, _astro/, …)
	// SiteOnlyHosts are host names (no port) that get the website and nothing else: on these hosts the hub serves only
	// the static site and the public endpoints the site calls (/public/v1/waitlist, estimate, registry, market and the
	// pages /public/registry and /public/market). The API, nodes, /admin, /account and downloads answer the site's 404
	// page. Defence in depth next to a proxy rule; it never widens what a host can reach.
	SiteOnlyHosts []string `yaml:"siteOnlyHosts"`
}

// Trust lists the publisher keys whose signatures on recipes and package manifests the hub accepts.
type Trust struct {
	PublisherKeys []string `yaml:"publisherKeys"` // base64 (or hex) Ed25519 public keys
	DevKey        bool     `yaml:"devKey"`        // also trust the repository's DEV seed key (seed/keys/dev-publisher.pub); default off
}

// Pairing configures POST /v1/nodes/pair.
type Pairing struct {
	AttemptsPer10Min int    `yaml:"attemptsPer10Min"` // per client IP
	MaxTTLMin        int    `yaml:"maxTTLMin"`
	HubCertSha256    string `yaml:"hubCertSha256"` // pin for nodes when a self-signed proxy terminates TLS (default: from tls.cert)
}

// Public configures the unauthenticated /public/v1 endpoints used by the product website.
type Public struct {
	Origins           []string `yaml:"origins"`           // CORS allow-list (exact origins)
	RegistryPerMinute int      `yaml:"registryPerMinute"` // per client IP
	WaitlistPerHour   int      `yaml:"waitlistPerHour"`   // per client IP
	// Device probes (docs/DEVICE_PROBE.md): POST /v1/estimate per client IP and minute, and the k-anonymity
	// threshold of the probe aggregate: a device class is published only with probes of at least ProbeMinNodes
	// distinct nodes belonging to at least ProbeMinOwners owners, received within ProbeMaxAgeDays.
	EstimatePerMinute int `yaml:"estimatePerMinute"`
	ProbeMinNodes     int `yaml:"probeMinNodes"`
	ProbeMinOwners    int `yaml:"probeMinOwners"`
	ProbeMaxAgeDays   int `yaml:"probeMaxAgeDays"`
	// RegistryMinOwners is the k of the public benchmark registry (docs/DEVICE_PROBE.md "Public benchmark
	// registry"): a device class × model × backend cell is public only with results of at least this many distinct
	// registry-trusted owners (the operator counts as one; accounts ≥ 14 days, node keys active ≥ 7 days), and shows
	// exact figures only with twice as many.
	RegistryMinOwners int  `yaml:"registryMinOwners"`
	WaitlistEnabled   bool `yaml:"waitlistEnabled"`
}

// LAN advertises the hub's LAN endpoint(s) to nodes so they connect without the internet (Cloudflare) in the
// path, with the public URL as fallback (docs/NODE_PROTOCOL.md "LAN-first"). It is zero-config: by default a
// second, TLS-only listener serving only the node endpoints starts on port 8443 (or the next free port), with a
// self-signed certificate generated in the data directory; the hub detects its LAN addresses (internal/lan),
// advertises wss://<addr>:<port> for each in welcomes and announces itself over mDNS as _aigw._tcp. Nodes pin
// the certificate, whose SHA-256 the welcome carries over the already authenticated link. LAN URLs are always
// wss://: the node token never crosses the LAN in clear. Every field is an optional override.
type LAN struct {
	// Listen is "" or "auto" (the default: :8443, falling back to a free port), "off" (no LAN listener; lan.urls
	// may then point at another TLS endpoint), or a fixed "host:port" (no fallback).
	Listen string   `yaml:"listen"`
	Cert   string   `yaml:"cert"`
	Key    string   `yaml:"key"`
	URLs   []string `yaml:"urls"` // replaces the detected addresses, e.g. wss://192.168.20.20:8443 (path defaults to /v1/nodes/connect)
	// HostAddrs are addresses (or host names) of the machine nodes should dial, advertised before the detected
	// ones: for a container with bridge/overlay networking, which cannot see the host's interfaces. Entries may
	// carry ":port" when the published port differs from the listener's.
	HostAddrs []string `yaml:"hostAddrs"`
	// Advertise is an allow list of prefixes (CIDR) for the advertised LAN endpoints; empty = all. Use it when the
	// hub has addresses in several subnets that nodes cannot all reach (AIGW_LAN_ADVERTISE, e.g. 192.168.20.0/24).
	Advertise []string `yaml:"advertise"`
	// AllInterfaces advertises every LAN interface's addresses; by default, when the machine has a default route,
	// only that interface's (AIGW_LAN_ALL_INTERFACES).
	AllInterfaces bool `yaml:"allInterfaces"`
	// AdvertisePrefixes is Advertise parsed by Validate.
	AdvertisePrefixes []netip.Prefix `yaml:"-"`
	// HostName is the container host's name (a Swarm stack can pass {{.Node.Hostname}}): resolved on the
	// LAN's DNS, its private addresses are advertised too; silently skipped when it does not resolve.
	HostName string `yaml:"hostName"`
	// MDNS announces the hub on the LAN as _aigw._tcp (default true).
	MDNS bool `yaml:"mdns"`
	// CertSha256 is the pin advertised with the URLs; default: the LAN listener's certificate, else tls.cert's,
	// else none (nodes then verify the LAN certificate against the system trust store and host name).
	CertSha256 string `yaml:"certSha256"`
}

// ListenerOff reports whether the LAN listener is disabled (lan.listen "off").
func (l LAN) ListenerOff() bool { return strings.EqualFold(strings.TrimSpace(l.Listen), "off") }

// ListenAuto reports whether the LAN listener picks its port itself ("" or "auto").
func (l LAN) ListenAuto() bool {
	v := strings.TrimSpace(l.Listen)
	return v == "" || strings.EqualFold(v, "auto")
}

// LANURLs normalises lan.urls to wss://host[:port]/path (https:// becomes wss://, the path defaults to the node
// endpoint); it refuses ws://, http:// and anything else that would send the node token in clear.
func LANURLs(raw []string) ([]string, error) {
	var out []string
	for i, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		u, err := url.Parse(r)
		if err != nil || u.Hostname() == "" {
			return nil, fmt.Errorf("lan.urls[%d]: %q is not a URL", i, r)
		}
		switch strings.ToLower(u.Scheme) {
		case "wss", "https":
		case "ws", "http":
			return nil, fmt.Errorf("lan.urls[%d]: %q is plain text; LAN endpoints must be wss:// (a TLS listener, lan.listen) so the node token never crosses the LAN in clear", i, r)
		default:
			return nil, fmt.Errorf("lan.urls[%d]: %q must be wss://host[:port]", i, r)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("lan.urls[%d]: no user info, query or fragment", i)
		}
		path := u.EscapedPath()
		if path == "" || path == "/" {
			path = "/v1/nodes/connect"
		}
		out = append(out, "wss://"+u.Host+path)
	}
	if len(out) > 4 {
		return nil, errors.New("lan.urls: at most 4")
	}
	return out, nil
}

// TLS enables HTTPS on Listen when both files are set (for direct use without a proxy).
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// Timeouts in seconds. Defaults stay under Cloudflare's 100 s proxy read timeout.
type Timeouts struct {
	ReadHeaderSec int `yaml:"readHeaderSec"`
	ReadSec       int `yaml:"readSec"`
	WriteSec      int `yaml:"writeSec"`
	IdleSec       int `yaml:"idleSec"`
	RequestSec    int `yaml:"requestSec"`
	ShutdownSec   int `yaml:"shutdownSec"`
}

// Nodes configures model nodes and routing.
type Nodes struct {
	MaxInFlight     int  `yaml:"maxInFlight"`
	HeartbeatSec    int  `yaml:"heartbeatSec"`
	PingSec         int  `yaml:"pingSec"`
	OfflineSec      int  `yaml:"offlineSec"`
	MaxNodes        int  `yaml:"maxNodes"`
	AllowHTTPSNodes bool `yaml:"allowHTTPSNodes"`
	RevalidateSec   int  `yaml:"revalidateSec"`
}

// Audit configures the request audit trail.
type Audit struct {
	JSONLPath     string `yaml:"jsonlPath"`
	RetentionDays int    `yaml:"retentionDays"`
	// UsageDays and AccountEventsDays prune daily usage rows and account events older than that (0 = keep forever,
	// the default; hosted mode: 396 and 365).
	UsageDays         int `yaml:"usageDays"`
	AccountEventsDays int `yaml:"accountEventsDays"`
}

// Log configures structured logging.
type Log struct {
	Level string `yaml:"level"`
}

// Accounts configures self-service accounts (docs/ACCOUNTS.md): passkey sign-in at /account.
type Accounts struct {
	// Enabled serves /account. Registration still follows the policy (invite by default).
	Enabled bool `yaml:"enabled"`
	// Registration is the default policy (invite, open, closed); the operator's choice in /admin/accounts wins.
	Registration string `yaml:"registration"`
	MaxAccounts  int    `yaml:"maxAccounts"`
	// RPID is the passkey relying party ID: the host of publicBase (the default) or a registrable parent domain of
	// it, so passkeys also work on sibling hosts listed in extraOrigins. It cannot change once people hold
	// passkeys: theirs are bound to it.
	RPID string `yaml:"rpID"`
	// ExtraOrigins are further https origins allowed to run passkey ceremonies (publicBase always is).
	ExtraOrigins []string `yaml:"extraOrigins"`
	// SignupURL is where a person without an invite is sent to get one (a hosted service's public sign-up page).
	// Empty: the account pages tell them to ask whoever runs the service.
	SignupURL string `yaml:"signupURL"`
	// FooterLinks are the operator's links in the footer of the account pages (sign-in included): the service's
	// home, privacy and terms pages. https only, at most 6. Env: "Label=https://…,Label=https://…".
	FooterLinks []FooterLink `yaml:"footerLinks"`
	// Defaults are the limits a new account gets.
	Defaults AccountDefaults `yaml:"defaults"`
}

// FooterLink is one operator link in the account pages' footer.
type FooterLink struct {
	Label string `yaml:"label"`
	URL   string `yaml:"url"`
}

// Groups configures trusted groups (docs/GROUPS.md): accounts share devices with family and friends.
type Groups struct {
	Enabled bool `yaml:"enabled"`
	// Provision turns on provision requests (docs/PROVISION.md): a group's owner asks members to run a signed recipe.
	Provision bool `yaml:"provision"`
}

// AccountDefaults are a new account's limits.
type AccountDefaults struct {
	MaxKeys    int `yaml:"maxKeys"`
	MaxNodes   int `yaml:"maxNodes"`
	RatePerMin int `yaml:"ratePerMin"`
	DailyQuota int `yaml:"dailyQuota"`
}

// Admin configures the /admin dashboard.
type Admin struct {
	CookieSecure bool `yaml:"cookieSecure"`
	SessionHours int  `yaml:"sessionHours"`
	// AllowFrom, when set, limits where the admin key and operator keys work: the client address (as worked out
	// from trustedProxies) must be in one of these IPs or CIDR prefixes, else the key is refused like a wrong one
	// and the dashboard answers 404. Empty: from anywhere.
	AllowFrom     []string       `yaml:"allowFrom"`
	AllowPrefixes []netip.Prefix `yaml:"-"` // parsed by Validate
}

// OperatorKey is a credential for part of the admin API (docs/SERVER.md, "Operator keys"): a service that manages
// accounts for the operator gets only the scopes it needs instead of the admin key.
type OperatorKey struct {
	Name    string   `yaml:"name"`    // 1 to 32 of a-z, 0-9 and -; shown as operator:<name> in the audit log
	KeyFile string   `yaml:"keyFile"` // the secret, at least 32 characters
	Scopes  []string `yaml:"scopes"`  // auth.OperatorScopes

	Key string `yaml:"-" json:"-"` // read from KeyFile by Validate
}

// Sealing configures end-to-end sealed requests (docs/E2E.md).
type Sealing struct {
	// RatePerSec bounds sealed requests per key (each fills a slot in the node's replay cache for 10 min).
	RatePerSec int `yaml:"ratePerSec"`
	// NodeRatePerSec bounds sealed requests per node, all keys together (its replay cache holds 65 536).
	NodeRatePerSec int `yaml:"nodeRatePerSec"`
}

// OpenAI configures the optional chat-completions passthrough.
type OpenAI struct {
	Providers []Provider       `yaml:"providers"`
	Models    map[string]Alias `yaml:"models"`
	// MaxTokens caps max_tokens / max_completion_tokens of a chat request on a node (requests without one get it).
	MaxTokens int `yaml:"maxTokens"`
	// ChatTimeoutSec bounds one chat completion on a node (instead of timeouts.requestSec).
	ChatTimeoutSec int `yaml:"chatTimeoutSec"`
	// MinChatTokens is the least one chat request counts against token limits when its usage has to be estimated
	// (the node reported none, or the run was cancelled or lost midway).
	MinChatTokens int `yaml:"minChatTokens"`
}

// Provider is an upstream OpenAI-compatible API.
type Provider struct {
	Name       string            `yaml:"name"`
	BaseURL    string            `yaml:"baseURL"`
	APIKeyEnv  string            `yaml:"apiKeyEnv"`
	TimeoutSec int               `yaml:"timeoutSec"`
	Headers    map[string]string `yaml:"headers"`
	// AllowAccounts lets keys of user accounts (owner > 1) use this provider; by default only the operator's own
	// keys (and the admin key) do, since the operator pays for it.
	AllowAccounts bool `yaml:"allowAccounts"`

	APIKey string `yaml:"-"` // resolved from APIKeyEnv
}

// Alias maps a model name clients use to a provider and its upstream model name.
type Alias struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
}

// Default returns the built-in defaults.
func Default() Config {
	return Config{
		Name:                 "aigateway-hub",
		BrandName:            "Kinherd",
		Listen:               ":8080",
		DataDir:              "./data",
		TrustCFConnectingIP:  false,
		MaxBodyMB:            10,
		DefaultRatePerMinute: 120,
		Timeouts:             Timeouts{ReadHeaderSec: 10, ReadSec: 60, WriteSec: 95, IdleSec: 120, RequestSec: 60, ShutdownSec: 25},
		Nodes:                Nodes{MaxInFlight: 2, HeartbeatSec: 30, PingSec: 20, OfflineSec: 90, MaxNodes: 64, AllowHTTPSNodes: true, RevalidateSec: 60},
		Audit:                Audit{RetentionDays: 30},
		Log:                  Log{Level: "info"},
		Admin:                Admin{CookieSecure: true, SessionHours: 12},
		Accounts: Accounts{Enabled: true, Registration: "invite", MaxAccounts: 50,
			Defaults: AccountDefaults{MaxKeys: 10, MaxNodes: 10, RatePerMin: 60, DailyQuota: 10000}},
		Groups:              Groups{Enabled: true},
		Public:              Public{RegistryPerMinute: 60, WaitlistPerHour: 5, EstimatePerMinute: 10, ProbeMinNodes: 3, ProbeMinOwners: 2, ProbeMaxAgeDays: 90, RegistryMinOwners: 5, WaitlistEnabled: true},
		Packages:            Packages{MaxUploadMB: 4096},
		Releases:            Releases{MaxFileMB: 1024, MaxTotalMB: 4096, DownloadsPer10Min: 120, ManifestPer10Min: 120},
		Trust:               Trust{}, // trust.devKey off by default: the DEV key is for development only
		Pairing:             Pairing{AttemptsPer10Min: 10, MaxTTLMin: 24 * 60},
		RequireNodeApproval: true,
		Direct:              Direct{Enabled: true, MaxNodes: 3, TicketUses: 100},
		Market: Market{FeePercent: 15, MinPrice: 0.0001, MaxPrice: 1, CreditsPerSecond: 0.01,
			ClassFactors: map[string]float64{"npu": 0.6, "gpu": 1.0, "cpu": 1.5}, Watts: map[string]float64{"npu": 2, "gpu": 5, "cpu": 4},
			EurPerKWh: 0.25, CreditsPerEuro: 100, HoldGraceSeconds: 120},
		Tokens:  Tokens{MaxPerRequest: 32768},
		Events:  Events{RetentionDays: 30},
		LAN:     LAN{MDNS: true},
		OpenAI:  OpenAI{MaxTokens: 4096, ChatTimeoutSec: 300, MinChatTokens: 16},
		Sealing: Sealing{RatePerSec: 30, NodeRatePerSec: 80},
	}
}

// Load reads path (may be "" for defaults only), then applies the environment.
func Load(path string, env func(string) string) (Config, error) {
	c := Default()
	var file []byte
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, fmt.Errorf("config: %w", err)
		}
		file = b
		if err := decodeYAML(file, &c); err != nil {
			return c, fmt.Errorf("config %s: %w", path, err)
		}
	}
	hosted, hostedErr := hostedRequested(c.Hosted, env)
	c.Hosted = hosted
	if hosted {
		// Hosted mode changes defaults: start again from them, so the file and the environment still win.
		c = HostedDefaults()
		if file != nil {
			if err := decodeYAML(file, &c); err != nil {
				return c, fmt.Errorf("config %s: %w", path, err)
			}
		}
		c.Hosted = true
	}
	envErr := applyEnv(&c, env)
	if c.BrandName = strings.TrimSpace(c.BrandName); c.BrandName == "" {
		c.BrandName = "Kinherd"
	}
	return c, errors.Join(hostedErr, envErr, c.Validate(env)) // every wrong value at once
}

func decodeYAML(b []byte, c *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true) // a typo fails loudly instead of being ignored
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// hostedRequested reports whether hosted mode is on: AIGW_HOSTED wins over the file's hosted.
func hostedRequested(file bool, env func(string) string) (bool, error) {
	v := strings.TrimSpace(env("AIGW_HOSTED"))
	if v == "" {
		return file, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return file, errors.New("AIGW_HOSTED: not a boolean")
	}
	return b, nil
}

// HostedDefaults are the defaults of a hosted hub (docs/SERVER.md, "Hosted mode"): Default() with no LAN listener,
// no mDNS, the marketplace off, and the short retention of request metadata (audit 14 days, daily usage 13
// months, account events 12 months).
func HostedDefaults() Config {
	c := Default()
	c.Hosted = true
	c.LAN.Listen = "off"
	c.LAN.MDNS = false
	c.Market.Enabled = false
	c.Audit.RetentionDays = 14
	c.Audit.UsageDays = 396
	c.Audit.AccountEventsDays = 365
	return c
}

// Secret reads k from the environment, or from the file named by k_FILE (Docker swarm secrets), trimmed.
func Secret(env func(string) string, k string) string {
	if v := env(k); v != "" {
		return v
	}
	if f := env(k + "_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// applyEnv overrides c with the environment. A value that cannot be read leaves the setting as it was and is
// reported with the others.
func applyEnv(c *Config, env func(string) string) error {
	var errs []error
	bad := func(k, want string) { errs = append(errs, fmt.Errorf("%s: %s", k, want)) }
	str := func(k string, dst *string) {
		if v := env(k); v != "" {
			*dst = v
		}
	}
	secret := func(k string, dst *string) {
		if v := Secret(env, k); v != "" {
			*dst = v
		}
	}
	num := func(k string, dst *int) {
		if v := env(k); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			} else {
				bad(k, "not an integer")
			}
		}
	}
	boolean := func(k string, dst *bool) {
		if v := env(k); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				*dst = b
			} else {
				bad(k, "not a boolean")
			}
		}
	}
	str("AIGW_NAME", &c.Name)
	str("AIGW_BRAND_NAME", &c.BrandName)
	str("AIGW_LISTEN", &c.Listen)
	str("AIGW_TLS_CERT", &c.TLS.Cert)
	str("AIGW_TLS_KEY", &c.TLS.Key)
	str("AIGW_LAN_LISTEN", &c.LAN.Listen)
	str("AIGW_LAN_TLS_CERT", &c.LAN.Cert)
	str("AIGW_LAN_TLS_KEY", &c.LAN.Key)
	str("AIGW_LAN_CERT_SHA256", &c.LAN.CertSha256)
	if v := env("AIGW_LAN_URLS"); v != "" {
		c.LAN.URLs = strings.Split(v, ",")
	}
	str("AIGW_HOST_NAME", &c.LAN.HostName)
	if v := env("AIGW_HOST_ADDRS"); v != "" {
		c.LAN.HostAddrs = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	if v := env("AIGW_LAN_ADVERTISE"); v != "" {
		c.LAN.Advertise = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	boolean("AIGW_LAN_ALL_INTERFACES", &c.LAN.AllInterfaces)
	if v := strings.ToLower(strings.TrimSpace(env("AIGW_MDNS"))); v != "" {
		switch v {
		case "on", "true", "1", "yes":
			c.LAN.MDNS = true
		case "off", "false", "0", "no":
			c.LAN.MDNS = false
		default:
			bad("AIGW_MDNS", `"on" or "off"`)
		}
	}
	str("AIGW_DATA_DIR", &c.DataDir)
	str("AIGW_DB_PATH", &c.DBPath)
	secret("AIGW_ADMIN_KEY", &c.AdminKey)
	secret("AIGW_KEY_PEPPER", &c.KeyPepper)
	// A named pepper file must be usable: otherwise the hub would start with the pepper kept in the data directory
	// (or a new one), and every stored key would stop matching. Only an unset AIGW_KEY_PEPPER_FILE leaves that
	// first-run path (cmd/server).
	if f := env("AIGW_KEY_PEPPER_FILE"); f != "" && env("AIGW_KEY_PEPPER") == "" {
		if b, err := os.ReadFile(f); err != nil {
			errs = append(errs, fmt.Errorf("AIGW_KEY_PEPPER_FILE: %w", err))
		} else if strings.TrimSpace(string(b)) == "" {
			errs = append(errs, fmt.Errorf("AIGW_KEY_PEPPER_FILE: %s is empty", f))
		}
	}
	str("METRICS_ADDR", &c.MetricsAddr)
	str("AIGW_METRICS_ADDR", &c.MetricsAddr)
	str("PUBLIC_BASE", &c.PublicBase)
	if v := env("AIGW_PUBLIC_ORIGINS"); v != "" {
		c.Public.Origins = nil
		for _, o := range strings.Split(v, ",") {
			if o = strings.TrimSpace(o); o != "" {
				c.Public.Origins = append(c.Public.Origins, o)
			}
		}
	}
	num("AIGW_PUBLIC_REGISTRY_PER_MINUTE", &c.Public.RegistryPerMinute)
	num("AIGW_WAITLIST_PER_HOUR", &c.Public.WaitlistPerHour)
	num("AIGW_ESTIMATE_PER_MINUTE", &c.Public.EstimatePerMinute)
	num("AIGW_REGISTRY_MIN_OWNERS", &c.Public.RegistryMinOwners)
	boolean("AIGW_WAITLIST_ENABLED", &c.Public.WaitlistEnabled)
	str("AIGW_PUBLIC_BASE", &c.PublicBase)
	str("AIGW_SITE_DIR", &c.Web.SiteDir)
	if v := env("AIGW_SITE_ONLY_HOSTS"); v != "" {
		c.Web.SiteOnlyHosts = nil
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				c.Web.SiteOnlyHosts = append(c.Web.SiteOnlyHosts, h)
			}
		}
	}
	if v := env("AIGW_TRUSTED_PROXIES"); v != "" {
		c.TrustedProxies = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.TrustedProxies = append(c.TrustedProxies, p)
			}
		}
	}
	boolean("AIGW_TRUST_CF_CONNECTING_IP", &c.TrustCFConnectingIP)
	if v := env("AIGW_CLOUDFLARE_PREFIXES"); v != "" {
		c.CloudflarePrefixes = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.CloudflarePrefixes = append(c.CloudflarePrefixes, p)
			}
		}
	}
	num("AIGW_MAX_BODY_MB", &c.MaxBodyMB)
	num("AIGW_DEFAULT_RATE_PER_MINUTE", &c.DefaultRatePerMinute)
	str("AIGW_DEFAULT_EMBEDDING_MODEL", &c.DefaultEmbeddingModel)
	num("AIGW_REQUEST_TIMEOUT_SEC", &c.Timeouts.RequestSec)
	num("AIGW_NODE_MAX_INFLIGHT", &c.Nodes.MaxInFlight)
	num("AIGW_NODES_MAX", &c.Nodes.MaxNodes)
	boolean("AIGW_ALLOW_HTTPS_NODES", &c.Nodes.AllowHTTPSNodes)
	str("AIGW_AUDIT_JSONL", &c.Audit.JSONLPath)
	num("AIGW_AUDIT_RETENTION_DAYS", &c.Audit.RetentionDays)
	num("AIGW_USAGE_RETENTION_DAYS", &c.Audit.UsageDays)
	num("AIGW_ACCOUNT_EVENTS_RETENTION_DAYS", &c.Audit.AccountEventsDays)
	str("AIGW_LOG_LEVEL", &c.Log.Level)
	boolean("AIGW_COOKIE_SECURE", &c.Admin.CookieSecure)
	boolean("AIGW_ACCOUNTS", &c.Accounts.Enabled)
	str("AIGW_ACCOUNTS_REGISTRATION", &c.Accounts.Registration)
	num("AIGW_ACCOUNTS_MAX", &c.Accounts.MaxAccounts)
	str("AIGW_ACCOUNTS_RP_ID", &c.Accounts.RPID)
	str("AIGW_ACCOUNTS_SIGNUP_URL", &c.Accounts.SignupURL)
	if v := env("AIGW_ACCOUNTS_FOOTER_LINKS"); v != "" { // "Label=https://…,Label=https://…"
		c.Accounts.FooterLinks = nil
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			label, u, _ := strings.Cut(part, "=")
			c.Accounts.FooterLinks = append(c.Accounts.FooterLinks, FooterLink{Label: strings.TrimSpace(label), URL: strings.TrimSpace(u)})
		}
	}
	boolean("AIGW_GROUPS", &c.Groups.Enabled)
	boolean("AIGW_GROUPS_PROVISION", &c.Groups.Provision)
	str("AIGW_SEED_PATH", &c.SeedPath)
	str("AIGW_PACKAGES_DIR", &c.Packages.Dir)
	num("AIGW_PACKAGES_MAX_UPLOAD_MB", &c.Packages.MaxUploadMB)
	str("AIGW_RELEASES_DIR", &c.Releases.Dir)
	num("AIGW_RELEASES_MAX_FILE_MB", &c.Releases.MaxFileMB)
	num("AIGW_RELEASES_MAX_TOTAL_MB", &c.Releases.MaxTotalMB)
	if v := env("AIGW_PUBLISHER_KEYS"); v != "" {
		c.Trust.PublisherKeys = nil
		for _, k := range strings.Split(v, ",") {
			if k = strings.TrimSpace(k); k != "" {
				c.Trust.PublisherKeys = append(c.Trust.PublisherKeys, k)
			}
		}
	}
	boolean("AIGW_TRUST_DEV_KEY", &c.Trust.DevKey)
	num("AIGW_PAIRING_ATTEMPTS_PER_10MIN", &c.Pairing.AttemptsPer10Min)
	boolean("AIGW_REQUIRE_NODE_APPROVAL", &c.RequireNodeApproval)
	str("AIGW_HUB_CERT_SHA256", &c.Pairing.HubCertSha256)
	boolean("AIGW_DIRECT_ENABLED", &c.Direct.Enabled)
	num("AIGW_DIRECT_MAX_NODES", &c.Direct.MaxNodes)
	boolean("AIGW_DIRECT_ALLOW_CROSS_SITE", &c.Direct.AllowCrossSite)
	num("AIGW_DIRECT_TICKET_USES", &c.Direct.TicketUses)
	num("AIGW_SEALING_RATE_PER_SEC", &c.Sealing.RatePerSec)
	num("AIGW_SEALING_NODE_RATE_PER_SEC", &c.Sealing.NodeRatePerSec)
	boolean("AIGW_ALERTS_ALLOW_PRIVATE_WEBHOOKS", &c.Alerts.AllowPrivateWebhooks)
	str("AIGW_EVENTS_WEBHOOK_URL", &c.Events.Webhook.URL)
	boolean("AIGW_EVENTS_WEBHOOK_ALLOW_PRIVATE", &c.Events.Webhook.AllowPrivate)
	if v := env("AIGW_ADMIN_ALLOW_FROM"); v != "" {
		c.Admin.AllowFrom = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.Admin.AllowFrom = append(c.Admin.AllowFrom, p)
			}
		}
	}
	// AIGW_OPERATOR_KEYS: <name>=<scope>[+<scope>...]@<keyfile>, comma separated.
	if v := env("AIGW_OPERATOR_KEYS"); v != "" {
		c.OperatorKeys = nil
		for _, f := range strings.Split(v, ",") {
			if f = strings.TrimSpace(f); f == "" {
				continue
			}
			name, rest, ok1 := strings.Cut(f, "=")
			scopes, file, ok2 := strings.Cut(rest, "@")
			if !ok1 || !ok2 {
				bad("AIGW_OPERATOR_KEYS", "<name>=<scope>[+<scope>...]@<keyfile>, comma separated")
				continue
			}
			c.OperatorKeys = append(c.OperatorKeys, OperatorKey{Name: name, Scopes: strings.Split(scopes, "+"), KeyFile: file})
		}
	}
	str("AIGW_EVENTS_WEBHOOK_SECRET_FILE", &c.Events.Webhook.SecretFile)
	num("AIGW_EVENTS_RETENTION_DAYS", &c.Events.RetentionDays)
	num("AIGW_TOKENS_MAX_PER_REQUEST", &c.Tokens.MaxPerRequest)
	num("AIGW_CHAT_MAX_TOKENS", &c.OpenAI.MaxTokens)
	num("AIGW_CHAT_TIMEOUT_SEC", &c.OpenAI.ChatTimeoutSec)
	float := func(k string, dst *float64) {
		if v := env(k); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				*dst = f
			} else {
				bad(k, "not a number")
			}
		}
	}
	if v := strings.ToLower(strings.TrimSpace(env("AIGW_MARKETPLACE"))); v != "" {
		switch v {
		case "on", "true", "1", "yes":
			c.Market.Enabled = true
		case "off", "false", "0", "no":
			c.Market.Enabled = false
		default:
			bad("AIGW_MARKETPLACE", `"on" or "off"`)
		}
	}
	float("AIGW_MARKET_FEE_PERCENT", &c.Market.FeePercent)
	float("AIGW_MARKET_MIN_PRICE", &c.Market.MinPrice)
	float("AIGW_MARKET_MAX_PRICE", &c.Market.MaxPrice)
	float("AIGW_MARKET_EUR_PER_KWH", &c.Market.EurPerKWh)
	num("AIGW_MARKET_HOLD_GRACE_SECONDS", &c.Market.HoldGraceSeconds)
	boolean("AIGW_MARKET_PRICE_TABLE", &c.Market.PriceTable)
	num("AIGW_MARKET_EARN_PENDING_HOURS", &c.Market.EarnPendingHours)
	num("AIGW_MARKET_EARN_PENDING_YOUNG_DAYS", &c.Market.EarnPendingYoungDays)
	num("AIGW_MARKET_YOUNG_ACCOUNT_DAYS", &c.Market.YoungAccountDays)
	float("AIGW_MARKET_MAX_EARN_PER_DAY", &c.Market.MaxEarnPerDay)
	num("AIGW_MARKET_PAIR_SHARE_PERCENT", &c.Market.PairSharePercent)
	num("AIGW_MARKET_NODE_IN_FLIGHT", &c.Market.NodeInFlight)
	boolean("AIGW_MARKET_REQUIRE_SEAL_ALIAS", &c.Market.RequireSealAlias)
	boolean("AIGW_MARKET_PER_BUYER_KEYS", &c.Market.PerBuyerKeys)
	boolean("AIGW_MARKET_REQUIRE_PER_BUYER_KEYS", &c.Market.RequirePerBuyerKeys)
	num("AIGW_MARKET_PER_BUYER_CACHE", &c.Market.PerBuyerCache)
	num("AIGW_MARKET_PER_BUYER_TIMEOUT_MS", &c.Market.PerBuyerTimeoutMS)
	boolean("AIGW_MARKET_REQUIRE_PACKAGE_DIGEST", &c.Market.RequirePackageDigest)
	return errors.Join(errs...)
}

// UnknownEnv lists the AIGW_* and KINHERD_* names in environ (os.Environ) that nothing uses, as the operator wrote
// them: most likely misspelt settings, which the hub would otherwise ignore without a word. c names the variables of
// the provider keys.
func UnknownEnv(c Config, environ []string) []string {
	// Used by the server command, the kinherd command and the compose files, which share the hub's .env.
	known := map[string]bool{"AIGW_CONFIG": true, "AIGW_HUB": true, "AIGW_PUBLISHER_KEY_FILE": true, "AIGW_IMAGE": true,
		"AIGW_HTTP_PUBLISH": true, "AIGW_LAN_PUBLISH": true, "AIGW_SUBNET": true, "AIGW_GATEWAY": true}
	aigw := func(k string) string { // envcompat.Apply copies KINHERD_X to AIGW_X
		if x, ok := strings.CutPrefix(k, "KINHERD_"); ok {
			return "AIGW_" + x
		}
		return k
	}
	note := func(k string) string { known[aigw(k)] = true; return "" } // nothing set: every name is asked for
	_, _ = hostedRequested(false, note)
	_ = applyEnv(&Config{}, note)
	for _, p := range c.OpenAI.Providers {
		_ = Secret(note, p.APIKeyEnv)
	}
	unknown := map[string]string{} // AIGW_X → the name as written
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		name := aigw(k)
		if !strings.HasPrefix(name, "AIGW_") || strings.HasPrefix(name, "AIGW_BACKUP_") || known[name] { // ops/backup.sh
			continue
		}
		if k != name || unknown[name] == "" {
			unknown[name] = k
		}
	}
	return slices.Sorted(maps.Values(unknown))
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// siteHostRe is a DNS host name: labels of letters, digits and hyphens, at least one dot.
var siteHostRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// Validate checks ranges, parses proxy CIDRs and resolves provider API keys; every problem is reported at once.
func (c *Config) Validate(env func(string) string) error {
	var errs []string
	bad := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !nameRe.MatchString(c.Name) {
		bad("name: must match %s", nameRe)
	}
	if len([]rune(c.BrandName)) > 40 {
		bad("brandName: at most 40 characters")
	}
	if c.Listen == "" {
		bad("listen: required")
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		bad("tls: give both cert and key, or neither")
	}
	if (c.LAN.Cert == "") != (c.LAN.Key == "") {
		bad("lan: give both cert and key, or neither")
	}
	if lu, err := LANURLs(c.LAN.URLs); err != nil {
		bad("%v", err)
	} else {
		c.LAN.URLs = lu
	}
	if fp := strings.ToLower(strings.ReplaceAll(c.LAN.CertSha256, ":", "")); fp != "" {
		if len(fp) != 64 || strings.Trim(fp, "0123456789abcdef") != "" {
			bad("lan.certSha256: 64 hex digits")
		}
		c.LAN.CertSha256 = fp
	}
	if !c.LAN.ListenerOff() && !c.LAN.ListenAuto() {
		if _, port, err := net.SplitHostPort(strings.TrimSpace(c.LAN.Listen)); err != nil || port == "" {
			bad("lan.listen: \"auto\" (default), \"off\" or host:port such as \":8443\"")
		}
	}
	if c.AdminKey != "" && len(c.AdminKey) < 32 {
		bad("adminKey: at least 32 characters")
	}
	c.Admin.AllowPrefixes = nil
	for i, p := range c.Admin.AllowFrom {
		pf, err := parsePrefix(p)
		if err != nil {
			bad("admin.allowFrom[%d]: %q is not an IP or CIDR", i, p)
			continue
		}
		c.Admin.AllowPrefixes = append(c.Admin.AllowPrefixes, pf)
	}
	c.validOperatorKeys(bad)
	c.TrustedPrefixes = nil
	for i, p := range c.TrustedProxies {
		pf, err := parsePrefix(p)
		if err != nil {
			bad("trustedProxies[%d]: %q is not an IP or CIDR", i, p)
			continue
		}
		c.TrustedPrefixes = append(c.TrustedPrefixes, pf)
	}
	c.CloudflareNetworks = nil
	if c.TrustCFConnectingIP {
		list := c.CloudflarePrefixes
		if len(list) == 0 {
			list = clientip.CloudflarePrefixes
		}
		for i, p := range list {
			pf, err := parsePrefix(p)
			if err != nil {
				bad("cloudflarePrefixes[%d]: %q is not an IP or CIDR", i, p)
				continue
			}
			c.CloudflareNetworks = append(c.CloudflareNetworks, pf)
		}
	}
	rng := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			bad("%s: must be %d..%d (got %d)", name, lo, hi, v)
		}
	}
	rng("maxBodyMB", c.MaxBodyMB, 1, 100)
	rng("defaultRatePerMinute", c.DefaultRatePerMinute, 1, 100000)
	t := c.Timeouts
	rng("timeouts.readHeaderSec", t.ReadHeaderSec, 1, 600)
	rng("timeouts.readSec", t.ReadSec, 1, 3600)
	rng("timeouts.writeSec", t.WriteSec, 1, 3600)
	rng("timeouts.idleSec", t.IdleSec, 1, 3600)
	rng("timeouts.requestSec", t.RequestSec, 1, 3600)
	rng("timeouts.shutdownSec", t.ShutdownSec, 1, 600)
	if t.RequestSec >= t.WriteSec {
		bad("timeouts.requestSec (%d) must be below timeouts.writeSec (%d)", t.RequestSec, t.WriteSec)
	}
	n := c.Nodes
	rng("nodes.maxInFlight", n.MaxInFlight, 1, 64)
	rng("nodes.heartbeatSec", n.HeartbeatSec, 5, 600)
	rng("nodes.pingSec", n.PingSec, 5, 600)
	rng("nodes.offlineSec", n.OfflineSec, 10, 3600)
	rng("nodes.maxNodes", n.MaxNodes, 1, 10000)
	rng("nodes.revalidateSec", n.RevalidateSec, 1, 3600)
	if n.OfflineSec <= n.PingSec {
		bad("nodes.offlineSec must be above nodes.pingSec")
	}
	rng("audit.retentionDays", c.Audit.RetentionDays, 0, 3650)
	rng("audit.usageDays", c.Audit.UsageDays, 0, 3650)
	rng("audit.accountEventsDays", c.Audit.AccountEventsDays, 0, 3650)
	if c.Hosted {
		c.validHosted(bad)
	}
	rng("events.retentionDays", c.Events.RetentionDays, 1, 3650)
	if err := c.Events.Webhook.load(c.Alerts.AllowPrivateWebhooks || c.Events.Webhook.AllowPrivate); err != nil {
		bad("events.webhook: %v", err)
	}
	rng("admin.sessionHours", c.Admin.SessionHours, 1, 24*30)
	c.LAN.AdvertisePrefixes = nil
	for _, a := range c.LAN.Advertise {
		p, err := netip.ParsePrefix(strings.TrimSpace(a))
		if err != nil {
			bad("lan.advertise: CIDR prefixes such as 192.168.20.0/24")
			continue
		}
		c.LAN.AdvertisePrefixes = append(c.LAN.AdvertisePrefixes, p.Masked())
	}
	switch c.Accounts.Registration {
	case "invite", "open", "closed":
	default:
		bad("accounts.registration: invite, open or closed")
	}
	rng("accounts.maxAccounts", c.Accounts.MaxAccounts, 1, 100000)
	for _, o := range c.Accounts.ExtraOrigins {
		if u, err := url.Parse(o); err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" {
			bad("accounts.extraOrigins: https origins such as https://hub.example.com")
		}
	}
	if c.Accounts.SignupURL = strings.TrimSpace(c.Accounts.SignupURL); c.Accounts.SignupURL != "" {
		if u, err := url.Parse(c.Accounts.SignupURL); err != nil || u.Scheme != "https" || u.Host == "" {
			bad("accounts.signupURL: an https URL such as https://example.com/signup")
		}
	}
	if len(c.Accounts.FooterLinks) > 6 {
		bad("accounts.footerLinks: at most 6 links")
	}
	for _, l := range c.Accounts.FooterLinks {
		u, err := url.Parse(l.URL)
		if l.Label == "" || len(l.Label) > 40 || err != nil || u.Scheme != "https" || u.Host == "" {
			bad("accounts.footerLinks: each a label (1-40 characters) and an https URL, e.g. Privacy=https://example.com/privacy")
			break
		}
	}
	ad := c.Accounts.Defaults
	if ad.MaxKeys < 0 || ad.MaxNodes < 0 || ad.RatePerMin < 0 || ad.DailyQuota < 0 {
		bad("accounts.defaults: limits must not be negative")
	}
	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "error":
	default:
		bad("log.level: debug, info, warn or error")
	}
	seen := map[string]bool{}
	for i := range c.OpenAI.Providers {
		p := &c.OpenAI.Providers[i]
		if !nameRe.MatchString(p.Name) || seen[p.Name] {
			bad("openai.providers[%d].name: unique, matching %s", i, nameRe)
		}
		seen[p.Name] = true
		if !strings.HasPrefix(p.BaseURL, "https://") && !strings.HasPrefix(p.BaseURL, "http://") {
			bad("openai.providers[%d].baseURL: must be an http(s) URL", i)
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		if p.TimeoutSec == 0 {
			p.TimeoutSec = 300
		}
		rng(fmt.Sprintf("openai.providers[%d].timeoutSec", i), p.TimeoutSec, 1, 3600)
		if p.APIKeyEnv != "" {
			p.APIKey = Secret(env, p.APIKeyEnv)
			if p.APIKey == "" {
				bad("openai.providers[%d].apiKeyEnv: neither %s nor %s_FILE is set", i, p.APIKeyEnv, p.APIKeyEnv)
			}
		}
	}
	rng("openai.maxTokens", c.OpenAI.MaxTokens, 1, 1_000_000)
	rng("openai.chatTimeoutSec", c.OpenAI.ChatTimeoutSec, 1, 3600)
	rng("openai.minChatTokens", c.OpenAI.MinChatTokens, 0, 100_000)
	rng("sealing.ratePerSec", c.Sealing.RatePerSec, 1, 100_000)
	rng("sealing.nodeRatePerSec", c.Sealing.NodeRatePerSec, 1, 100_000)
	for alias, a := range c.OpenAI.Models {
		if !seen[a.Provider] {
			bad("openai.models[%s].provider: unknown provider %q", alias, a.Provider)
		}
		if a.Model == "" {
			bad("openai.models[%s].model: required", alias)
		}
	}
	rng("public.registryPerMinute", c.Public.RegistryPerMinute, 1, 100000)
	rng("public.waitlistPerHour", c.Public.WaitlistPerHour, 1, 10000)
	rng("public.estimatePerMinute", c.Public.EstimatePerMinute, 1, 10000)
	rng("public.probeMinNodes", c.Public.ProbeMinNodes, 2, 1000)
	rng("public.probeMinOwners", c.Public.ProbeMinOwners, 1, 1000)
	rng("public.probeMaxAgeDays", c.Public.ProbeMaxAgeDays, 1, 3650)
	rng("public.registryMinOwners", c.Public.RegistryMinOwners, 2, 1000)
	for i, o := range c.Public.Origins {
		o = strings.TrimRight(o, "/")
		c.Public.Origins[i] = o
		if (!strings.HasPrefix(o, "https://") && !strings.HasPrefix(o, "http://")) || strings.Count(o, "/") != 2 || o == "*" {
			bad("public.origins[%d]: an exact origin such as https://hub.example.com (no path, no wildcard)", i)
		}
	}
	for i, h := range c.Web.SiteOnlyHosts {
		h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
		c.Web.SiteOnlyHosts[i] = h
		if !siteHostRe.MatchString(h) {
			bad("web.siteOnlyHosts[%d]: a host name such as example.org (no scheme, port or path)", i)
		}
	}
	c.PublicBase = strings.TrimRight(c.PublicBase, "/")
	if c.PublicBase != "" && !strings.HasPrefix(c.PublicBase, "https://") && !strings.HasPrefix(c.PublicBase, "http://") {
		bad("publicBase: must be an http(s) URL")
	}
	if u, err := url.Parse(c.PublicBase); err == nil && u.Hostname() != "" &&
		slices.Contains(c.Web.SiteOnlyHosts, strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")) {
		bad("web.siteOnlyHosts: %s is publicBase's host; the hub would answer 404 on its own address", u.Hostname())
	}
	if err := c.validRPID(); err != nil {
		bad("%v", err)
	}
	rng("packages.maxUploadMB", c.Packages.MaxUploadMB, 1, 65536)
	rng("releases.maxFileMB", c.Releases.MaxFileMB, 1, 65536)
	rng("releases.maxTotalMB", c.Releases.MaxTotalMB, 1, 262144)
	rng("releases.downloadsPer10Min", c.Releases.DownloadsPer10Min, 1, 1000000)
	rng("releases.manifestPer10Min", c.Releases.ManifestPer10Min, 1, 1000000)
	rng("pairing.attemptsPer10Min", c.Pairing.AttemptsPer10Min, 1, 10000)
	rng("pairing.maxTTLMin", c.Pairing.MaxTTLMin, 1, 30*24*60)
	rng("direct.maxNodes", c.Direct.MaxNodes, 1, 16)
	rng("direct.ticketUses", c.Direct.TicketUses, 1, 1000)
	mk := c.Market
	finite := func(name string, v float64) { // the range checks below let NaN through
		if math.IsNaN(v) || math.IsInf(v, 0) {
			bad("%s: not a finite number", name)
		}
	}
	finite("market.feePercent", mk.FeePercent)
	finite("market.minPrice", mk.MinPrice)
	finite("market.maxPrice", mk.MaxPrice)
	finite("market.creditsPerSecond", mk.CreditsPerSecond)
	finite("market.eurPerKWh", mk.EurPerKWh)
	finite("market.creditsPerEuro", mk.CreditsPerEuro)
	finite("market.maxEarnPerDay", mk.MaxEarnPerDay)
	for cl, v := range mk.ClassFactors {
		finite("market.classFactors."+cl, v)
	}
	for cl, v := range mk.Watts {
		finite("market.watts."+cl, v)
	}
	if mk.FeePercent < 0 || mk.FeePercent > 100 {
		bad("market.feePercent: 0..100")
	}
	if mk.MinPrice < 0.000001 || mk.MaxPrice < mk.MinPrice || mk.MaxPrice > 1e6 {
		bad("market.minPrice/maxPrice: 0.000001 <= minPrice <= maxPrice <= 1000000")
	}
	for id, l := range mk.ModelLimits {
		finite("market.modelLimits["+id+"].min", l.Min)
		finite("market.modelLimits["+id+"].max", l.Max)
		lo, hi := mk.Limits(id)
		if l.Min < 0 || l.Max < 0 || hi < lo {
			bad("market.modelLimits[%s]: 0 <= min <= max", id)
		}
	}
	for _, cl := range []string{"npu", "gpu", "cpu"} {
		if mk.ClassFactors[cl] <= 0 {
			bad("market.classFactors.%s: above 0", cl)
		}
		if mk.Watts[cl] < 0 {
			bad("market.watts.%s: 0 or more", cl)
		}
	}
	if mk.CreditsPerSecond < 0 || mk.EurPerKWh < 0 || mk.CreditsPerEuro < 0 {
		bad("market.creditsPerSecond, eurPerKWh, creditsPerEuro: 0 or more")
	}
	rng("market.holdGraceSeconds", mk.HoldGraceSeconds, 30, 48*3600)
	rng("market.earnPendingHours", mk.EarnPendingHours, 0, 365*24)
	rng("market.earnPendingYoungDays", mk.EarnPendingYoungDays, 0, 365)
	rng("market.youngAccountDays", mk.YoungAccountDays, 0, 3650)
	rng("market.pairSharePercent", mk.PairSharePercent, 0, 100)
	rng("market.nodeInFlight", mk.NodeInFlight, 0, 1024)
	rng("market.perBuyerCache", mk.PerBuyerCache, 0, 1_000_000)
	rng("market.perBuyerTimeoutMs", mk.PerBuyerTimeoutMS, 0, 60_000)
	if mk.RequirePerBuyerKeys && !mk.PerBuyerKeys {
		bad("market.requirePerBuyerKeys needs market.perBuyerKeys")
	}
	if mk.MaxEarnPerDay < 0 || mk.MaxEarnPerDay > 1e9 {
		bad("market.maxEarnPerDay: 0..1000000000 credits (0 = no cap)")
	}
	rng("tokens.maxPerRequest", c.Tokens.MaxPerRequest, 1, 100_000_000)
	if h := strings.ToLower(strings.ReplaceAll(c.Pairing.HubCertSha256, ":", "")); h != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(h) {
		bad("pairing.hubCertSha256: 64 hex characters (SHA-256 of the certificate's DER)")
	}
	c.PublisherKeys = nil
	for i, k := range c.Trust.PublisherKeys {
		pub, err := signing.ParsePublic(k)
		if err != nil {
			bad("trust.publisherKeys[%d]: %v", i, err)
			continue
		}
		c.PublisherKeys = append(c.PublisherKeys, pub)
	}
	if len(errs) > 0 {
		return errors.New("config: " + strings.Join(errs, "; "))
	}
	return nil
}

// validHosted refuses settings that would undo hosted mode's promises (docs/SERVER.md, "Hosted mode").
func (c *Config) validHosted(bad func(string, ...any)) {
	if !c.LAN.ListenerOff() {
		bad("hosted: lan.listen must be \"off\" (a hosted hub has no LAN listener)")
	}
	if len(c.LAN.URLs) > 0 {
		bad("hosted: lan.urls must be empty (no LAN endpoints are advertised)")
	}
	if c.LAN.MDNS {
		bad("hosted: lan.mdns must be off")
	}
	if c.Market.Enabled && !c.Market.PriceTable { // docs/CREDITS.md: sealed requests only, prices from the table
		bad("hosted: the marketplace needs market.priceTable")
	}
	if c.Audit.JSONLPath != "" {
		bad("hosted: audit.jsonlPath must be empty (no audit.jsonl)")
	}
	if c.Audit.RetentionDays == 0 || c.Audit.RetentionDays > 90 {
		bad("hosted: audit.retentionDays must be 1..90 (default 14)")
	}
	if c.Audit.UsageDays == 0 || c.Audit.AccountEventsDays == 0 {
		bad("hosted: audit.usageDays and audit.accountEventsDays must not be 0 (keep forever)")
	}
	for i, p := range c.OpenAI.Providers {
		if p.AllowAccounts {
			bad("hosted: openai.providers[%d].allowAccounts must be off (an upstream provider would read the payloads)", i)
		}
	}
}

// validRPID normalises accounts.rpID and checks it against publicBase: the same host, or a parent domain of it that
// is not a public suffix (WebAuthn refuses "com" or "co.uk" as an RP ID, and so do browsers).
func (c *Config) validRPID() error {
	rp := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.Accounts.RPID), "."))
	c.Accounts.RPID = rp
	if rp == "" {
		return nil
	}
	u, err := url.Parse(c.PublicBase)
	if c.PublicBase == "" || err != nil || u.Hostname() == "" {
		return fmt.Errorf("accounts.rpID: needs publicBase (the RP ID is its host or a parent domain of it)")
	}
	host := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(strings.Trim(rp, "[]")); err == nil || strings.ContainsAny(rp, ":/ ") {
		return fmt.Errorf("accounts.rpID: %q is not a domain name", rp)
	}
	if rp == host {
		return nil
	}
	if !strings.HasSuffix(host, "."+rp) {
		return fmt.Errorf("accounts.rpID: %q is neither publicBase's host %q nor a parent domain of it", rp, host)
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(rp); err != nil {
		return fmt.Errorf("accounts.rpID: %q is a public suffix; use a registrable domain such as example.com", rp)
	}
	return nil
}

func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), nil
}

// Provider returns the named provider, or nil.
func (c *Config) Provider(name string) *Provider {
	for i := range c.OpenAI.Providers {
		if c.OpenAI.Providers[i].Name == name {
			return &c.OpenAI.Providers[i]
		}
	}
	return nil
}

// validOperatorKeys checks the operator keys and reads their secrets.
func (c *Config) validOperatorKeys(bad func(string, ...any)) {
	seen := map[string]bool{}
	secrets := map[string]bool{}
	for i := range c.OperatorKeys {
		k := &c.OperatorKeys[i]
		k.Key = ""
		if !operatorNameRE.MatchString(k.Name) || seen[k.Name] {
			bad("operatorKeys[%d]: name: 1 to 32 of a-z, 0-9 and -, unique", i)
			continue
		}
		seen[k.Name] = true
		if len(k.Scopes) == 0 {
			bad("operatorKeys[%d] (%s): scopes: at least one", i, k.Name)
		}
		for _, sc := range k.Scopes {
			if !operatorScopes[sc] {
				bad("operatorKeys[%d] (%s): unknown scope %q", i, k.Name, sc)
			}
		}
		b, err := os.ReadFile(k.KeyFile)
		if k.KeyFile == "" || err != nil {
			bad("operatorKeys[%d] (%s): keyFile: cannot be read", i, k.Name)
			continue
		}
		key := strings.TrimSpace(string(b))
		switch {
		case len(key) < 32:
			bad("operatorKeys[%d] (%s): the key needs at least 32 characters", i, k.Name)
		case key == c.AdminKey:
			bad("operatorKeys[%d] (%s): the key is the admin key", i, k.Name)
		case secrets[key]:
			bad("operatorKeys[%d] (%s): the key is another operator key's", i, k.Name)
		default:
			secrets[key] = true
			k.Key = key
		}
	}
}

var operatorNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// operatorScopes are the scopes auth.OperatorScopes defines (kept in step by a test).
var operatorScopes = map[string]bool{"accounts:read": true, "accounts:invites": true, "accounts:limits": true,
	"accounts:disable": true, "accounts:enable": true, "events:read": true, "usage:read": true,
	"credits:read": true, "credits:prices": true, "credits:write": true, "credits:canary": true}

// load checks the webhook URL (https, no credentials; http only with alerts.allowPrivateWebhooks) and reads the
// secret. Addresses are checked again when the hub connects (SSRF guard).
func (w *EventsWebhook) load(allowPrivate bool) error {
	w.Secret = nil
	if w.URL == "" {
		if w.SecretFile != "" {
			return errors.New("secretFile without url")
		}
		return nil
	}
	u, err := url.Parse(w.URL)
	switch {
	case err != nil || u.Host == "" || u.Opaque != "" || len(w.URL) > 2048:
		return errors.New("url: an absolute URL of at most 2048 characters")
	case u.User != nil:
		return errors.New("url: credentials in the URL are not allowed")
	case u.Scheme != "https" && !(allowPrivate && u.Scheme == "http"):
		return errors.New("url: must use https")
	}
	if w.SecretFile == "" {
		return errors.New("secretFile: required with url (the signing secret)")
	}
	b, err := os.ReadFile(w.SecretFile)
	if err != nil {
		return errors.New("secretFile: cannot be read")
	}
	key, err := WebhookKey(strings.TrimSpace(string(b)))
	if err != nil {
		return fmt.Errorf("secretFile: %v", err)
	}
	w.Secret = key
	return nil
}

// WebhookKey is the HMAC key of a webhook secret: the decoded bytes of "whsec_<base64>", else the text itself.
func WebhookKey(secret string) ([]byte, error) {
	key := []byte(secret)
	if rest, ok := strings.CutPrefix(secret, "whsec_"); ok {
		k, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return nil, errors.New("whsec_ secret: not base64")
		}
		key = k
	}
	if len(key) < 24 || len(key) > 512 {
		return nil, errors.New("the secret must have 24 to 512 bytes")
	}
	return key, nil
}
