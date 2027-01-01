// SPDX-License-Identifier: Apache-2.0

// Package bridge connects an MQTT broker (Home Assistant's Mosquitto, Frigate) to the AI gateway hub:
// requests and Frigate events in, inference on the hub's nodes, results and Home Assistant discovery out.
// See docs/MQTT-BRIDGE.md.
package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the YAML file (-config / AIGW_BRIDGE_CONFIG). Unknown keys are rejected.
type Config struct {
	Hub       HubConfig       `yaml:"hub"`
	MQTT      MQTTConfig      `yaml:"mqtt"`
	Limits    LimitsConfig    `yaml:"limits"`
	Models    []string        `yaml:"models"` // models allowed on <prefix>/request/<model> (and announced to HA)
	TopK      int             `yaml:"topK"`   // labels kept in a result (default 5)
	Discovery DiscoveryConfig `yaml:"discovery"`
	Frigate   FrigateConfig   `yaml:"frigate"`
	Fetch     FetchConfig     `yaml:"fetch"`
	Health    HealthConfig    `yaml:"health"`
	LogLevel  string          `yaml:"logLevel"` // debug, info (default), warn, error
}

type HubConfig struct {
	URL          string `yaml:"url"`          // https://ai.example.com (no trailing path)
	KeyFile      string `yaml:"keyFile"`      // file holding the client key (sk-aigw-…); env AIGW_BRIDGE_HUB_KEY_FILE
	CAFile       string `yaml:"caFile"`       // optional PEM for a hub with a private CA / self-signed cert
	OwnNodesOnly *bool  `yaml:"ownNodesOnly"` // default true: X-Max-Price: 0, so only the key owner's (free) nodes serve
	TimeoutSec   int    `yaml:"timeoutSec"`   // per attempt (default 30)
	Retries      *int   `yaml:"retries"`      // extra attempts on 429/502/503/504/network errors (default 2)
	// AllowPlainHTTP permits an http:// hub URL on a host that is not loopback (the key then crosses the
	// network in cleartext: only for a trusted network such as a Docker network). Default false.
	AllowPlainHTTP bool `yaml:"allowPlainHTTP"`

	key string
}

type MQTTConfig struct {
	URL          string `yaml:"url"`          // mqtt://host:1883, mqtts://host:8883, ws://, wss://
	ClientID     string `yaml:"clientId"`     // default kinherd-mqtt-bridge
	Username     string `yaml:"username"`     //
	PasswordFile string `yaml:"passwordFile"` // env AIGW_BRIDGE_MQTT_PASSWORD_FILE
	CAFile       string `yaml:"caFile"`       // PEM for mqtts/wss with a private CA
	CertFile     string `yaml:"certFile"`     // optional client certificate (mutual TLS)
	KeyFile      string `yaml:"keyFile"`      //
	TopicPrefix  string `yaml:"topicPrefix"`  // default aigw
	QoS          *int   `yaml:"qos"`          // 0 or 1 (default 1)
	KeepAliveSec int    `yaml:"keepAliveSec"` // default 30

	password string
}

type LimitsConfig struct {
	MaxPayloadKB    int `yaml:"maxPayloadKB"`    // image size limit, request or snapshot (default 8192; hub default is 10 MB)
	QueueSize       int `yaml:"queueSize"`       // jobs waiting; beyond that requests get a "busy" error (default 16)
	Workers         int `yaml:"workers"`         // concurrent hub calls (default 2)
	RatePerMinute   int `yaml:"ratePerMinute"`   // hub calls per minute (default 30; -1 = unlimited)
	MaxQueueWaitSec int `yaml:"maxQueueWaitSec"` // a job older than this is answered "expired" (default 30)
	DedupeTTLMin    int `yaml:"dedupeTTLMin"`    // request/event ids remembered for idempotency (default 10)
	DedupeMax       int `yaml:"dedupeMax"`       // ids remembered at most (default 10000)
}

type DiscoveryConfig struct {
	Enabled *bool  `yaml:"enabled"` // default true
	Prefix  string `yaml:"prefix"`  // default homeassistant
	NodeID  string `yaml:"nodeId"`  // default aigw; part of every unique_id
	// MaxDynamic caps the entities announced at run time (Frigate cameras a rule does not list), so forged
	// events cannot fill the broker with retained discovery configs (default 16; -1 = none at run time).
	MaxDynamic int `yaml:"maxDynamic"`
}

type FrigateConfig struct {
	URL        string        `yaml:"url"`        // http://frigate:5000 (snapshot API); empty = Frigate off
	Topic      string        `yaml:"topic"`      // default frigate/events
	TimeoutSec int           `yaml:"timeoutSec"` // snapshot fetch (default 10)
	Rules      []FrigateRule `yaml:"rules"`
	// AllowedPaths adds Frigate paths that {"url": …} requests may fetch, beyond the event snapshot
	// (/api/events/*/snapshot.jpg); "*" is one id segment, e.g. /api/events/*/thumbnail.jpg, /api/*/latest.jpg.
	AllowedPaths []string `yaml:"allowedPaths"`
}

// FrigateRule runs Model on the snapshot of every Frigate event that matches, once per event id.
type FrigateRule struct {
	Name     string   `yaml:"name"`     // [a-z0-9_-], part of entity ids
	Model    string   `yaml:"model"`    // hub model id
	Labels   []string `yaml:"labels"`   // Frigate object labels (empty = any)
	Cameras  []string `yaml:"cameras"`  // cameras (empty = any; listed ones are announced to HA at start)
	Zones    []string `yaml:"zones"`    // require one of these current zones (empty = any)
	MinScore float64  `yaml:"minScore"` // Frigate's score (top_score) at least this
	On       []string `yaml:"on"`       // event types: new, update, end (default new, update)
	Crop     *bool    `yaml:"crop"`     // snapshot cropped to the object (default true)
	Height   int      `yaml:"height"`   // snapshot height in px (0 = Frigate's default)
}

// HealthConfig is the local health endpoint that `kinherd-mqtt-bridge healthcheck` (the container's
// HEALTHCHECK) asks: GET /healthz is 200 while the bridge is connected and subscribed, else 503.
type HealthConfig struct {
	Listen string `yaml:"listen"` // host:port (default 127.0.0.1:9101, inside the container only); "off" disables
}

// DefaultHealthListen is health.listen's default.
const DefaultHealthListen = "127.0.0.1:9101"

type FetchConfig struct {
	AllowHosts []string `yaml:"allowHosts"` // host[:port] allowed in {"url": …} requests; the Frigate host is always allowed (frigate.allowedPaths)
}

var (
	idRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	nameRe  = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	modelRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// LoadConfig reads, defaults and validates a config file, and reads the secrets it points to.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// ParseConfig is LoadConfig without the file read (secrets files are still read).
func ParseConfig(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: %w", err)
	}
	if v := os.Getenv("AIGW_BRIDGE_HUB_KEY_FILE"); v != "" {
		c.Hub.KeyFile = v
	}
	if v := os.Getenv("AIGW_BRIDGE_MQTT_PASSWORD_FILE"); v != "" {
		c.MQTT.PasswordFile = v
	}
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	t := true
	if c.Hub.OwnNodesOnly == nil {
		c.Hub.OwnNodesOnly = &t
	}
	def(&c.Hub.TimeoutSec, 30)
	if c.Hub.Retries == nil {
		r := 2
		c.Hub.Retries = &r
	}
	if c.MQTT.ClientID == "" {
		c.MQTT.ClientID = "kinherd-mqtt-bridge"
	}
	if c.MQTT.TopicPrefix == "" {
		c.MQTT.TopicPrefix = "aigw"
	}
	if c.MQTT.QoS == nil {
		q := 1
		c.MQTT.QoS = &q
	}
	def(&c.MQTT.KeepAliveSec, 30)
	def(&c.Limits.MaxPayloadKB, 8192)
	def(&c.Limits.QueueSize, 16)
	def(&c.Limits.Workers, 2)
	if c.Limits.RatePerMinute == 0 {
		c.Limits.RatePerMinute = 30
	}
	def(&c.Limits.MaxQueueWaitSec, 30)
	def(&c.Limits.DedupeTTLMin, 10)
	def(&c.Limits.DedupeMax, 10000)
	def(&c.TopK, 5)
	if c.Discovery.Enabled == nil {
		c.Discovery.Enabled = &t
	}
	if c.Discovery.Prefix == "" {
		c.Discovery.Prefix = "homeassistant"
	}
	if c.Discovery.NodeID == "" {
		c.Discovery.NodeID = "aigw"
	}
	def(&c.Discovery.MaxDynamic, 16)
	if c.Frigate.Topic == "" {
		c.Frigate.Topic = "frigate/events"
	}
	def(&c.Frigate.TimeoutSec, 10)
	for i := range c.Frigate.Rules {
		r := &c.Frigate.Rules[i]
		if len(r.On) == 0 {
			r.On = []string{"new", "update"}
		}
		if r.Crop == nil {
			r.Crop = &t
		}
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.Health.Listen == "" {
		c.Health.Listen = DefaultHealthListen
	}
}

func def(p *int, v int) {
	if *p == 0 {
		*p = v
	}
}

func (c *Config) validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }

	if u, err := url.Parse(c.Hub.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		bad("hub.url: an http(s) URL is required")
	} else if u.User != nil {
		bad("hub.url: no credentials in the URL (the key goes in hub.keyFile)")
	} else if u.Scheme == "http" && !c.Hub.AllowPlainHTTP && !loopback(u.Hostname()) {
		bad("hub.url: http:// would send the client key in cleartext; use https://, a loopback address, or set hub.allowPlainHTTP: true for a trusted network")
	} else {
		c.Hub.URL = strings.TrimRight(c.Hub.URL, "/")
	}
	if c.Hub.KeyFile == "" {
		bad("hub.keyFile is required (a client key scoped to the bridge's models)")
	} else if k, err := readSecret(c.Hub.KeyFile); err != nil {
		bad("hub.keyFile: %v", err)
	} else {
		c.Hub.key = k
	}
	if *c.Hub.Retries < 0 || *c.Hub.Retries > 5 {
		bad("hub.retries: 0–5")
	}
	if c.Hub.TimeoutSec < 1 || c.Hub.TimeoutSec > 300 {
		bad("hub.timeoutSec: 1–300")
	}

	if u, err := url.Parse(c.MQTT.URL); err != nil || u.Host == "" {
		bad("mqtt.url: required (mqtt://, mqtts://, ws:// or wss://)")
	} else if u.User != nil {
		bad("mqtt.url: no credentials in the URL (use mqtt.username and mqtt.passwordFile)")
	} else {
		switch u.Scheme {
		case "mqtts", "ssl", "tls", "wss":
		case "mqtt", "tcp", "ws":
			if c.MQTT.CAFile != "" || c.MQTT.CertFile != "" || c.MQTT.KeyFile != "" {
				bad("mqtt.caFile/certFile/keyFile are set but mqtt.url is %s:// (no TLS, the password would go in cleartext): use mqtts:// or wss://, or remove the TLS files", u.Scheme)
			}
		default:
			bad("mqtt.url: scheme %q not supported", u.Scheme)
		}
	}
	if c.MQTT.PasswordFile != "" {
		if p, err := readSecret(c.MQTT.PasswordFile); err != nil {
			bad("mqtt.passwordFile: %v", err)
		} else {
			c.MQTT.password = p
		}
	}
	if (c.MQTT.CertFile == "") != (c.MQTT.KeyFile == "") {
		bad("mqtt.certFile and mqtt.keyFile go together")
	}
	if !idRe.MatchString(c.MQTT.ClientID) {
		bad("mqtt.clientId: [A-Za-z0-9._-]{1,64}")
	}
	if !topicSegmentsOK(c.MQTT.TopicPrefix) {
		bad("mqtt.topicPrefix: a topic without wildcards")
	}
	if q := *c.MQTT.QoS; q != 0 && q != 1 {
		bad("mqtt.qos: 0 or 1")
	}

	l := c.Limits
	if l.MaxPayloadKB < 1 || l.MaxPayloadKB > 100*1024 {
		bad("limits.maxPayloadKB: 1–102400")
	}
	if l.QueueSize < 1 || l.QueueSize > 10000 {
		bad("limits.queueSize: 1–10000")
	}
	if l.Workers < 1 || l.Workers > 64 {
		bad("limits.workers: 1–64")
	}
	if l.RatePerMinute < -1 {
		bad("limits.ratePerMinute: -1 (unlimited) or more")
	}
	// Only what cannot work is refused: 1 or more, and no more than fits where the number goes.
	for _, n := range []struct {
		key    string
		v, max int
	}{
		{"topK", c.TopK, math.MaxInt},
		{"limits.maxQueueWaitSec", l.MaxQueueWaitSec, 1e9},
		{"limits.dedupeTTLMin", l.DedupeTTLMin, 1e8},
		{"limits.dedupeMax", l.DedupeMax, math.MaxInt},
		{"mqtt.keepAliveSec", c.MQTT.KeepAliveSec, 65535},
		{"frigate.timeoutSec", c.Frigate.TimeoutSec, 1e9},
	} {
		if n.v < 1 {
			bad("%s: 1 or more", n.key)
		} else if n.v > n.max {
			bad("%s: at most %d", n.key, n.max)
		}
	}

	for _, m := range c.Models {
		if m != "*" && !modelRe.MatchString(m) {
			bad("models: %q is not a model id", m)
		}
	}
	if !topicSegmentsOK(c.Discovery.Prefix) {
		bad("discovery.prefix: a topic without wildcards")
	}
	if c.Discovery.MaxDynamic < -1 || c.Discovery.MaxDynamic > 1000 {
		bad("discovery.maxDynamic: -1–1000")
	}
	if !nameRe.MatchString(c.Discovery.NodeID) {
		bad("discovery.nodeId: [a-z0-9_-]{1,32}")
	}

	if c.Frigate.URL != "" {
		if u, err := url.Parse(c.Frigate.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			bad("frigate.url: an http(s) URL")
		} else if u.User != nil {
			bad("frigate.url: no credentials in the URL")
		} else if !frigateBaseOK(u) {
			bad("frigate.url: the path may only be a plain prefix like /frigate (segments of [A-Za-z0-9._-], no query)")
		} else {
			c.Frigate.URL = strings.TrimRight(c.Frigate.URL, "/")
		}
		if !topicSegmentsOK(c.Frigate.Topic) {
			bad("frigate.topic: a topic without wildcards")
		}
		if len(c.Frigate.Rules) == 0 {
			bad("frigate.rules: at least one rule when frigate.url is set")
		}
	} else if len(c.Frigate.Rules) > 0 {
		bad("frigate.rules need frigate.url")
	} else if len(c.Frigate.AllowedPaths) > 0 {
		bad("frigate.allowedPaths need frigate.url")
	}
	if len(c.Frigate.AllowedPaths) > 32 {
		bad("frigate.allowedPaths: at most 32")
	}
	for _, p := range c.Frigate.AllowedPaths {
		if !frigatePatternOK(p) {
			bad("frigate.allowedPaths: %q is not a path like /api/events/*/thumbnail.jpg (segments of [A-Za-z0-9._-] or *, the last one an image file name ending in .jpg, .jpeg, .png or .webp; no query, no . or ..)", p)
		}
	}
	seen := map[string]bool{}
	for i, r := range c.Frigate.Rules {
		if !nameRe.MatchString(r.Name) {
			bad("frigate.rules[%d].name: [a-z0-9_-]{1,32}", i)
		} else if seen[r.Name] {
			bad("frigate.rules[%d].name: %q used twice", i, r.Name)
		}
		seen[r.Name] = true
		if !modelRe.MatchString(r.Model) {
			bad("frigate.rules[%d].model: a model id is required", i)
		}
		for _, cam := range r.Cameras {
			if !idRe.MatchString(cam) {
				bad("frigate.rules[%d].cameras: %q", i, cam)
			}
		}
		for _, on := range r.On {
			if on != "new" && on != "update" && on != "end" {
				bad("frigate.rules[%d].on: new, update or end, not %q", i, on)
			}
		}
		if r.MinScore < 0 || r.MinScore > 1 {
			bad("frigate.rules[%d].minScore: 0–1", i)
		}
		if r.Height < 0 || r.Height > 99999 {
			bad("frigate.rules[%d].height: 1–99999 px, or 0 for Frigate's default", i)
		}
	}
	for _, h := range c.Fetch.AllowHosts {
		if h == "" || strings.ContainsAny(h, "/*") {
			bad("fetch.allowHosts: %q must be host or host:port", h)
		}
	}
	if c.Health.Listen != "off" {
		if _, port, err := net.SplitHostPort(c.Health.Listen); err != nil || port == "" {
			bad("health.listen: host:port or off")
		}
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		bad("logLevel: debug, info, warn or error")
	}
	return errors.Join(errs...)
}

// loopback reports whether host is localhost or a loopback IP.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// frigateBaseOK accepts a frigate.url whose path is empty or a plain prefix (a reverse proxy path).
func frigateBaseOK(u *url.URL) bool {
	if u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || strings.ContainsAny(u.Path, "%\\") {
		return false
	}
	p := strings.TrimSuffix(u.Path, "/")
	if p == "" {
		return true
	}
	return frigatePatternSegs(p, false)
}

// frigatePatternOK accepts /seg/seg/… where each segment is * or a literal name (not . or ..).
//
// The last segment must be a literal image file name (.jpg, .jpeg, .png, .webp): a pattern ending in * would
// also match Frigate's JSON API (/api/config, /api/events, …), which the allow-list exists to keep closed.
func frigatePatternOK(p string) bool {
	return frigatePatternSegs(p, true) && imageNameRe.MatchString(p[strings.LastIndex(p, "/")+1:])
}

var imageNameRe = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*\.(jpg|jpeg|png|webp)$`)

// frigatePatternSegs accepts /seg/seg/… of literal names (not . or ..), and * segments when wildcard is set.
func frigatePatternSegs(p string, wildcard bool) bool {
	if !strings.HasPrefix(p, "/") || len(p) > 256 {
		return false
	}
	for _, s := range strings.Split(p[1:], "/") {
		if (s != "*" || !wildcard) && (s == "." || s == ".." || !pathSegmentRe.MatchString(s)) {
			return false
		}
	}
	return true
}

func topicSegmentsOK(t string) bool {
	return t != "" && !strings.ContainsAny(t, "+#\x00") && !strings.HasPrefix(t, "/") && !strings.HasSuffix(t, "/")
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", errors.New("empty")
	}
	return s, nil
}

func (c *Config) maxPayload() int64 { return int64(c.Limits.MaxPayloadKB) * 1024 }

func (c *Config) maxQueueWait() time.Duration {
	return time.Duration(c.Limits.MaxQueueWaitSec) * time.Second
}

// modelAllowed reports whether a model may be requested over <prefix>/request/<model>.
func (c *Config) modelAllowed(m string) bool {
	for _, x := range c.Models {
		if x == m || x == "*" {
			return true
		}
	}
	return false
}
