// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.graphics.Bitmap;

import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.api.ImageDecoder;
import dev.kinherd.app.api.ImageEncoder;
import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.config.ConfigException;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.LegacyMigration;
import dev.kinherd.app.model.ModelRegistry;
import dev.kinherd.app.model.PackageVerifier;
import dev.kinherd.app.model.Sha256Verifier;
import dev.kinherd.app.model.SignatureVerifier;
import dev.kinherd.app.node.Backoff;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.sched.RunStats;
import dev.kinherd.app.peer.DiscoveredGateways;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.peer.HttpsPeerTransport;
import dev.kinherd.app.peer.NodeRegistrar;
import dev.kinherd.app.peer.Peer;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.security.CallbackToken;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.function.Consumer;

/**
 * Wires the gateway's transport-independent parts: config → migration → model registry → scheduler → API.
 * Contains no Android framework calls (the runner factory and image decoder are injected), so start-up can be
 * reasoned about and tested apart from the service. The HTTP server, network binding and power policy live in
 * {@link GatewayService}.
 */
final class GatewayCore {
    final GatewayConfig config;
    final ModelScheduler scheduler;
    final GatewayApi api;
    final Metrics metrics;
    /** Hub mode: model nodes (configured and registered) and what they offer; empty in node mode. */
    final PeerDirectory peers;
    /** Node mode with a "hub" block: registers with the hub every 30 s; null otherwise. */
    final NodeRegistrar registrar;
    /** Node mode with a websocket "hub" link: the outbound connection to the hub (started by the service); null otherwise. */
    final HubLink hubLink;
    /** Paired (websocket) node with {@code "direct"}: tickets, usage and the advertised listener; null otherwise. */
    final dev.kinherd.app.direct.DirectNode direct;
    /** The one HTTPS client for node / hub traffic, bound by the service to the LAN network it serves on. */
    final HttpsPeerTransport transport;
    /** Gateways seen via mDNS (filled by the Android glue; served on GET /v1/peers). */
    final DiscoveredGateways discovered;
    /** Rejected package directories → reason. */
    final Map<String, String> rejected;
    /** Start-up notes for the status screen (config warnings, migration, rejected packages). */
    final List<String> notes;
    /** Packages this start moved to quarantine (their publisher key is no longer trusted). */
    List<dev.kinherd.app.model.KeyQuarantine.Entry> quarantinedNow = Collections.emptyList();
    /** Paired node: the signed revocation list (docs/REVOCATION.md); null otherwise. */
    dev.kinherd.app.model.Revocations revocations;
    /** Node mode with a hub: how long local bearer tokens work (docs/REVOCATION.md, *Local access*); null otherwise. */
    dev.kinherd.app.security.HubLease lease;
    /** app-internal token-ages.json (when each local token was first seen). */
    File tokenAges;

    /** Lines for the status screen: the revocation list and each local token's age and expiry. */
    List<String> liveNotes(long nowMs) {
        List<String> out = new ArrayList<>();
        if (revocations != null) {
            String s = revocations.status(config.trustedPublishers, nowMs, config.revocationMaxAgeMs);
            if (s != null) out.add(s);
        }
        String noLease = lease == null ? null : lease.refused(nowMs);
        if (noLease != null && config.tokens.size() > 0) out.add("Local tokens are refused: " + noLease);
        out.addAll(config.tokens.describe(tokenAges, nowMs, lease == null ? -1 : lease.untilMs()));
        return out;
    }

    private GatewayCore(GatewayConfig config, ModelScheduler scheduler, GatewayApi api, Metrics metrics, PeerDirectory peers,
                        NodeRegistrar registrar, HubLink hubLink, dev.kinherd.app.direct.DirectNode direct, HttpsPeerTransport transport,
                        DiscoveredGateways discovered, Map<String, String> rejected, List<String> notes) {
        this.hubLink = hubLink;
        this.direct = direct;
        this.config = config; this.scheduler = scheduler; this.api = api; this.metrics = metrics; this.rejected = rejected;
        this.peers = peers; this.registrar = registrar; this.transport = transport; this.discovered = discovered;
        this.notes = Collections.unmodifiableList(notes);
    }

    /**
     * @param modelsDir      adb-pushed packages (external files dir)
     * @param installedDir   packages installed from the hub (app-internal storage; scanned first, wins on the same id)
     * @param vaultToken     node token from pairing, used when gateway.conf's hub block has none (null = not paired)
     * @param hubPin         the hub this node is paired with ({@code HubPin} JSON; null = not paired): no other hub link is accepted
     * @param tweaks         per-model settings of applied recipes
     * @param recipes        hub-link extension for recipe frames (null = none)
     * @param privateDir     app-internal storage (unsent direct usage)
     */
    static GatewayCore create(File privateDir, File filesDir, File modelsDir, File installedDir, String defaultName, String appVersion, RunnerSelector.Factory factory,
                              ImageDecoder decoder, ImageEncoder encoder, Consumer<Bitmap> release, GatewayLog log,
                              java.util.function.Supplier<org.json.JSONObject> device, String vaultToken, String hubPin,
                              Map<String, dev.kinherd.app.model.ModelTweaks> tweaks, HubLink.Extension recipes)
            throws ConfigException, IOException {
        File conf = new File(filesDir, "gateway.conf");
        if (!conf.isFile()) throw new ConfigException("gateway.conf not found in " + filesDir + " (pair with a hub, or push it with adb)");
        GatewayConfig cfg = GatewayConfig.parse(new String(Files.readAllBytes(conf.toPath()), StandardCharsets.UTF_8), defaultName, vaultToken, hubPin);
        List<String> notes = new ArrayList<>(cfg.warnings);
        if (cfg.pairedToken) notes.add("hub token: from pairing (Keystore-encrypted)");
        if (cfg.hubLink != null && cfg.trustedPublishers.isEmpty()) notes.add("no trustedPublishers: recipes and hub packages will be refused");

        String mig = LegacyMigration.migrate(modelsDir);
        if (mig != null) notes.add(mig);
        dev.kinherd.app.model.PackageInstaller.recover(installedDir);
        // packages of a publisher key that is no longer trusted are moved aside before anything loads
        dev.kinherd.app.model.KeyQuarantine.Result quarantine = dev.kinherd.app.model.KeyQuarantine.enforce(
                new File(privateDir, "publisher-keys.json"), cfg.trustedPublishers.keyIds(), System.currentTimeMillis(), installedDir, modelsDir);
        for (dev.kinherd.app.model.KeyQuarantine.Entry e : quarantine.moved)
            log.line("model " + e.id + " " + e.version + " quarantined: publisher key " + e.keyId + " is no longer trusted (" + e.dir + ")");
        for (String err : quarantine.errors) { log.line(err); notes.add(err); }
        for (dev.kinherd.app.model.KeyQuarantine.Entry e : quarantine.quarantined) notes.add(dev.kinherd.app.model.KeyQuarantine.note(e));
        if (recipes instanceof dev.kinherd.app.recipe.RecipeManager) { // recipe outcomes and tweaks of keys not trusted now
            dev.kinherd.app.recipe.RecipeStore rs = ((dev.kinherd.app.recipe.RecipeManager) recipes).store();
            rs.dropUntrusted(cfg.trustedPublishers.keyIds(), System.currentTimeMillis());
            if (tweaks != null) { tweaks = new java.util.LinkedHashMap<>(tweaks); tweaks.keySet().retainAll(rs.tweaks().keySet()); }
        }
        if (tweaks != null && !quarantine.moved.isEmpty()) {
            tweaks = new java.util.LinkedHashMap<>(tweaks);
            for (dev.kinherd.app.model.KeyQuarantine.Entry e : quarantine.moved) tweaks.remove(e.id);
        }

        // a signed revocation list (docs/REVOCATION.md): what it names moves to quarantine before anything loads
        String pairing = pairingId(cfg, hubPin); // the list and the token lease belong to this pairing only
        dev.kinherd.app.model.Revocations revs = pairing != null
                ? dev.kinherd.app.model.Revocations.shared(new File(privateDir, "revocations.json"), pairing) : null;
        Map<String, String> failedMoves = new java.util.LinkedHashMap<>(quarantine.failed);
        List<dev.kinherd.app.model.KeyQuarantine.Entry> movedNow = new ArrayList<>(quarantine.moved);
        if (revs != null && revs.list() != null) {
            dev.kinherd.app.model.KeyQuarantine.Result rq = dev.kinherd.app.model.KeyQuarantine.enforceRevocations(revs.list(), System.currentTimeMillis(), installedDir, modelsDir);
            for (dev.kinherd.app.model.KeyQuarantine.Entry e : rq.moved) log.line("model " + e.id + " " + e.version + " quarantined: " + e.reason + " (" + e.dir + ")");
            for (String err : rq.errors) { log.line(err); notes.add(err); }
            for (dev.kinherd.app.model.KeyQuarantine.Entry e : rq.moved) notes.add(dev.kinherd.app.model.KeyQuarantine.note(e));
            failedMoves.putAll(rq.failed);
            movedNow.addAll(rq.moved);
            if (recipes instanceof dev.kinherd.app.recipe.RecipeManager) {
                dev.kinherd.app.recipe.RecipeStore rs = ((dev.kinherd.app.recipe.RecipeManager) recipes).store();
                rs.dropRevoked(revs.list(), System.currentTimeMillis());
                if (tweaks != null) { tweaks = new java.util.LinkedHashMap<>(tweaks); tweaks.keySet().retainAll(rs.tweaks().keySet()); }
            }
            if (tweaks != null && !rq.moved.isEmpty()) {
                tweaks = new java.util.LinkedHashMap<>(tweaks);
                for (dev.kinherd.app.model.KeyQuarantine.Entry e : rq.moved) tweaks.remove(e.id);
            }
        }

        ModelRegistry.Scan scan = new ModelRegistry(PackageVerifier.all(new Sha256Verifier(),
                new SignatureVerifier(cfg.requireSignature, cfg.trustedPublishers))).scan(installedDir, modelsDir);
        scan = scan.without(failedMoves); // a failed quarantine move is never loaded
        for (Map.Entry<String, String> e : scan.rejected.entrySet()) notes.add("model " + e.getKey() + " rejected: " + e.getValue());
        if (scan.accepted.isEmpty()) notes.add("no models installed in " + modelsDir + " or " + installedDir);
        Map<String, dev.kinherd.app.model.ModelPackage> pkgs = new java.util.LinkedHashMap<>();
        for (Map.Entry<String, dev.kinherd.app.model.ModelPackage> e : scan.accepted.entrySet()) {
            dev.kinherd.app.model.ModelTweaks t = tweaks == null ? null : tweaks.get(e.getKey());
            pkgs.put(e.getKey(), t == null ? e.getValue() : e.getValue().withTweaks(t));
            if (t != null) notes.add("model " + e.getKey() + " tweaks " + t);
        }

        Map<String, String> sums = manifestSums(pkgs); // for the hub, and for list entries that name one
        java.util.function.BiPredicate<String, String> revoked = revs == null ? null : (id, v) -> revs.revoked(id, v, sums.get(id));
        List<dev.kinherd.app.model.ModelPackage> chatPkgs = new ArrayList<>();
        for (dev.kinherd.app.model.ModelPackage p : pkgs.values()) if (p.manifest.isChat()) chatPkgs.add(p);
        dev.kinherd.app.chat.ChatModels chat = chatModels(cfg, pkgs, privateDir, log, notes, revoked, sums); // takes the chat packages out of pkgs
        ModelScheduler sched = new ModelScheduler(pkgs, new RunnerSelector(factory),
                new ModelScheduler.Options(cfg.queueSize, cfg.idleUnloadMs, cfg.memoryBudgetMB), Clock.SYSTEM, release,
                (id, msg) -> log.line("model " + id + " " + msg));
        if (cfg.defaultEmbeddingModel != null && !sched.has(cfg.defaultEmbeddingModel))
            notes.add("defaultEmbeddingModel \"" + cfg.defaultEmbeddingModel + "\" is not installed: /v1/embed will answer 503");

        Metrics metrics = new Metrics();
        HttpsPeerTransport transport = new HttpsPeerTransport();
        boolean hub = cfg.role == Role.HUB;
        PeerDirectory peers = new PeerDirectory(cfg.nodes, transport, Clock.SYSTEM);
        DiscoveredGateways discovered = new DiscoveredGateways(() -> {
            List<Peer> known = new ArrayList<>();
            for (PeerDirectory.State st : peers.snapshot()) known.add(st.peer);
            return known;
        });
        if (!cfg.nodes.isEmpty()) notes.add(cfg.nodes.size() + " configured node(s): " + cfg.nodes);
        GatewayApi api = new GatewayApi(
                new GatewayApi.Settings(cfg.name, appVersion, cfg.defaultEmbeddingModel, cfg.maxBodyBytes, cfg.maxImageSide, cfg.requestTimeoutSeconds,
                        cfg.rateLimitPerMinute, cfg.role),
                cfg.tokens, new RateLimiter(Clock.SYSTEM), sched, decoder, metrics, AuditLog.file(filesDir, cfg.auditMaxBytes),
                Clock.SYSTEM, scan.rejected, hub ? new GatewayApi.Peering(peers, transport, encoder, discovered::json) : GatewayApi.Peering.NONE);
        if (revs != null) api.revocations((model, version, otherOwner) -> {
            if (revs.revoked(model, version, sums.get(model))) return "model " + model + " is revoked by list serial " + revs.list().serial;
            String why = !Boolean.FALSE.equals(otherOwner) ? revs.otherOwnersRefused(cfg.trustedPublishers, System.currentTimeMillis(), cfg.revocationMaxAgeMs) : null;
            return why == null ? null : "jobs of other owners are refused: " + why;
        });
        dev.kinherd.app.security.HubLease lease = !hub && (cfg.hubLink != null || cfg.hub != null)
                ? new dev.kinherd.app.security.HubLease(new File(privateDir, "hub-lease.json"), cfg.localTokenMs, pairing) : null;
        api.lease(lease);
        api.chat(chat);
        NodeRegistrar registrar = null;
        HubLink link = null;
        dev.kinherd.app.direct.DirectNode direct = null;
        List<java.util.concurrent.ExecutorService> threads = new ArrayList<>();
        if (!hub) {
            notes.add("role: model node (serves its hub only" + (cfg.hubLink != null ? ", over an outbound WebSocket to " + cfg.hubLink
                    + (cfg.listen ? "" : "; no inbound port") + ")" : cfg.hub == null ? ", via \"hub\": true tokens)" : ", self-registering over HTTPS)"));
            if (cfg.hubLink != null) {
                HubLink[] self = new HubLink[1];
                if (cfg.direct) {
                    direct = new dev.kinherd.app.direct.DirectNode(cfg.directPort,
                            new dev.kinherd.app.direct.TicketVerifier(Clock.WALL, android.os.SystemClock::elapsedRealtime, () -> {
                                String n = self[0] == null ? null : self[0].nodeName();
                                return n != null ? n : cfg.name;
                            }),
                            new dev.kinherd.app.direct.DirectUsage(new File(privateDir, "direct-usage.json"), Clock.WALL));
                    notes.add("direct connections: on, port " + cfg.directPort + " (Wi-Fi / Ethernet only; tickets from the hub)");
                }
                link = hubLink(threads, cfg, api, sched, chat, appVersion, device == null ? null : device.get(), log, direct, new File(privateDir, LAN_FILE), revs, lease, sums);
                self[0] = link;
                api.servedName(() -> self[0] == null ? null : self[0].nodeName());
                link.setExtension(recipes);
                if (direct != null) direct.usage.setSender(link::send);
            }
            if (cfg.hub != null) {
                CallbackToken cb = CallbackToken.random("hub");
                api.acceptHubToken(cb);
                registrar = new NodeRegistrar(cfg.hub, transport, Clock.SYSTEM, cfg.name, appVersion, cb, () -> localModels(sched),
                        () -> capacity(sched, cfg));
                registrar.lease(lease);
                if (revs != null) registrar.revocations((status, body) -> revocationsFetched(revs, cfg, lease, status, body)); // HTTP mode: polled with each registration
            }
        }
        for (String n : notes) log.line("note: " + n);
        GatewayCore core = new GatewayCore(cfg, sched, api, metrics, peers, registrar, link, direct, transport, discovered, scan.rejected, notes);
        core.linkThreads.addAll(threads);
        core.chat = chat;
        core.chatPackages = Collections.unmodifiableList(chatPkgs);
        core.quarantinedNow = movedNow;
        core.revocations = revs;
        core.lease = lease;
        core.tokenAges = new File(privateDir, "token-ages.json");
        return core;
    }

    /** End-to-end sealing keys (docs/E2E.md); null (sealed jobs refused) when no device key could be made. */
    private static dev.kinherd.app.sealing.NodeSealing sealing(File privateDir, GatewayLog log) {
        try {
            dev.kinherd.app.sealing.Sealing.DeviceSigner device = dev.kinherd.app.sealing.DeviceKeys.load(privateDir);
            dev.kinherd.app.sealing.NodeSealing s = new dev.kinherd.app.sealing.NodeSealing(device, () -> System.currentTimeMillis() / 1000,
                    android.os.SystemClock::elapsedRealtime);
            log.line("sealing: on, device key " + s.shortFingerprint() + " (compare with the hub before pinning)");
            dev.kinherd.app.sealing.BuyerKeys.Secret buyers = dev.kinherd.app.sealing.DeviceKeys.buyerSecret(privateDir, device);
            if (buyers != null) {
                s.setBuyerKeys(new dev.kinherd.app.sealing.BuyerKeys(buyers, () -> System.currentTimeMillis() / 1000, 0));
                log.line("sealing: per-buyer keys on");
            } else {
                log.line("sealing: per-buyer keys off (no secret for them on this device)");
            }
            return s;
        } catch (IOException | java.security.GeneralSecurityException | RuntimeException e) {
            log.line("sealing: off (" + e.getMessage() + ")");
            return null;
        }
    }

    /**
     * Which pairing this node is in (hub URL and a digest of its pin or token), or null without a hub: a new pairing
     * starts with no revocation list and no token lease.
     */
    static String pairingId(GatewayConfig cfg, String hubPin) {
        String url = cfg.hubLink != null ? cfg.hubLink.url : cfg.hub != null ? cfg.hub.url : null;
        if (url == null) return null;
        String secret = hubPin != null ? hubPin : cfg.hubLink != null ? cfg.hubLink.token : cfg.hub.token;
        try {
            byte[] h = java.security.MessageDigest.getInstance("SHA-256").digest(String.valueOf(secret).getBytes(StandardCharsets.UTF_8));
            StringBuilder b = new StringBuilder(url).append('#');
            for (int i = 0; i < 8; i++) b.append(String.format("%02x", h[i]));
            return b.toString();
        } catch (java.security.NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
    }

    /** Set by the Android glue: reload the core after a newer list changed what is revoked. */
    static volatile Runnable revocationsReload;

    /** A GET /v1/revocations answer in HTTP registration mode: applied as in WebSocket mode. */
    static void revocationsFetched(dev.kinherd.app.model.Revocations revs, GatewayConfig cfg, dev.kinherd.app.security.HubLease lease, int status, String body) {
        dev.kinherd.app.model.Revocations.Outcome r = revs.answer(status, body, lease, cfg.trustedPublishers, System.currentTimeMillis());
        Runnable reload = revocationsReload;
        if (r.changed && reload != null) reload.run();
    }

    /** Threads of the hub link, shut down with the core. */
    private final List<java.util.concurrent.ExecutorService> linkThreads = new ArrayList<>();

    private static HubLink hubLink(List<java.util.concurrent.ExecutorService> threads, GatewayConfig cfg, GatewayApi api, ModelScheduler sched,
                                   dev.kinherd.app.chat.ChatModels chat, String appVersion, org.json.JSONObject device,
                                   GatewayLog log, dev.kinherd.app.direct.DirectNode direct, File lanFile,
                                   dev.kinherd.app.model.Revocations revs, dev.kinherd.app.security.HubLease lease, Map<String, String> sums) {
        dev.kinherd.app.lifecycle.ProtectionGate gate = dev.kinherd.app.lifecycle.ProtectionGate.NODE;
        dev.kinherd.app.sealing.NodeSealing sealing = sealing(lanFile.getParentFile(), log);
        api.sealing(sealing); // sealed direct calls (docs/E2E.md §6)
        HubLink.Backend backend = new HubLink.Backend() {
            @Override public dev.kinherd.app.sealing.NodeSealing sealing() { return sealing; }
            @Override public void lanEndpoints(List<NodeProtocol.LanEndpoint> eps) {
                try {
                    String json = new org.json.JSONObject().put("hub", cfg.hubLink.url).put("lan", NodeProtocol.lanJson(eps)).toString();
                    dev.kinherd.app.config.ConfFile.writeAtomically(lanFile, json, false);
                    log.line("hub link: LAN endpoints " + (eps.isEmpty() ? "none" : eps.toString()));
                } catch (IOException | org.json.JSONException e) { log.line("hub link: saving the LAN endpoints failed: " + e.getMessage()); }
            }
            // Owner protections (ProtectionGate.NODE): while paused the node says "serving": false in its protections,
            // withdraws its direct advertisement and refuses jobs; the link itself stays up. It keeps reporting its
            // installed models (so the hub can list and share them) only to a hub whose welcome says routesOnServing;
            // an older hub gets no models while paused, or it would route jobs here (HubLink.reportedModels).
            @Override public org.json.JSONObject protections() { return gate.json(); }
            @Override public org.json.JSONObject direct() { return direct == null ? null : gate.serving() ? direct.advert() : new org.json.JSONObject(); }
            @Override public org.json.JSONObject probe() { return dev.kinherd.app.probe.ProbeCache.latest(); }
            @Override public void approved() { Runnable r = approvedHook; if (r != null) r.run(); }
            @Override public void hubContact(boolean accepted, boolean publishesRevocations) { // docs/REVOCATION.md
                if (lease != null) { if (accepted) lease.confirm(System.currentTimeMillis()); else lease.revoke(); }
                if (accepted && publishesRevocations && revs != null && revs.setHubPublishes())
                    log.line("the hub publishes revocation lists: jobs of other owners need a fresh list");
            }
            @Override public void ticketKeys(Map<String, byte[]> keys) {
                if (direct == null) return;
                direct.tickets.setKeys(keys == null ? Collections.emptyMap() : keys);
                log.line("direct: " + direct.tickets.keyCount() + " ticket key(s) from the hub");
            }
            @Override public HubLink.Answer run(String hubName, String model, String contentType, byte[] body) {
                return run(hubName, model, contentType, body, null);
            }
            @Override public HubLink.Answer run(String hubName, String model, String contentType, byte[] body, String path) {
                return run(hubName, model, contentType, body, path, Boolean.FALSE);
            }
            @Override public HubLink.Answer run(String hubName, String model, String contentType, byte[] body, String path, Boolean otherOwner) {
                return run(hubName, model, contentType, body, path, otherOwner, null);
            }
            @Override public boolean chatStream() { return chat != null && chat.streams(); }
            @Override public HubLink.Answer run(String hubName, String model, String contentType, byte[] body, String path, Boolean otherOwner,
                                                dev.kinherd.app.chat.ChatModels.Job job) {
                if (!gate.serving()) return new HubLink.Answer(503, pausedJson(gate), 60);
                ApiResponse r = api.hubRun(hubName, model, contentType, body, path, otherOwner, job);
                int retry = 0;
                try { String ra = r.headers().get("Retry-After"); if (ra != null) retry = Integer.parseInt(ra.trim()); }
                catch (NumberFormatException ignored) {}
                return new HubLink.Answer(r.status, r.body, retry, r.usage());
            }
            @Override public org.json.JSONArray models() { return reportedModels(sched, chat, sums); }
            @Override public int queue() {
                int q = 0;
                for (ModelStatus s : sched.snapshot()) q += s.queueDepth;
                return q;
            }
            @Override public List<RunStats> stats() {
                List<RunStats> out = new ArrayList<>();
                for (String id : sched.ids()) out.add(sched.runStats(id));
                return out;
            }
        };
        // Each model runs one job and queues queueSize more; more in flight than that would only be refused by the scheduler.
        int models = sched.ids().size() + (chat == null ? 0 : chat.models().length());
        int max = Math.max(1, Math.min(64, models * (cfg.queueSize + 1)));
        ScheduledExecutorService timer = Executors.newSingleThreadScheduledExecutor(r -> { Thread t = new Thread(r, "hub-link"); t.setDaemon(true); return t; });
        java.util.concurrent.ThreadPoolExecutor jobs = new java.util.concurrent.ThreadPoolExecutor(max, max, 30, TimeUnit.SECONDS,
                new java.util.concurrent.LinkedBlockingQueue<>(), r -> { Thread t = new Thread(r, "hub-job"); t.setDaemon(true); return t; });
        jobs.allowCoreThreadTimeOut(true);
        HubLink.Timer t = (r, ms) -> {
            java.util.concurrent.ScheduledFuture<?> f = timer.schedule(() -> { try { r.run(); } catch (Throwable e) { log.line("hub link: " + e); } },
                    ms, TimeUnit.MILLISECONDS);
            return () -> f.cancel(false);
        };
        threads.add(timer);
        threads.add(jobs);
        HubLink link = new HubLink(cfg.hubLink, new OkHttpConnector(appVersion), backend, t, jobs, max, Backoff.standard(), Clock.SYSTEM,
                cfg.name, appVersion, device);
        link.setLan(loadLan(lanFile, cfg.hubLink.url)); // so a start without the internet still reaches the hub on the LAN
        HubLink.Discovery d = lanDiscovery;
        if (d != null) link.setDiscovery(d); // a stale LAN list: look for the hub over mDNS before the public URL
        return link;
    }

    /** SHA-256 of each package's manifest.json (chat packages too), read once per core: an install or a removal starts a new one. */
    static Map<String, String> manifestSums(Map<String, dev.kinherd.app.model.ModelPackage> pkgs) {
        Map<String, String> sums = new java.util.HashMap<>();
        for (Map.Entry<String, dev.kinherd.app.model.ModelPackage> e : pkgs.entrySet())
            sums.put(e.getKey(), dev.kinherd.app.model.KeyQuarantine.manifestSha256(e.getValue().dir));
        return sums;
    }

    /** The models of hello and heartbeat; {@code sums} from {@link #manifestSums}. */
    static org.json.JSONArray reportedModels(ModelScheduler sched, dev.kinherd.app.chat.ChatModels chat, Map<String, String> sums) {
        org.json.JSONArray a = NodeProtocol.models(sched.snapshot(), sums);
        if (chat != null) { org.json.JSONArray c = chat.models(); for (int i = 0; i < c.length(); i++) a.put(c.opt(i)); }
        return a;
    }

    /** The error body of a job refused while the owner protections pause the node. */
    static String pausedJson(dev.kinherd.app.lifecycle.ProtectionGate g) {
        try {
            return new org.json.JSONObject().put("error", new org.json.JSONObject().put("code", "unavailable")
                    .put("message", "paused by the owner's protections: " + g.decision().reason())).toString();
        } catch (org.json.JSONException e) { throw new IllegalStateException(e); }
    }

    /** Runs when the hub link reports this node approved (set by the service; null in tests). */
    static volatile Runnable approvedHook;

    /** mDNS discovery for the hub link (Android NSD, set by CoreHolder; null in tests and without NSD). */
    static volatile HubLink.Discovery lanDiscovery;

    /** The hub's LAN endpoints from its last welcome (docs/NODE_PROTOCOL.md "LAN-first"). */
    static final String LAN_FILE = "hub-lan.json";

    /** Only the list saved for {@code hubUrl}: after pairing with another hub the old hub's LAN must never get the new token. */
    static List<NodeProtocol.LanEndpoint> loadLan(File f, String hubUrl) {
        try {
            if (!f.isFile()) return new ArrayList<>();
            org.json.JSONObject o = new org.json.JSONObject(new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8));
            if (!hubUrl.equals(o.optString("hub"))) return new ArrayList<>();
            return NodeProtocol.lan(o.optJSONArray("lan"));
        } catch (IOException | org.json.JSONException e) {
            return new ArrayList<>();
        }
    }

    private static org.json.JSONArray localModels(ModelScheduler sched) {
        org.json.JSONArray a = new org.json.JSONArray();
        try { for (ModelStatus s : sched.snapshot()) a.put(GatewayApi.modelJson(s)); }
        catch (org.json.JSONException e) { throw new IllegalStateException(e); }
        return a;
    }

    private static org.json.JSONObject capacity(ModelScheduler sched, GatewayConfig cfg) {
        try {
            return new org.json.JSONObject().put("memoryBudgetMB", sched.budgetMB()).put("memoryUsedMB", sched.usedMB())
                    .put("queueSize", cfg.queueSize).put("cpus", Runtime.getRuntime().availableProcessors());
        } catch (org.json.JSONException e) { throw new IllegalStateException(e); }
    }

    /** Node mode: where this node now listens (null when it stopped); registers with the hub right away. */
    void setSelf(String url, String certSha256) {
        NodeRegistrar r = registrar;
        if (r == null) return;
        r.setSelf(url, certSha256);
        ScheduledExecutorService t;
        synchronized (this) { t = poller; }
        if (url != null && t != null) try { t.execute(r::register); } catch (Exception ignored) {}
    }

    private ScheduledExecutorService timer;

    private ScheduledExecutorService poller;

    /**
     * Starts background housekeeping: idle unload every 30 s; on a hub with configured nodes, polling every 60 s; on a
     * node with a "hub" block, registration every 30 s.
     */
    synchronized void start() {
        if (timer != null) return;
        timer = Executors.newSingleThreadScheduledExecutor(r -> { Thread t = new Thread(r, "gateway-timer"); t.setDaemon(true); return t; });
        timer.scheduleWithFixedDelay(() -> { try { scheduler.reapIdle(); } catch (Throwable ignored) {} }, 30, 30, TimeUnit.SECONDS);
        if (!peers.isEmpty() || registrar != null)
            poller = Executors.newSingleThreadScheduledExecutor(r -> { Thread t = new Thread(r, "gateway-nodes"); t.setDaemon(true); return t; });
        if (!peers.isEmpty())
            poller.scheduleWithFixedDelay(() -> { try { peers.pollAll(); } catch (Throwable ignored) {} }, 0,
                    PeerDirectory.POLL_INTERVAL_MS, TimeUnit.MILLISECONDS);
        if (direct != null)
            timer.scheduleWithFixedDelay(() -> { try { direct.usage.tick(); } catch (Throwable ignored) {} },
                    dev.kinherd.app.direct.DirectUsage.FLUSH_MS, dev.kinherd.app.direct.DirectUsage.FLUSH_MS, TimeUnit.MILLISECONDS);
        if (registrar != null)
            poller.scheduleWithFixedDelay(() -> { try { registrar.register(); } catch (Throwable ignored) {} }, 0,
                    NodeRegistrar.INTERVAL_MS, TimeUnit.MILLISECONDS);
    }

    /** Stops housekeeping, waits for running inferences and unloads every model. Blocks; keep off the main thread. */
    void shutdown() {
        if (direct != null) try { direct.usage.flush(); } catch (Throwable ignored) {}
        if (hubLink != null) hubLink.stop();
        for (java.util.concurrent.ExecutorService e : linkThreads) e.shutdownNow();
        synchronized (this) {
            if (timer != null) timer.shutdownNow();
            if (poller != null) poller.shutdownNow();
        }
        scheduler.shutdown();
        if (chat != null) chat.close();
    }

    private dev.kinherd.app.chat.ChatModels chat;
    /** The installed chat packages, loaded or not (the status screen shows them as off without the engine). */
    List<dev.kinherd.app.model.ModelPackage> chatPackages = Collections.emptyList();

    /** The running chat models, or null (engine off, TV build, no chat package). */
    dev.kinherd.app.chat.ChatModels chat() { return chat; }

    /**
     * Takes the chat packages out of {@code pkgs} and, with {@code "chatEngine": true} on a build that has the llama.cpp
     * runtime (litert2), starts them and the on-device endpoint. Off (the default), or on the TV build: null, and the
     * packages stay installed but unloaded, with a note.
     */
    static dev.kinherd.app.chat.ChatModels chatModels(GatewayConfig cfg, Map<String, dev.kinherd.app.model.ModelPackage> pkgs, File privateDir,
                                                      GatewayLog log, List<String> notes) {
        return chatModels(cfg, pkgs, privateDir, log, notes, null, Collections.emptyMap());
    }

    /** As above; {@code revoked} (id, version) says whether the current revocation list names a package, {@code sums} from {@link #manifestSums}. */
    static dev.kinherd.app.chat.ChatModels chatModels(GatewayConfig cfg, Map<String, dev.kinherd.app.model.ModelPackage> pkgs, File privateDir,
                                                      GatewayLog log, List<String> notes, java.util.function.BiPredicate<String, String> revoked,
                                                      Map<String, String> sums) {
        List<dev.kinherd.app.model.ModelPackage> chats = new ArrayList<>();
        for (java.util.Iterator<dev.kinherd.app.model.ModelPackage> it = pkgs.values().iterator(); it.hasNext(); ) {
            dev.kinherd.app.model.ModelPackage p = it.next();
            if (p.manifest.isChat()) { chats.add(p); it.remove(); }
        }
        if (!cfg.chatEngine) {
            for (dev.kinherd.app.model.ModelPackage p : chats) notes.add("chat model " + p.id() + " not loaded: \"chatEngine\" is off");
            return null;
        }
        if (chats.isEmpty()) { // no engine and no endpoint without a chat package
            notes.add("\"chatEngine\" is on, but no chat package is installed");
            return null;
        }
        dev.kinherd.app.chat.ChatModels c = dev.kinherd.app.chat.ChatModels.create(chats,
                new dev.kinherd.app.chat.ChatModels.Options(cfg.queueSize, cfg.chatEndpointPort, privateDir, CHAT_TIMEOUT_SECONDS, revoked, sums), log::line);
        if (c == null) notes.add("\"chatEngine\": this build has no chat runtime (phone build only)");
        else if (c.endpointProblem() != null) notes.add("chat engine: on (" + chats.size() + " model(s)); " + c.endpointProblem());
        else notes.add("chat engine: on (" + chats.size() + " model(s); on-device endpoint 127.0.0.1:" + cfg.chatEndpointPort + ")");
        return c;
    }

    /** One chat answer may take this long (as the Linux node's requestTimeoutSec default). */
    static final int CHAT_TIMEOUT_SECONDS = 600;
}
