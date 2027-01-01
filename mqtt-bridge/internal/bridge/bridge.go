// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
)

// Bridge is one running bridge: an MQTT session, a bounded job queue and a pool of workers calling the hub.
type Bridge struct {
	cfg     *Config
	version string
	log     *slog.Logger
	hub     *hubClient
	fetch   *fetcher
	seen    *dedupe   // Frigate event ids per rule
	reqs    *reqStore // client request ids per model
	lim     *limiter

	qmu    sync.RWMutex // guards jobs against a send after close
	jobs   chan *job
	closed bool

	cm             atomic.Pointer[autopaho.ConnectionManager]
	up             atomic.Bool   // connected and subscribed (health)
	subFailed      atomic.Bool   // connected, but a subscription was refused (health says why)
	conns          atomic.Int64  // counts connection ups and downs; a resubscribe loop stops when it changes
	smu            sync.Mutex    // orders conns changes on a disconnect with the up/subFailed writes
	subRetry       time.Duration // first resubscribe delay (0: 5 s)
	connectedAt    time.Time     // last connection up; only autopaho's connection goroutine
	reconnectWait  time.Duration // last wait after a short connection; only autopaho's connection goroutine
	afterSubscribe func()        // tests: runs in onUp between subscribing and setting the state
	healthAddr     atomic.Value  // string, the health endpoint's bound address

	emu     sync.Mutex
	dynamic map[string]entity // entities found at run time (Frigate cameras not listed in a rule)

	// bg holds publishes that must not run on the MQTT receive goroutine (refusals, discovery of a new
	// camera). One goroutine sends them in order; when it falls behind, new ones are dropped, not queued.
	bg chan func()

	amu                    sync.Mutex // re-announce on Home Assistant's birth: at most one running, one pending
	announcing, annPending bool

	fmu   sync.Mutex
	fails map[string]int // failed runs per Frigate event key, while it may still be retried

	// Ready is closed once the first connection has subscribed (or had a subscription refused) and announced
	// itself (tests).
	Ready     chan struct{}
	readyOnce sync.Once

	// publishCtx ends when a stop gives up on the broker: everything still to publish after the drain shares one
	// stopGrace instead of waiting for the broker one after the other.
	publishCtx  context.Context
	stopPublish context.CancelFunc
	stopGrace   time.Duration // 0: 3 s
	publishWait time.Duration // 0: 10 s, for one job's answers
}

type job struct {
	id     string
	model  string
	source string // "request" or "frigate"
	image  []byte
	url    string // fetched by the worker (Frigate snapshot, {"url": …})
	entity entity
	key    string // dedupe key, "" when the client gave no id

	owner     bool // a request that holds its id in b.reqs (cleared when it gives the id back)
	hubCalled bool // the hub was called for this job (it may have run the model)
	sum       [32]byte

	camera, rule, frigateLabel string

	responseTopic string
	correlation   []byte
	enqueued      time.Time
	announced     <-chan struct{} // closed once the entity's discovery is out (a new camera); nil: nothing to wait for
}

// bgQueue is the number of refusals and announces waiting for the background publisher.
const bgQueue = 64

// New checks the configuration's secrets and files; Run connects.
func New(cfg *Config, version string, log *slog.Logger) (*Bridge, error) {
	h, err := newHubClient(cfg.Hub, version)
	if err != nil {
		return nil, err
	}
	publishCtx, stopPublish := context.WithCancel(context.Background())
	lim := newLimiter(cfg.Limits.RatePerMinute)
	h.wait = lim.Wait
	allow := append([]string(nil), cfg.Fetch.AllowHosts...)
	if cfg.Frigate.URL != "" {
		u, _ := url.Parse(cfg.Frigate.URL)
		allow = append(allow, u.Host)
	}
	return &Bridge{
		cfg: cfg, version: version, log: log, hub: h,
		fetch:   newFetcher(allow, cfg.maxPayload(), time.Duration(cfg.Frigate.TimeoutSec)*time.Second),
		seen:    newDedupe(time.Duration(cfg.Limits.DedupeTTLMin)*time.Minute, cfg.Limits.DedupeMax),
		reqs:    newReqStore(time.Duration(cfg.Limits.DedupeTTLMin)*time.Minute, cfg.Limits.DedupeMax, maxStoredAnswers, maxStoredAnswer),
		lim:     lim,
		jobs:    make(chan *job, cfg.Limits.QueueSize),
		dynamic: map[string]entity{},
		bg:      make(chan func(), bgQueue),
		Ready:   make(chan struct{}),

		publishCtx: publishCtx, stopPublish: stopPublish,
	}, nil
}

func (b *Bridge) statusTopic() string    { return b.cfg.MQTT.TopicPrefix + "/bridge/status" }
func (b *Bridge) requestPrefix() string  { return b.cfg.MQTT.TopicPrefix + "/request/" }
func (b *Bridge) qos() byte              { return byte(*b.cfg.MQTT.QoS) }
func (b *Bridge) responsePrefix() string { return b.cfg.MQTT.TopicPrefix + "/response/" }

// responseTopicOK limits MQTT v5 response topics to <prefix>/response/…: the bridge publishes with its own
// broker rights, so a requester must not be able to point it at discovery, status, state, request or any
// other topic (confused deputy).
func (b *Bridge) responseTopicOK(t string) bool {
	rest, ok := strings.CutPrefix(t, b.responsePrefix())
	return ok && rest != "" && len(t) <= 256 && topicSegmentsOK(rest) && !strings.Contains(rest, "//")
}

// Run connects to the broker and serves until ctx ends, then publishes "offline", finishes the jobs it can
// within drain, and disconnects. After the drain it returns within stopGrace, also without a broker.
func (b *Bridge) Run(ctx context.Context, drain time.Duration) error {
	mc, err := b.mqttConfig()
	if err != nil {
		return err
	}
	if err := b.startHealth(ctx); err != nil {
		return err
	}
	workCtx, stopWork := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWork()
	var wg sync.WaitGroup
	for range b.cfg.Limits.Workers {
		wg.Go(func() {
			for j := range b.jobs {
				b.process(workCtx, j)
			}
		})
	}

	bgStop := make(chan struct{})
	defer func() {
		close(bgStop)
		if n := b.dropBackground(); n > 0 {
			b.log.Warn("shutting down, dropping queued background publishes", "count", n)
		}
	}()
	go func() {
		for {
			select {
			case f := <-b.bg:
				f()
			case <-bgStop:
				return
			}
		}
	}()

	connCtx, stopConn := context.WithCancel(context.WithoutCancel(ctx))
	defer stopConn()
	cm, err := autopaho.NewConnection(connCtx, mc)
	if err != nil {
		return err
	}
	b.cm.Store(cm)

	<-ctx.Done()
	grace := cmp.Or(b.stopGrace, 3*time.Second)
	b.connDown() // ends a resubscribe loop
	b.log.Info("shutting down")
	b.qmu.Lock()
	b.closed = true
	close(b.jobs)
	b.qmu.Unlock()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(drain):
		b.log.Warn("drain timeout, dropping the remaining jobs")
		stopWork()
		time.AfterFunc(grace, b.stopPublish)
		<-done
	}
	pctx, cancel := context.WithTimeout(b.publishCtx, grace)
	defer cancel()
	_ = b.publish(pctx, message{topic: b.statusTopic(), payload: []byte("offline"), retain: true})
	_ = cm.Disconnect(pctx)
	return nil
}

func (b *Bridge) mqttConfig() (autopaho.ClientConfig, error) {
	c := b.cfg.MQTT
	u, err := url.Parse(c.URL)
	if err != nil {
		return autopaho.ClientConfig{}, err
	}
	var tlsCfg *tls.Config
	switch u.Scheme {
	case "mqtts", "ssl", "tls", "wss":
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}
		if c.CAFile != "" {
			pem, err := os.ReadFile(c.CAFile)
			if err != nil {
				return autopaho.ClientConfig{}, fmt.Errorf("mqtt.caFile: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return autopaho.ClientConfig{}, errors.New("mqtt.caFile: no PEM certificates")
			}
			tlsCfg.RootCAs = pool
		}
		if c.CertFile != "" {
			cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
			if err != nil {
				return autopaho.ClientConfig{}, fmt.Errorf("mqtt.certFile/keyFile: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
	}
	// Refuse packets far beyond the image limit at the protocol level (the broker drops them), so a huge
	// publish cannot exhaust memory; up to that, oversize requests get a payload_too_large result.
	maxPacket := uint32(min(2*b.cfg.maxPayload()+64*1024, 256<<20))
	// The broker sends at most this many unacknowledged QoS 1 messages: about what the queue and the workers
	// can hold, instead of paho's default of 65535 buffered publishes.
	recvMax := uint16(min(max(b.cfg.Limits.QueueSize+b.cfg.Limits.Workers, 16), 65535))
	mc := autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{u},
		TlsCfg:                        tlsCfg,
		KeepAlive:                     uint16(c.KeepAliveSec),
		CleanStartOnInitialConnection: true,
		SessionExpiryInterval:         0,
		ReconnectBackoff:              b.reconnectDelay,
		ConnectTimeout:                10 * time.Second,
		ConnectUsername:               c.Username,
		ConnectPassword:               []byte(c.password),
		WillMessage:                   &paho.WillMessage{Topic: b.statusTopic(), Payload: []byte("offline"), QoS: 1, Retain: true},
		ConnectPacketBuilder: func(p *paho.Connect, _ *url.URL) (*paho.Connect, error) {
			if p.Properties == nil {
				p.Properties = &paho.ConnectProperties{}
			}
			p.Properties.MaximumPacketSize = &maxPacket
			p.Properties.ReceiveMaximum = &recvMax
			return p, nil
		},
		OnConnectionUp: func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
			b.cm.Store(cm) // may run before NewConnection returns
			b.connectedAt = time.Now()
			b.log.Info("mqtt connected", "broker", u.Host)
			go b.onUp(cm, b.conns.Add(1)) // number taken here, so a late goroutine cannot take a newer one
		},
		OnConnectionDown: func() bool {
			b.connDown()
			b.log.Warn("mqtt connection lost")
			return true // keep reconnecting
		},
		// The broker publishes the will (offline) at a stop too: our own offline may not get out within stopGrace.
		DisconnectPacketBuilder: func() *paho.Disconnect {
			return &paho.Disconnect{ReasonCode: packets.DisconnectDisconnectWithWillMessage}
		},
		OnConnectError: func(err error) { b.log.Warn("mqtt connect failed", "err", err.Error()) },
		ClientConfig: paho.ClientConfig{
			ClientID: c.ClientID,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(pr paho.PublishReceived) (bool, error) { b.onMessage(pr.Packet); return true, nil },
			},
			OnClientError: func(err error) { b.log.Warn("mqtt client error", "err", err.Error()) },
			OnServerDisconnect: func(d *paho.Disconnect) {
				if d.ReasonCode == packets.DisconnectSessionTakenOver {
					b.log.Error("mqtt session taken over: another client uses the same mqtt.clientId, give each bridge its own", "clientId", c.ClientID)
					return
				}
				b.log.Warn("mqtt broker closed the connection", "reason", fmt.Sprintf("0x%02X", d.ReasonCode))
			},
		},
	}
	if c.Username == "" {
		mc.ConnectUsername, mc.ConnectPassword = "", nil
	}
	return mc, nil
}

// reconnectDelay is the wait before connection attempt n (0 = the first one after a connection was lost). A failed
// attempt is repeated after 2 s. The first one starts at once, unless the lost connection lasted under 30 s: then it
// waits 2 s, doubling to 1 min. Two bridges with one client id end each other's connection, and would otherwise do
// that without a pause.
func (b *Bridge) reconnectDelay(attempt int) time.Duration {
	if attempt > 0 {
		return 2 * time.Second
	}
	if time.Since(b.connectedAt) >= 30*time.Second {
		b.reconnectWait = 0
	} else {
		b.reconnectWait = min(max(2*b.reconnectWait, 2*time.Second), time.Minute)
	}
	return b.reconnectWait
}

// onUp subscribes, marks the bridge online and (re)announces every entity. Runs on every (re)connect.
//
// A refused subscription (SUBACK reason >= 0x80, usually a broker ACL without that topic) or a SUBACK
// timeout does not keep the bridge offline: the granted topics work, so it still publishes online and
// announces, logs each refused topic as an error, reports unhealthy (health 503 "subscription_refused")
// and subscribes to the refused topics again with backoff (5 s doubling to 5 min) until they are granted
// or the connection changes.
func (b *Bridge) onUp(cm *autopaho.ConnectionManager, conn int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	failed := b.subscribe(ctx, cm, b.subscriptions())
	if b.afterSubscribe != nil {
		b.afterSubscribe()
	}
	if !b.setState(conn, len(failed) == 0) {
		return // a newer connection owns the state now
	}
	if err := b.publish(ctx, message{topic: b.statusTopic(), payload: []byte("online"), retain: true}); err != nil {
		b.log.Warn("publishing status", "err", err.Error())
	}
	b.announceAll(ctx)
	b.readyOnce.Do(func() { close(b.Ready) })
	if len(failed) > 0 {
		go b.resubscribe(cm, conn, failed)
	}
}

// resubscribe retries refused subscriptions while connection conn lasts.
func (b *Bridge) resubscribe(cm *autopaho.ConnectionManager, conn int64, subs []paho.SubscribeOptions) {
	wait := cmp.Or(b.subRetry, 5*time.Second)
	for len(subs) > 0 {
		t := time.NewTimer(wait)
		<-t.C
		if b.conns.Load() != conn {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		subs = b.subscribe(ctx, cm, subs)
		cancel()
		wait = min(2*wait, 5*time.Minute)
	}
	if b.setState(conn, true) {
		b.log.Info("mqtt subscriptions complete")
	}
}

// connDown marks the bridge disconnected and ends what the current connection still runs.
func (b *Bridge) connDown() {
	b.smu.Lock()
	defer b.smu.Unlock()
	b.conns.Add(1)
	b.up.Store(false)
	b.subFailed.Store(false)
}

// setState sets the health state for connection conn if it is still the current one, and reports whether
// it was. A stale onUp or resubscribe loop changes nothing.
func (b *Bridge) setState(conn int64, subscribed bool) bool {
	b.smu.Lock()
	defer b.smu.Unlock()
	if b.conns.Load() != conn {
		return false
	}
	b.subFailed.Store(!subscribed)
	b.up.Store(subscribed)
	return true
}

// subscribe returns the subscriptions that were not granted, logging each.
func (b *Bridge) subscribe(ctx context.Context, cm *autopaho.ConnectionManager, subs []paho.SubscribeOptions) []paho.SubscribeOptions {
	sa, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs})
	if err == nil {
		return nil
	}
	if sa == nil || len(sa.Reasons) != len(subs) { // no usable SUBACK (timeout, connection lost): all failed
		b.log.Error("mqtt subscribe failed", "err", err.Error())
		return subs
	}
	var failed []paho.SubscribeOptions
	for i, r := range sa.Reasons {
		if r >= 0x80 {
			b.log.Error("mqtt subscription refused, check the broker ACL for this topic", "topic", subs[i].Topic, "reason", r)
			failed = append(failed, subs[i])
		}
	}
	return failed
}

// RetainHandling 2: a request or event stored on the broker is old, and would run the model at every reconnect.
func (b *Bridge) subscriptions() []paho.SubscribeOptions {
	subs := []paho.SubscribeOptions{{Topic: b.requestPrefix() + "+", QoS: b.qos(), RetainHandling: 2}}
	if b.cfg.Frigate.URL != "" {
		subs = append(subs, paho.SubscribeOptions{Topic: b.cfg.Frigate.Topic, QoS: b.qos(), RetainHandling: 2})
	}
	if *b.cfg.Discovery.Enabled {
		subs = append(subs, paho.SubscribeOptions{Topic: b.cfg.Discovery.Prefix + "/status", QoS: b.qos()})
	}
	return subs
}

func (b *Bridge) announceAll(ctx context.Context) {
	if !*b.cfg.Discovery.Enabled {
		return
	}
	es := b.staticEntities()
	b.emu.Lock()
	for _, e := range b.dynamic {
		es = append(es, e)
	}
	b.emu.Unlock()
	for _, e := range es {
		b.announce(ctx, e)
	}
}

func (b *Bridge) announce(ctx context.Context, e entity) {
	for _, m := range b.discoveryMessages(e) {
		if err := b.publish(ctx, m); err != nil {
			b.log.Warn("publishing discovery", "topic", m.topic, "err", err.Error())
		}
	}
}

// ensureEntity announces a Frigate rule × camera the first time it is seen, if the rule lists no cameras.
// The announce runs on the background publisher; the returned channel (nil: none) closes when it is done.
func (b *Bridge) ensureEntity(e entity) <-chan struct{} {
	if !*b.cfg.Discovery.Enabled {
		return nil
	}
	b.emu.Lock()
	_, known := b.dynamic[e.objectID]
	if !known {
		for _, s := range b.staticEntities() {
			if s.objectID == e.objectID {
				known = true
			}
		}
	}
	full := false
	if !known {
		if full = len(b.dynamic) >= b.cfg.Discovery.MaxDynamic; !full {
			b.dynamic[e.objectID] = e
		}
	}
	b.emu.Unlock()
	if full {
		// Results are still published; only the HA entity is not created. List cameras in the rule instead.
		b.log.Warn("discovery.maxDynamic reached, camera not announced", "entity", e.objectID)
		return nil
	}
	if known {
		return nil
	}
	done := make(chan struct{})
	if !b.offload(func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		b.announce(ctx, e)
	}) {
		b.emu.Lock()
		delete(b.dynamic, e.objectID) // a later event announces it
		b.emu.Unlock()
		b.log.Warn("publisher busy, camera announced later", "entity", e.objectID)
		return nil
	}
	return done
}

// reannounce runs announceAll on its own goroutine; births that arrive meanwhile collapse into one more run.
func (b *Bridge) reannounce() {
	b.amu.Lock()
	if b.announcing {
		b.annPending = true
		b.amu.Unlock()
		return
	}
	b.announcing = true
	b.amu.Unlock()
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			b.announceAll(ctx)
			cancel()
			b.amu.Lock()
			if !b.annPending {
				b.announcing = false
				b.amu.Unlock()
				return
			}
			b.annPending = false
			b.amu.Unlock()
		}
	}()
}

// dropBackground empties the background publisher's queue and returns how many publishes it dropped.
func (b *Bridge) dropBackground() int {
	n := 0
	for {
		select {
		case <-b.bg:
			n++
		default:
			return n
		}
	}
}

// offload hands f to the background publisher without waiting; false when its queue is full.
func (b *Bridge) offload(f func()) bool {
	select {
	case b.bg <- f:
		return true
	default:
		return false
	}
}

// onMessage runs on the MQTT client's receive goroutine: it must not block, so it only parses, checks and
// enqueues. Refusals and new-camera announces go to the background publisher (b.bg).
func (b *Bridge) onMessage(p *paho.Publish) {
	switch {
	case *b.cfg.Discovery.Enabled && p.Topic == b.cfg.Discovery.Prefix+"/status":
		if string(p.Payload) == "online" { // Home Assistant restarted: announce again
			b.reannounce()
		}
	case b.cfg.Frigate.URL != "" && p.Topic == b.cfg.Frigate.Topic:
		b.onFrigate(p.Payload)
	case strings.HasPrefix(p.Topic, b.requestPrefix()):
		b.onRequest(p)
	}
}

type requestBody struct {
	ID    string `json:"id"`
	Image string `json:"image"` // base64 (standard or URL alphabet), optionally a data: URL
	URL   string `json:"url"`
}

func (b *Bridge) onRequest(p *paho.Publish) {
	model := strings.TrimPrefix(p.Topic, b.requestPrefix())
	if !modelRe.MatchString(model) {
		b.log.Warn("request on an invalid model topic dropped")
		return
	}
	j := &job{model: model, source: "request", entity: b.modelEntity(model), enqueued: time.Now()}
	if p.Properties != nil {
		if rt := p.Properties.ResponseTopic; rt != "" {
			if b.responseTopicOK(rt) {
				j.responseTopic = rt
				j.correlation = p.Properties.CorrelationData
			} else {
				b.log.Warn("response topic outside " + b.responsePrefix() + " ignored")
			}
		}
		// Correlation data names the answer; it is not an idempotency key: clients often send the same
		// value with every request.
		if c := string(p.Properties.CorrelationData); idRe.MatchString(c) {
			j.id = c
		}
	}
	max := b.cfg.maxPayload()
	payload := p.Payload
	j.sum = sha256.Sum256(payload)
	var reqErr *apiError
	bodyID := false
	if t := bytes.TrimLeft(payload, " \t\r\n"); len(t) > 0 && t[0] == '{' {
		// base64 is 4/3 of the image, plus a line break per 76 characters (MIME, GNU base64): CRLF escaped in
		// JSON is 4 bytes.
		if lim := max * 4 / 3; int64(len(payload)) > lim+lim/19+4096 {
			reqErr = tooLarge(max)
		} else {
			var rb requestBody
			if err := json.Unmarshal(payload, &rb); err != nil {
				reqErr = errorf(400, "bad_request", "the JSON request does not parse")
			} else {
				if rb.ID != "" {
					if idRe.MatchString(rb.ID) {
						j.id, bodyID = rb.ID, true
					} else {
						reqErr = errorf(400, "bad_request", "id must be [A-Za-z0-9._-]{1,64}")
					}
				}
				switch {
				case reqErr != nil:
				case rb.Image != "" && rb.URL != "":
					reqErr = errorf(400, "bad_request", "send image or url, not both")
				case rb.Image != "":
					img, err := decodeImage(rb.Image)
					if err != nil {
						reqErr = errorf(400, "bad_request", "image is not base64")
					} else if int64(len(img)) > max {
						reqErr = tooLarge(max)
					}
					j.image = img
				case rb.URL != "":
					j.url = rb.URL
				default:
					reqErr = errorf(400, "bad_request", "a JSON request needs image (base64) or url")
				}
			}
		}
	} else if int64(len(payload)) > max {
		reqErr = tooLarge(max)
	} else if len(payload) == 0 {
		reqErr = errorf(411, "empty_body", "empty request")
	} else {
		j.image = payload
	}
	if j.id == "" {
		j.id = newID()
	}
	if bodyID {
		j.key = reqKey(model, j.id)
	}
	if reqErr == nil && !b.cfg.modelAllowed(model) {
		reqErr = errorf(404, "model_not_allowed", "model %s is not in the bridge's models list", model)
	}
	if reqErr != nil {
		b.log.Info("request refused", "model", model, "id", j.id, "code", reqErr.Code)
		j.image = nil
		if !b.offload(func() { b.finish(j, nil, reqErr) }) {
			b.log.Warn("publisher busy, refusal not published", "model", model, "id", j.id)
		}
		return
	}
	if j.key != "" {
		kind, answer := b.reqs.begin(j.key, j.sum)
		if kind != dupNew {
			b.duplicate(j, kind, answer)
			return
		}
		j.owner = true
	}
	b.enqueue(j)
}

// duplicate answers a request whose id is already known, without running it: with the first answer when the
// first finished and the answer is still kept, else 409. The answer goes to the duplicate's MQTT v5 response
// topic if it set one (so whoever waits for the first is not disturbed). Without one, a kept answer or the 409
// for a finished run goes to the result topic, and a 409 for a running or a different first request goes to
// <prefix>/rejected/<model>/<id> with the refused payload's digest.
func (b *Bridge) duplicate(j *job, kind dupKind, answer []byte) {
	j.image = nil
	b.log.Info("duplicate request id", "model", j.model, "id", j.id, "first", kind.String())
	// Without a response topic, a 409 for a running or different first request goes to the rejected topic: on
	// the result topic it would reach whoever waits for the first request as its answer.
	topic := b.resultTopic(j)
	if answer == nil && j.responseTopic == "" && (kind == dupRunning || kind == dupMismatch) {
		topic = b.rejectedTopic(j)
		b.log.Warn("duplicate request id without a response topic, refused on the rejected topic", "model", j.model, "id", j.id, "first", kind.String())
	}
	body := answer
	if body == nil {
		ttl := b.cfg.Limits.DedupeTTLMin
		var e *apiError
		switch kind {
		case dupRunning:
			e = errorf(409, "duplicate_request_running", "a request with id %s is still running; its result follows on %s", j.id, b.resultTopic(j))
		case dupMismatch:
			e = errorf(409, "duplicate_request_mismatch", "id %s was used for a different request in the last %d min; send a new id", j.id, ttl)
		default:
			e = errorf(409, "duplicate_request_done", "a request with id %s already ran in the last %d min and its answer is no longer kept; send a new id", j.id, ttl)
		}
		body, _ = json.Marshal(b.buildResult(j, nil, e))
	}
	if !b.offload(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if j.responseTopic != "" {
			b.publishResponse(ctx, j, body)
			return
		}
		if err := b.publish(ctx, message{topic: topic, payload: body}); err != nil {
			b.log.Warn("publishing result", "topic", topic, "err", err.Error())
		}
	}) {
		b.log.Warn("publisher busy, duplicate answer not published", "model", j.model, "id", j.id)
	}
}

// release gives a job's dedupe key back, so a later redelivery, retry or Frigate update may run it.
func (b *Bridge) release(j *job) {
	switch {
	case j.source == "frigate" && j.key != "":
		b.seen.Forget(j.key)
	case j.owner:
		b.reqs.forget(j.key)
		j.owner = false
	}
}

func reqKey(model, id string) string { return "req:" + model + ":" + id }

func (b *Bridge) rejectedTopic(j *job) string {
	return b.cfg.MQTT.TopicPrefix + "/rejected/" + j.model + "/" + j.id
}

func (b *Bridge) resultTopic(j *job) string {
	return b.cfg.MQTT.TopicPrefix + "/result/" + j.model + "/" + j.id
}

func decodeImage(s string) ([]byte, error) {
	if strings.HasPrefix(s, "data:") {
		if i := strings.Index(s, ","); i > 0 {
			s = s[i+1:]
		}
	}
	if strings.ContainsAny(s, " \t\r\n") { // line-wrapped (GNU base64, MIME): the breaks are not data
		s = strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, s)
	}
	s = strings.TrimRight(s, "=")
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(s)
}

func (b *Bridge) onFrigate(payload []byte) {
	if len(payload) > 1<<20 {
		return
	}
	ev, ok := parseFrigateEvent(payload)
	if !ok {
		b.log.Debug("frigate message without a usable event id/camera ignored")
		return
	}
	for i := range b.cfg.Frigate.Rules {
		r := &b.cfg.Frigate.Rules[i]
		if !r.matches(ev) {
			continue
		}
		key := "frigate:" + r.Name + ":" + ev.After.ID
		if !b.seen.First(key) {
			continue // this event already ran for this rule (idempotent on Frigate's event id)
		}
		e := b.frigateEntity(r, ev.After.Camera)
		announced := b.ensureEntity(e)
		b.enqueue(&job{announced: announced,
			id: ev.After.ID, model: r.Model, source: "frigate", entity: e, key: key,
			url:    r.snapshotURL(b.cfg.Frigate.URL, ev.After.ID),
			camera: ev.After.Camera, rule: r.Name, frigateLabel: ev.After.Label,
			enqueued: time.Now(),
		})
	}
}

// enqueue never blocks: with the queue full the job is answered "busy" at once.
func (b *Bridge) enqueue(j *job) {
	b.qmu.RLock()
	defer b.qmu.RUnlock()
	if b.closed {
		b.release(j)
		return
	}
	select {
	case b.jobs <- j:
	default:
		b.release(j) // a later redelivery, retry or Frigate update may try again
		j.image = nil
		b.log.Warn("queue full", "model", j.model, "id", j.id)
		if !b.offload(func() {
			b.finish(j, nil, errorf(429, "busy", "the bridge's queue is full; try again later"))
		}) {
			b.log.Debug("publisher busy, busy answer not published", "model", j.model, "id", j.id)
		}
	}
}

// frigateAttempts is how many times one Frigate event runs per rule when its runs fail (a later update of
// the event tries again).
const frigateAttempts = 3

func (b *Bridge) process(ctx context.Context, j *job) {
	defer func() { j.image = nil }() // nothing keeps the image after the job
	// A new camera's discovery goes out before its first result.
	if j.announced != nil {
		select {
		case <-j.announced:
		case <-ctx.Done():
		}
	}
	fail := func(e *apiError) {
		b.frigateFailed(j)
		b.finish(j, nil, e)
	}
	if time.Since(j.enqueued) > b.cfg.maxQueueWait() {
		fail(errorf(504, "expired", "waited longer than %s in the queue", b.cfg.maxQueueWait()))
		return
	}
	if err := b.lim.Wait(ctx); err != nil {
		fail(errorf(503, "shutting_down", "the bridge is stopping"))
		return
	}
	if j.url != "" {
		img, err := b.fetch.Get(ctx, j.url)
		if err != nil {
			fail(asAPIError(err))
			return
		}
		j.image = img
	}
	start := time.Now()
	j.hubCalled = true
	r, err := b.hub.Run(ctx, j.model, j.image)
	if err != nil {
		b.log.Info("run failed", "model", j.model, "id", j.id, "source", j.source, "err", err.Error())
		fail(asAPIError(err))
		return
	}
	b.log.Info("run", "model", j.model, "id", j.id, "source", j.source, "node", r.ServedBy, "ms", time.Since(start).Milliseconds())
	if j.source == "frigate" {
		b.fmu.Lock()
		delete(b.fails, j.key)
		b.fmu.Unlock()
	}
	b.finish(j, r, nil)
}

// frigateFailed lets a later update of a Frigate event run it again, until frigateAttempts runs failed;
// after that the event stays marked done (for limits.dedupeTTLMin).
func (b *Bridge) frigateFailed(j *job) {
	if j.source != "frigate" || j.key == "" {
		return
	}
	b.fmu.Lock()
	n := b.fails[j.key] + 1
	if n >= frigateAttempts {
		delete(b.fails, j.key)
		b.fmu.Unlock()
		b.log.Info("frigate event failed, not retried again", "rule", j.rule, "id", j.id, "attempts", n)
		return
	}
	if b.fails == nil || len(b.fails) >= b.cfg.Limits.DedupeMax {
		b.fails = map[string]int{} // bounded like the dedupe set
	}
	b.fails[j.key] = n
	b.fmu.Unlock()
	b.seen.Forget(j.key) // before the result is published, so an update right after it runs again
}

func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	return errorf(500, "internal", "%v", err)
}

type labelScore struct {
	Label string  `json:"label"`
	Score float64 `json:"score"`
}

// Result is the JSON published for every job (result topic, response topic, event entity, and — on
// success — the retained state topic).
type Result struct {
	OK            bool                       `json:"ok"`
	ID            string                     `json:"id"`
	Model         string                     `json:"model"`
	Source        string                     `json:"source"`
	Label         string                     `json:"label,omitempty"`
	Score         *float64                   `json:"score,omitempty"`
	Labels        []labelScore               `json:"labels,omitempty"`
	Output        map[string]json.RawMessage `json:"output,omitempty"` // other model outputs (embedding, …)
	Version       string                     `json:"version,omitempty"`
	Ms            float64                    `json:"ms,omitempty"`
	Backend       string                     `json:"backend,omitempty"`
	ServedBy      string                     `json:"servedBy,omitempty"`
	Camera        string                     `json:"camera,omitempty"`
	Rule          string                     `json:"rule,omitempty"`
	FrigateLabel  string                     `json:"frigateLabel,omitempty"`
	Error         *apiError                  `json:"error,omitempty"`
	PayloadSHA256 string                     `json:"payloadSha256,omitempty"` // hex sha256 of the request payload this answers
	Time          string                     `json:"ts"`
	EventType     string                     `json:"event_type,omitempty"` // only on the event entity's topic
}

func (b *Bridge) buildResult(j *job, r *runResult, e *apiError) Result {
	res := Result{OK: e == nil, ID: j.id, Model: j.model, Source: j.source, Camera: j.camera, Rule: j.rule,
		FrigateLabel: j.frigateLabel, Error: e, Time: time.Now().UTC().Format(time.RFC3339Nano)}
	if j.source == "request" {
		res.PayloadSHA256 = hex.EncodeToString(j.sum[:])
	}
	if r == nil {
		return res
	}
	res.Version, res.Ms, res.Backend, res.ServedBy = r.Model.Version, r.Ms, r.Backend, r.ServedBy
	for k, v := range r.Output {
		if k == "labels" {
			var ls []labelScore
			if json.Unmarshal(v, &ls) == nil {
				sort.SliceStable(ls, func(a, c int) bool { return ls[a].Score > ls[c].Score })
				if len(ls) > b.cfg.TopK {
					ls = ls[:b.cfg.TopK]
				}
				res.Labels = ls
				if len(ls) > 0 {
					res.Label, res.Score = ls[0].Label, &ls[0].Score
				}
				continue
			}
		}
		if res.Output == nil {
			res.Output = map[string]json.RawMessage{}
		}
		res.Output[k] = v
	}
	return res
}

// finish publishes a job's outcome: <prefix>/result/<model>/<id>, the MQTT v5 response topic if the request
// had one, the entity's event topic, and on success the retained state topic.
func (b *Bridge) finish(j *job, r *runResult, e *apiError) {
	res := b.buildResult(j, r, e)
	body, _ := json.Marshal(res)
	// A request that does not own its id (a malformed request or a correlation-data id that reuses an id another
	// request holds) must not answer on that id's result topic, where the other requester waits.
	resultTopic := b.resultTopic(j)
	if j.source == "request" && !j.owner && b.reqs.held(reqKey(j.model, j.id)) {
		resultTopic = b.rejectedTopic(j)
		if j.responseTopic != "" {
			resultTopic = ""
		}
		b.log.Warn("request id held by another request, not answered on its result topic", "model", j.model, "id", j.id)
	}
	if j.owner {
		// Before publishing, so a retry right after the answer finds it. A job that never reached the hub did
		// not run the model: its id is given back and a retry runs; otherwise a retry gets this answer.
		if j.hubCalled {
			b.reqs.finish(j.key, body)
			j.owner = false
		} else {
			b.release(j)
		}
	}
	ctx, cancel := context.WithTimeout(b.publishCtx, cmp.Or(b.publishWait, 10*time.Second))
	defer cancel()
	// Home Assistant gets a compact copy: its state attributes are capped (the recorder drops attributes over
	// 16 KB, an embedding alone is ~15 KB of JSON), so large outputs are summarised there. The result and
	// response topics keep the full output.
	ha := res
	ha.Output = compactOutput(res.Output)
	state, _ := json.Marshal(ha)
	// Order: retained state, HA event, then the result topic, so whoever waits on the result finds the
	// state already updated.
	var msgs []message
	if res.OK {
		msgs = append(msgs, message{topic: j.entity.stateTopic, payload: state, retain: true})
	}
	ha.EventType = "result"
	if !res.OK {
		ha.EventType = "error"
	}
	ev, _ := json.Marshal(ha)
	msgs = append(msgs, message{topic: j.entity.eventTopic, payload: ev})
	if resultTopic != "" {
		msgs = append(msgs, message{topic: resultTopic, payload: body})
	}
	for _, m := range msgs {
		if err := b.publish(ctx, m); err != nil {
			b.log.Warn("publishing result", "topic", m.topic, "err", err.Error())
		}
	}
	if j.responseTopic != "" {
		b.publishResponse(ctx, j, body)
	}
}

// publishResponse sends body to the request's MQTT v5 response topic with its correlation data.
func (b *Bridge) publishResponse(ctx context.Context, j *job, body []byte) {
	cm := b.cm.Load()
	if cm == nil {
		return
	}
	_, err := cm.Publish(ctx, &paho.Publish{Topic: j.responseTopic, QoS: b.qos(), Payload: body,
		Properties: &paho.PublishProperties{CorrelationData: j.correlation, ContentType: "application/json"}})
	if err != nil {
		b.log.Warn("publishing response", "err", err.Error())
	}
}

// maxHAOutput is the largest model output (JSON bytes) passed to Home Assistant as is.
const maxHAOutput = 1024

// compactOutput replaces outputs larger than maxHAOutput by {"omitted":true,"bytes":n} (plus "length" for
// an array, e.g. an embedding's dimension); small outputs pass unchanged.
func compactOutput(out map[string]json.RawMessage) map[string]json.RawMessage {
	if out == nil {
		return nil
	}
	c := make(map[string]json.RawMessage, len(out))
	for k, v := range out {
		if len(v) <= maxHAOutput {
			c[k] = v
			continue
		}
		s := map[string]any{"omitted": true, "bytes": len(v)}
		var arr []json.RawMessage
		if json.Unmarshal(v, &arr) == nil {
			s["length"] = len(arr)
		}
		c[k], _ = json.Marshal(s)
	}
	return c
}

func (b *Bridge) publish(ctx context.Context, m message) error {
	cm := b.cm.Load()
	if cm == nil {
		return errors.New("not connected")
	}
	if err := cm.AwaitConnection(ctx); err != nil {
		return err
	}
	_, err := cm.Publish(ctx, &paho.Publish{Topic: m.topic, QoS: b.qos(), Retain: m.retain, Payload: m.payload})
	return err
}
