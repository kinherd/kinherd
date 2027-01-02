// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import android.graphics.Bitmap;

import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.metrics.PrometheusFormat;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.peer.NodeRegistrar;
import dev.kinherd.app.peer.Peer;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.peer.PeerTransport;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.Timings;
import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.sched.SchedulerException;
import dev.kinherd.app.security.CallbackToken;
import dev.kinherd.app.security.ClientToken;
import dev.kinherd.app.security.NetworkPolicy;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.EOFException;
import java.io.IOException;
import java.io.InputStream;
import java.net.SocketTimeoutException;
import java.util.Collections;
import java.util.List;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.function.Supplier;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * The gateway's HTTP API v1, independent of the HTTP server so it can be unit-tested. Every request must come from a
 * private LAN address; everything except {@code GET /livez} needs a bearer token, and model endpoints also need the
 * token's scope to include the model. Each request is counted in {@link Metrics} and written to the audit sink.
 *
 * <pre>
 *   GET  /livez                    {"ok":true}  (no token)
 *   GET  /health                   gateway summary
 *   GET  /metrics                  Prometheus text
 *   GET  /v1/models                installed models (those the token may use) + rejected packages
 *   GET  /v1/models/{id}           one model
 *   POST /v1/models/{id}/run       body = image bytes → model output
 *   POST /v1/embed                 alias: run the default embedding model (adds legacy "embedding"/"dim" fields)
 *   GET  /v1/nodes                 model nodes (configured + registered: health, models) + discovered, untrusted ones
 *   POST /v1/nodes/refresh         poll every configured node now, then as GET /v1/nodes
 *   POST /v1/nodes/register        a node's heartbeat (node tokens only)
 *   GET  /v1/peers, POST /v1/peers/refresh   legacy aliases of the two above
 * </pre>
 *
 * <p>Roles: on a <b>hub</b> (default) everything above is served to clients, and node tokens may only register. On a
 * <b>node</b> only the hub's token (a {@code "hub": true} token, or the hub's {@link CallbackToken}) is accepted, and
 * only {@code /livez}, {@code /health}, {@code /metrics} and the {@code /v1/models} endpoints exist; there is no
 * routing or {@code /v1/embed} (clients talk to the hub). Same-device IPC still serves the node's own models, and a
 * WebSocket-linked node takes its hub's jobs through {@link #hubRun}.
 *
 * <p>Peer routing: a model not installed here but offered by a configured peer is forwarded to it over pinned HTTPS
 * with this gateway's token for that peer and {@code X-Gateway-Hop: 1}. A request that already carries a hop is
 * never forwarded again, and one with more than 1 hop is refused (508), so gateways that list each other cannot loop.
 *
 * Same-device apps reach the same models through {@link #localModels} and {@link #localRun} (Binder IPC).
 */
public final class GatewayApi {
    private static final Pattern MODEL_PATH = Pattern.compile("/v1/models/([a-z0-9][a-z0-9._-]{0,63})(/run)?/?");
    private static final Pattern MODEL_ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,63}");

    /** Static settings the API needs from gateway.conf and the build. */
    public static final class Settings {
        public final String name, appVersion, defaultEmbeddingModel;
        public final int maxBodyBytes, maxImageSide, timeoutSeconds;
        /** Rate limit for each same-device (IPC) caller package. */
        public final int localRatePerMinute;
        public final Role role;

        public Settings(String name, String appVersion, String defaultEmbeddingModel, int maxBodyBytes, int maxImageSide, int timeoutSeconds) {
            this(name, appVersion, defaultEmbeddingModel, maxBodyBytes, maxImageSide, timeoutSeconds, 120);
        }

        public Settings(String name, String appVersion, String defaultEmbeddingModel, int maxBodyBytes, int maxImageSide, int timeoutSeconds,
                        int localRatePerMinute) {
            this(name, appVersion, defaultEmbeddingModel, maxBodyBytes, maxImageSide, timeoutSeconds, localRatePerMinute, Role.HUB);
        }

        public Settings(String name, String appVersion, String defaultEmbeddingModel, int maxBodyBytes, int maxImageSide, int timeoutSeconds,
                        int localRatePerMinute, Role role) {
            this.role = role == null ? Role.HUB : role;
            this.name = name; this.appVersion = appVersion; this.defaultEmbeddingModel = defaultEmbeddingModel;
            this.maxBodyBytes = maxBodyBytes; this.maxImageSide = maxImageSide; this.timeoutSeconds = timeoutSeconds;
            this.localRatePerMinute = localRatePerMinute;
        }
    }

    /** Largest width or height accepted from a same-device caller's raw pixels. */
    public static final int MAX_LOCAL_SIDE = 4096;

    /** Produces the caller's image for a same-device run (only invoked after the request passed validation). */
    public interface PixelSource {
        Bitmap bitmap() throws IOException;
    }

    private interface Handler {
        ApiResponse handle(Ctx c) throws Exception;
    }

    private final Settings cfg;
    private final TokenStore tokens;
    private final RateLimiter limiter;
    private final ModelScheduler sched;
    private final ImageDecoder decoder;
    private final Metrics metrics;
    private final AuditLog.Sink audit;
    private final Clock clock;
    private final Map<String, String> rejected;
    private final Peering peering;

    /** Peer routing: where other gateways' models are, how to reach them, and discovered (unconfigured) gateways. */
    public static final class Peering {
        public static final Peering NONE = new Peering(null, null, null, null);
        final PeerDirectory directory;
        final PeerTransport transport;
        final ImageEncoder encoder;
        final Supplier<JSONArray> discovered;

        /**
         * @param encoder    JPEG encoder for forwarding same-device (raw pixel) requests; null = IPC requests are not forwarded
         * @param discovered gateways seen via mDNS but not configured as peers (for GET /v1/peers); null = none
         */
        public Peering(PeerDirectory directory, PeerTransport transport, ImageEncoder encoder, Supplier<JSONArray> discovered) {
            this.directory = directory; this.transport = transport; this.encoder = encoder; this.discovered = discovered;
        }

        boolean enabled() { return directory != null && transport != null; }
    }

    private volatile CallbackToken hubCallback;
    private volatile Supplier<String> servedName;

    /**
     * Node mode: the name run results report as {@code servedBy} (the name the hub registered this node under, from its
     * welcome), so direct and relayed answers name the node the same way; null or an empty value = gateway.conf's name.
     */
    public void servedName(Supplier<String> name) { servedName = name; }

    private volatile dev.kinherd.app.sealing.NodeSealing sealing;

    /** End-to-end sealing keys for sealed direct calls (docs/E2E.md); null = sealed calls refused. */
    public void sealing(dev.kinherd.app.sealing.NodeSealing s) { sealing = s; }

    /** The device key's short fingerprint for the status screen, or null when sealing is off. */
    public String sealingFingerprint() { dev.kinherd.app.sealing.NodeSealing s = sealing; return s == null ? null : s.shortFingerprint(); }

    private String servedBy() {
        Supplier<String> s = servedName;
        String n = s == null ? null : s.get();
        return n == null || n.isEmpty() ? cfg.name : n;
    }

    /**
     * Signed revocation lists (docs/REVOCATION.md): why a run of {@code model} must be refused now ({@code otherOwner}:
     * the job is for another owner, subject to the max-age rule), or null.
     */
    public interface RevocationGate { String refuse(String model, String version, Boolean otherOwner); }

    private volatile RevocationGate revocations;
    private volatile dev.kinherd.app.security.HubLease lease;

    public void revocations(RevocationGate g) { revocations = g; }

    /** Node mode with a hub: local bearer tokens work only while {@code l} holds (docs/REVOCATION.md, *Local access*). */
    public void lease(dev.kinherd.app.security.HubLease l) { lease = l; }

    private ApiResponse revocationRefusal(String id, Boolean otherOwner) {
        RevocationGate g = revocations;
        if (g == null || id == null) return null;
        dev.kinherd.app.chat.ChatModels ch = chat;
        String version = sched.has(id) ? sched.pkg(id).manifest.version : ch != null && ch.has(id) ? ch.version(id) : null;
        if (version == null) return null;
        String why = g.refuse(id, version, otherOwner);
        return why == null ? null : ApiError.UNAVAILABLE.response(why).header("Retry-After", "60");
    }

    /** Node mode: also accept the hub's per-start callback token (sent to the hub by {@link NodeRegistrar}). */
    public void acceptHubToken(CallbackToken t) { hubCallback = t; }

    private boolean node() { return cfg.role == Role.NODE; }

    private static final int MAX_REGISTER_BYTES = 64 * 1024;

    public GatewayApi(Settings cfg, TokenStore tokens, RateLimiter limiter, ModelScheduler sched, ImageDecoder decoder,
                      Metrics metrics, AuditLog.Sink audit, Clock clock, Map<String, String> rejectedPackages) {
        this(cfg, tokens, limiter, sched, decoder, metrics, audit, clock, rejectedPackages, Peering.NONE);
    }

    public GatewayApi(Settings cfg, TokenStore tokens, RateLimiter limiter, ModelScheduler sched, ImageDecoder decoder,
                      Metrics metrics, AuditLog.Sink audit, Clock clock, Map<String, String> rejectedPackages, Peering peering) {
        this.cfg = cfg; this.tokens = tokens; this.limiter = limiter; this.sched = sched; this.decoder = decoder;
        this.metrics = metrics; this.audit = audit; this.clock = clock;
        this.rejected = rejectedPackages == null ? Collections.emptyMap() : rejectedPackages;
        this.peering = peering == null ? Peering.NONE : peering;
    }

    /** Mutable per-request facts for metrics and audit. */
    private static final class Ctx {
        ClientToken client;
        String limiterKey;
        String model;
        /** Peer the request was forwarded to, or null. */
        String peer;
        /** X-Gateway-Hop of the incoming request (0 = straight from a client). */
        int hop;
        long bytes;
        byte[] body;
        boolean inference;
        /** How the request reached this gateway ({@link RecentJobs#IPC}, …), null when unknown. */
        String path;
        /** Whether the job is for another owner: false for own callers; from the hub's header in node mode (null = it did not say). */
        Boolean otherOwner = Boolean.FALSE;
    }

    public ApiResponse handle(ApiRequest req) {
        Ctx c = new Ctx();
        c.path = RecentJobs.HUB_LAN; // the HTTPS listener serves private LAN addresses only (route)
        return measured(c, req.remoteIp, req.method, req.path, x -> route(req, x));
    }

    private final RecentJobs recent = new RecentJobs(RECENT_JOBS);

    /** How many recent jobs {@link #recentJobs()} keeps. */
    public static final int RECENT_JOBS = 20;

    /** The last {@link #RECENT_JOBS} model runs, newest first, with how each reached this gateway. */
    public List<RecentJobs.Job> recentJobs() { return recent.list(); }

    /**
     * Same-device {@code GET /v1/models} for the app {@code callerPackage} (already authorised by the signature
     * permission; identified from the Binder calling uid). Same JSON as over HTTP.
     */
    public ApiResponse localModels(String callerPackage) {
        Ctx c = localCtx(callerPackage);
        return measured(c, LOCAL_IP, "IPC", "/v1/models", x -> limited(x, () -> models(x.client, true)));
    }

    /**
     * Same-device {@code POST /v1/models/{id}/run} with raw pixels: {@code width × height} ARGB_8888 pixels in
     * {@code bytesAvailable} bytes of shared memory. The bitmap from {@code src} takes exactly the path of a decoded
     * HTTP image (scheduler → runner preprocessing), so the same Bitmap gives bit-identical results either way.
     */
    public ApiResponse localRun(String callerPackage, String id, int width, int height, long bytesAvailable, PixelSource src) {
        Ctx c = localCtx(callerPackage);
        c.path = RecentJobs.IPC;
        String endpoint = "/v1/models/" + (id != null && MODEL_ID.matcher(id).matches() ? id : "?") + "/run";
        return measured(c, LOCAL_IP, "IPC", endpoint, x -> limited(x, () -> runLocal(x, id, width, height, bytesAvailable, src)));
    }

    /** Address recorded in the audit log for jobs that arrive over the node's WebSocket hub link. */
    public static final String HUB_LINK_IP = "hub-link";

    /**
     * Node mode over WebSocket: one {@code run} job from the hub ({@code hubName} is audited as the client). The body is
     * the image bytes the hub received; it takes the same path as {@code POST /v1/models/{id}/run} (body size limit,
     * decode, scheduler queue and timeout, metrics, audit) and answers the same JSON or error object. Only installed
     * models: a node never forwards.
     */
    public ApiResponse hubRun(String hubName, String id, String contentType, byte[] body) {
        return hubRun(hubName, id, contentType, body, null);
    }

    /**
     * {@link #hubRun(String, String, String, byte[])} with the path the hub reported for the job ({@code hub-lan} /
     * {@code hub-public}, the run frame's {@code "path"}), or null when unknown; shown in {@link #recentJobs()}.
     */
    public ApiResponse hubRun(String hubName, String id, String contentType, byte[] body, String path) {
        return hubRun(hubName, id, contentType, body, path, false);
    }

    /** {@link #hubRun(String, String, String, byte[], String)} for a job of another owner when {@code otherOwner}. */
    public ApiResponse hubRun(String hubName, String id, String contentType, byte[] body, String path, Boolean otherOwner) {
        return hubRun(hubName, id, contentType, body, path, otherOwner, null);
    }

    /**
     * {@link #hubRun(String, String, String, byte[], String, Boolean)} with a chat job's live channel (chunk sink and
     * the hub's cancel), or null; other models ignore it.
     */
    public ApiResponse hubRun(String hubName, String id, String contentType, byte[] body, String path, Boolean otherOwner,
                              dev.kinherd.app.chat.ChatModels.Job job) {
        Ctx c = new Ctx();
        c.path = RecentJobs.known(path);
        c.client = new ClientToken(hubName == null || hubName.isEmpty() ? "hub" : hubName, Collections.singleton(ClientToken.ALL_MODELS),
                100_000, true, false);
        c.limiterKey = "hub:" + c.client.client;
        String endpoint = "/v1/models/" + (id != null && MODEL_ID.matcher(id).matches() ? id : "?") + "/run";
        return measured(c, HUB_LINK_IP, "WS", endpoint, x -> limited(x, () -> {
            dev.kinherd.app.chat.ChatModels ch = chat;
            if (id != null && ch != null && ch.has(id)) return chatRun(x, ch, id, contentType, body, otherOwner, job);
            if (id == null || !MODEL_ID.matcher(id).matches() || !sched.has(id))
                return ApiError.MODEL_NOT_FOUND.response("no model \"" + (id == null ? "" : truncate(id, 64)) + "\" on this node");
            x.model = id;
            ApiResponse refused = revocationRefusal(id, otherOwner);
            if (refused != null) return refused;
            if (body == null || body.length == 0) return ApiError.LENGTH_REQUIRED.response("the job has no image bytes");
            if (body.length > cfg.maxBodyBytes) return ApiError.PAYLOAD_TOO_LARGE.response("image larger than " + cfg.maxBodyBytes / (1024 * 1024) + " MB");
            x.bytes = body.length;
            x.body = body;
            return decodeAndInfer(x, id, false);
        }));
    }

    private volatile dev.kinherd.app.chat.ChatModels chat;

    /** The node's chat models (phone build with {@code "chatEngine": true}), or null. */
    public void chat(dev.kinherd.app.chat.ChatModels c) { chat = c; }

    /** A chat job. Another owner's runs only sealed and on a signed package, which the hub heard of too (docs/LLM.md, Android). */
    private ApiResponse chatRun(Ctx x, dev.kinherd.app.chat.ChatModels ch, String id, String contentType, byte[] body, Boolean otherOwner,
                                dev.kinherd.app.chat.ChatModels.Job job) {
        x.model = id;
        ApiResponse refused = revocationRefusal(id, otherOwner); // a revoked chat package never runs (docs/REVOCATION.md)
        if (refused != null) return refused;
        boolean other = !Boolean.FALSE.equals(otherOwner);
        if (other && ch.manifestSha256(id) == null)
            return ApiError.FORBIDDEN.response("this node cannot show a signed package for this chat model, so it serves its owner only");
        if (other && (job == null || !job.sealed())) return ApiError.FORBIDDEN.response("this chat model serves other owners only when the request is sealed");
        if (body == null || body.length == 0) return ApiError.LENGTH_REQUIRED.response("the job has no body");
        if (body.length > cfg.maxBodyBytes) return ApiError.PAYLOAD_TOO_LARGE.response("body larger than " + cfg.maxBodyBytes / (1024 * 1024) + " MB");
        if (contentType == null || !contentType.toLowerCase(java.util.Locale.ROOT).startsWith("application/json"))
            return ApiError.UNSUPPORTED_MEDIA_TYPE.response("a chat job is application/json");
        x.bytes = body.length;
        x.inference = true;
        dev.kinherd.app.chat.ChatModels.Result r = other ? ch.runOther(id, body, job) : job == null ? ch.run(id, body) : ch.run(id, body, job);
        ApiResponse out = ApiResponse.json(r.status, r.json).usage(r.usage);
        if (r.retryAfter > 0) out.header("Retry-After", String.valueOf(r.retryAfter));
        return out;
    }

    private static final Pattern DIRECT_RUN = Pattern.compile("/v1/models/([a-z0-9][a-z0-9._-]{0,63})/run");

    /**
     * The node's <b>direct listener</b> (docs/DIRECT.md): a LAN client sends a run straight to this node with a ticket
     * the hub issued ({@code Authorization: Ticket <ticket>}). Only {@code GET /livez} and
     * {@code POST /v1/models/{id}/run} exist; every other path or method is 404, and API tokens are never accepted
     * (a bearer token is 401 {@code invalid_ticket} like any other bad credential). The run itself takes the same path
     * as a hub job (body limit, decode, scheduler queue, timeout, metrics), audited with client
     * {@code direct:<ticket sub>} and method {@code DIRECT}. Each ticketed run, failed or not, is recorded in
     * {@code usage} for the hub.
     */
    public ApiResponse handleDirect(ApiRequest req, dev.kinherd.app.direct.TicketVerifier tickets, dev.kinherd.app.direct.DirectUsage usage) {
        Ctx c = new Ctx();
        dev.kinherd.app.direct.TicketVerifier.Ticket[] used = new dev.kinherd.app.direct.TicketVerifier.Ticket[1];
        String[] sha = new String[1], receiptUsed = new String[1];
        long t0 = clock.nowMs();
        String path = req.path == null ? "/" : req.path;
        c.path = RecentJobs.DIRECT_LAN; // the direct listener serves private LAN addresses only
        ApiResponse r = measured(c, req.remoteIp, "DIRECT", path, x -> {
            if (!NetworkPolicy.isPrivateAddress(req.remoteIp)) return ApiError.FORBIDDEN.response("only private LAN addresses may connect");
            if ("/livez".equals(path) && "GET".equals(req.method)) return ok(new JSONObject().put("ok", true));
            Matcher m = DIRECT_RUN.matcher(path);
            if (!m.matches() || !"POST".equals(req.method)) return ApiError.NOT_FOUND.response("not found");
            String id = m.group(1);
            String auth = req.header("authorization");
            // No WWW-Authenticate on 401: JDK HttpURLConnection treats it as an auth challenge and, in streaming
            // mode, drops the answer (HttpRetryException), so the client could not see why it was refused.
            String tok = auth != null && auth.regionMatches(true, 0, "Ticket ", 0, 7) ? auth.substring(7).trim() : null;
            if (tok == null) return ApiError.INVALID_TICKET.response("Authorization: Ticket <ticket> required");
            dev.kinherd.app.direct.TicketVerifier.Ticket t;
            try {
                t = tickets.check(tok, id, sched.has(id) ? sched.pkg(id).manifest.version : null);
            } catch (dev.kinherd.app.direct.TicketVerifier.Rejected e) {
                return ticketRefusal(e);
            }
            x.client = new ClientToken("direct:" + truncate(t.sub, 64), Collections.singleton(ClientToken.ALL_MODELS), cfg.localRatePerMinute);
            x.limiterKey = "direct:" + t.sub;
            return limited(x, () -> {
                if (!sched.has(id)) return ApiError.MODEL_NOT_FOUND.response("no model \"" + id + "\" on this node");
                x.model = id;
                ApiResponse refused = revocationRefusal(id, t.otherOwner); // a revoked model, or a stale list for another owner
                if (refused != null) return refused;
                String receipt = req.header("x-use-receipt");
                try {
                    if (t.rpk != null) {
                        // Priced ticket: the buyer's receipt for exactly the next use, over the body we received,
                        // before anything is consumed or run.
                        dev.kinherd.app.direct.Receipts.Receipt rc = dev.kinherd.app.direct.Receipts.parse(receipt);
                        ApiResponse err = readBody(req, x);
                        if (err != null) return err;
                        sha[0] = dev.kinherd.app.direct.Receipts.sha256Hex(x.body);
                        dev.kinherd.app.direct.Receipts.verify(t.rpk, t.jti, rc, sha[0]);
                        used[0] = tickets.consume(t, rc.seq);
                        receiptUsed[0] = receipt;
                    } else {
                        used[0] = tickets.consume(t, 0);
                        receiptUsed[0] = receipt;
                        ApiResponse err = readBody(req, x);
                        if (err != null) return err;
                        sha[0] = dev.kinherd.app.direct.Receipts.sha256Hex(x.body);
                    }
                } catch (dev.kinherd.app.direct.TicketVerifier.Rejected e) {
                    return ticketRefusal(e);
                }
                if (dev.kinherd.app.sealing.Sealing.isContentType(req.header("content-type"))) return sealedDirect(x, id, t.jti);
                return decodeAndInfer(x, id, false);
            });
        });
        dev.kinherd.app.direct.TicketVerifier.Ticket t = used[0];
        if (t != null && usage != null)
            usage.record(t.jti, t.seq, t.sub, t.model, r.status, clock.nowMs() - t0, c.bytes, req.remoteIp, receiptUsed[0], sha[0]);
        return r;
    }

    /**
     * A sealed direct call (docs/E2E.md §6): the receipt and usage above cover the envelope as received; here it is
     * opened (bound to this node's name, the model and the ticket's jti), the inner body runs like any direct call,
     * and the answer is sealed to the client's response key.
     */
    private ApiResponse sealedDirect(Ctx x, String id, String jti) {
        dev.kinherd.app.sealing.NodeSealing s = sealing;
        if (s == null) return ApiResponse.json(409, dev.kinherd.app.sealing.NodeSealing.error("job_key_unknown", "this node takes no sealed calls"));
        Supplier<String> sn = servedName;
        String node = sn == null ? null : sn.get();
        byte[] env = x.body;
        dev.kinherd.app.sealing.NodeSealing.Result r = s.serve(node, id, jti, env, (ct, body) -> {
            x.body = body;
            ApiResponse a;
            try { a = decodeAndInfer(x, id, false); }
            catch (Exception e) { a = ApiError.INTERNAL.response("job failed on the node"); }
            String ra = a.headers().get("Retry-After");
            int retry = 0;
            try { if (ra != null) retry = Integer.parseInt(ra.trim()); } catch (NumberFormatException ignored) { }
            return new dev.kinherd.app.sealing.NodeSealing.Result(a.status, a.body, retry);
        });
        ApiResponse out = ApiResponse.json(r.status, r.json);
        if (r.retryAfter > 0) out.header("Retry-After", Integer.toString(r.retryAfter));
        return out;
    }

    private static ApiResponse ticketRefusal(dev.kinherd.app.direct.TicketVerifier.Rejected e) {
        if (e.capacity) return ApiError.TOO_MANY_OUTSTANDING_TICKETS.response(e.getMessage()).header("Retry-After", "5");
        return (e.receipt ? ApiError.INVALID_RECEIPT : ApiError.INVALID_TICKET).response(e.getMessage());
    }

    /** Address recorded in the audit log for same-device callers. */
    public static final String LOCAL_IP = "local";

    private static ApiResponse nodeOnly() {
        return ApiError.FORBIDDEN.response("this gateway is a model node: it serves its hub only; clients talk to the hub");
    }

    private Ctx localCtx(String pkg) {
        Ctx c = new Ctx();
        c.client = new ClientToken(pkg == null || pkg.isEmpty() ? "unknown-app" : pkg, Collections.singleton(ClientToken.ALL_MODELS),
                cfg.localRatePerMinute);
        c.limiterKey = "ipc:" + c.client.client;
        return c;
    }

    private interface Call {
        ApiResponse call() throws Exception;
    }

    private ApiResponse limited(Ctx c, Call call) throws Exception {
        if (!limiter.tryAcquire(c.limiterKey, c.client.ratePerMinute))
            return ApiError.RATE_LIMITED.response("rate limit of " + c.client.ratePerMinute + " requests/min exceeded")
                    .header("Retry-After", String.valueOf(limiter.retryAfterSeconds(c.limiterKey, c.client.ratePerMinute)));
        return call.call();
    }

    /** Runs {@code h}, then records metrics and the audit entry for the request. */
    private ApiResponse measured(Ctx c, String ip, String method, String path, Handler h) {
        long t0 = clock.nowMs();
        ApiResponse r;
        try {
            r = h.handle(c);
        } catch (Throwable t) {
            r = ApiError.INTERNAL.response(t.getClass().getSimpleName());
        }
        long ms = clock.nowMs() - t0;
        metrics.request(c.model, r.status);
        if (c.inference && r.status == 200) metrics.duration(c.model, ms / 1000.0);
        if (c.inference) recent.add(new RecentJobs.Job(clock.nowMs(), c.model, r.status, ms, c.peer == null ? c.path : null));
        audit.record(new AuditLog.Entry(c.client == null ? null : c.client.client, ip, method,
                truncate(path, 120), c.model, r.status, ms, c.bytes, c.peer));
        return r;
    }

    /** Null when {@code width × height} ARGB_8888 pixels fit the limits and {@code bytesAvailable}, else the problem. */
    public static String validatePixels(int width, int height, long bytesAvailable) {
        if (width < 1 || height < 1) return "width and height must be positive (got " + width + "x" + height + ")";
        if (width > MAX_LOCAL_SIDE || height > MAX_LOCAL_SIDE)
            return "image " + width + "x" + height + " exceeds " + MAX_LOCAL_SIDE + "x" + MAX_LOCAL_SIDE;
        long need = (long) width * height * 4;
        if (bytesAvailable < need) return "shared memory holds " + bytesAvailable + " bytes, " + width + "x" + height + " ARGB_8888 needs " + need;
        return null;
    }

    private ApiResponse runLocal(Ctx c, String id, int width, int height, long bytesAvailable, PixelSource src) throws Exception {
        ApiResponse missing = ApiError.MODEL_NOT_FOUND.response("no model \"" + (id == null ? "" : truncate(id, 64)) + "\" available to this app");
        if (id == null || !MODEL_ID.matcher(id).matches() || !c.client.allows(id)) return missing;
        Peer peer = null;
        if (!sched.has(id)) {
            peer = peering.encoder == null ? null : peerFor(id, c);
            if (peer == null) return missing;
        }
        c.model = id;
        String bad = validatePixels(width, height, bytesAvailable);
        if (bad != null) return ApiError.BAD_REQUEST.response(bad);
        c.bytes = (long) width * height * 4;
        Timings t = new Timings();
        long t0 = Timings.now();
        ApiResponse refused = peer == null ? revocationRefusal(id, false) : null;
        if (refused != null) return refused;
        Bitmap bmp;
        try { bmp = src.bitmap(); }
        catch (IOException e) { return ApiError.BAD_REQUEST.response("pixels could not be read: " + e.getMessage()); }
        if (peer != null) return forward(c, peer, id, "image/jpeg", peering.encoder.jpeg(bmp));
        t.since(Timings.DECODE, t0);
        return infer(c, id, bmp, false, t, t0);
    }

    private ApiResponse route(ApiRequest req, Ctx c) throws Exception {
        if (!NetworkPolicy.isPrivateAddress(req.remoteIp)) return ApiError.FORBIDDEN.response("only private LAN addresses may connect");
        String path = req.path == null ? "/" : req.path;
        boolean get = "GET".equals(req.method), post = "POST".equals(req.method);
        if ("/livez".equals(path)) return get ? ok(new JSONObject().put("ok", true)) : notAllowed("GET");

        String auth = req.header("authorization");
        c.client = tokens.authenticate(auth);
        CallbackToken cb = hubCallback;
        if (c.client == null && cb != null && node()) c.client = cb.authenticate(auth);
        if (c.client == null) return ApiError.UNAUTHORIZED.response("missing or invalid bearer token").header("WWW-Authenticate", "Bearer");
        if (c.client.expiresAtMs > 0 && clock.nowMs() >= c.client.expiresAtMs) // gateway.conf "expiresAt"
            return ApiError.UNAUTHORIZED.response("this token expired").header("WWW-Authenticate", "Bearer");
        dev.kinherd.app.security.HubLease l = lease;
        String noLease = l != null && node() ? l.refused(clock.nowMs()) : null;
        if (noLease != null) return ApiError.UNAUTHORIZED.response(noLease).header("WWW-Authenticate", "Bearer");
        c.limiterKey = c.client.client;
        if (node() && c.client.hub) { // the hub calls this node over HTTPS (registration mode): it says whose job it is
            String oo = req.header("x-kinherd-other-owner");
            c.otherOwner = "0".equals(oo) ? Boolean.FALSE : "1".equals(oo) ? Boolean.TRUE : null;
        }
        return limited(c, () -> routeAuthenticated(req, c, path, get, post));
    }

    private ApiResponse routeAuthenticated(ApiRequest req, Ctx c, String path, boolean get, boolean post) throws Exception {
        c.hop = hop(req.header("x-gateway-hop"));
        if (c.hop < 0) return ApiError.BAD_REQUEST.response(PeerDirectory.HOP_HEADER + " must be a small non-negative integer");
        if (c.hop > 1) return ApiError.LOOP_DETECTED.response("request already forwarded " + c.hop + " times; at most 1 hop is allowed");
        if (node()) {
            if (!c.client.hub) return nodeOnly();
            if (path.startsWith("/v1/peers") || path.startsWith("/v1/nodes") || path.startsWith("/v1/embed"))
                return ApiError.NOT_FOUND.response("unknown endpoint " + truncate(path, 80) + " (not served by a model node)");
        } else if (c.client.node != "/v1/nodes/register".equals(path)) {
            return ApiError.FORBIDDEN.response(c.client.node ? "node tokens may only register their node (POST " + NodeRegistrar.PATH + ")"
                    : "only node tokens (\"node\": true) may register nodes");
        }
        switch (path) {
            case "/health": return get ? health() : notAllowed("GET");
            case "/metrics": return get ? new ApiResponse(200, PrometheusFormat.CONTENT_TYPE,
                    PrometheusFormat.render(metrics.snapshot(), sched.snapshot(), sched.usedMB(), sched.budgetMB())) : notAllowed("GET");
            case "/v1/models": case "/v1/models/": return get ? models(c.client, c.hop == 0) : notAllowed("GET");
            case "/v1/nodes": case "/v1/nodes/": return get ? ok(nodesJson("nodes")) : notAllowed("GET");
            case "/v1/peers": case "/v1/peers/": return get ? ok(nodesJson("peers")) : notAllowed("GET");
            case "/v1/nodes/refresh": case "/v1/peers/refresh": {
                if (!post) return notAllowed("POST");
                if (peering.enabled()) peering.directory.pollAll();
                return ok(nodesJson(path.startsWith("/v1/nodes") ? "nodes" : "peers"));
            }
            case NodeRegistrar.PATH: return post ? registerNode(req, c) : notAllowed("POST");
            case "/v1/embed": {
                if (!post) return notAllowed("POST");
                String id = defaultEmbeddingModel();
                if (id == null) return ApiError.UNAVAILABLE.response("no embedding model installed");
                return run(req, c, id, true);
            }
            default: break;
        }
        Matcher m = MODEL_PATH.matcher(path);
        if (!m.matches()) return ApiError.NOT_FOUND.response("unknown endpoint " + truncate(path, 80));
        String id = m.group(1);
        boolean isRun = m.group(2) != null;
        // Out-of-scope models look the same as missing ones, so tokens cannot probe what is installed.
        ApiResponse missing = ApiError.MODEL_NOT_FOUND.response("no model \"" + id + "\" available to this token");
        if (!c.client.allows(id)) return missing;
        if (!sched.has(id)) {
            Peer peer = peerFor(id, c);
            if (peer == null) return missing;
            c.model = id;
            if (!isRun) {
                if (!get) return notAllowed("GET");
                JSONObject pm = peering.directory.model(peer, id);
                return pm == null ? missing : ok(remoteJson(pm, peer));
            }
            if (!post) return notAllowed("POST");
            ApiResponse err = readBody(req, c);
            if (err != null) return err;
            String ct = req.header("content-type");
            return forward(c, peer, id, ct == null || ct.isEmpty() ? "application/octet-stream" : ct, c.body);
        }
        c.model = id;
        if (isRun) return post ? run(req, c, id, false) : notAllowed("POST");
        return get ? ok(modelJson(sched.status(id))) : notAllowed("GET");
    }

    /** Default embedding model: the configured one, else the first installed embedding model. */
    String defaultEmbeddingModel() {
        if (cfg.defaultEmbeddingModel != null) return sched.has(cfg.defaultEmbeddingModel) ? cfg.defaultEmbeddingModel : null;
        for (String id : sched.ids())
            if (sched.pkg(id).manifest.task == ModelManifest.Task.IMAGE_EMBEDDING) return id;
        return null;
    }

    private ApiResponse run(ApiRequest req, Ctx c, String id, boolean legacy) throws Exception {
        c.model = id;
        if (!c.client.allows(id)) return ApiError.MODEL_NOT_FOUND.response("no model \"" + id + "\" available to this token");
        ApiResponse err = readBody(req, c);
        if (err != null) return err;
        return decodeAndInfer(c, id, legacy);
    }

    /** Decodes {@code c.body} (an image) and runs it. */
    private ApiResponse decodeAndInfer(Ctx c, String id, boolean legacy) throws Exception {
        ApiResponse refused = revocationRefusal(id, c.otherOwner); // every HTTP path: a revoked model never runs
        if (refused != null) return refused;
        Timings t = new Timings();
        long t0 = Timings.now();
        Bitmap bmp;
        try { bmp = decoder.decode(c.body, cfg.maxImageSide); }
        catch (IOException e) { return ApiError.UNSUPPORTED_MEDIA_TYPE.response(e.getMessage()); }
        t.since(Timings.DECODE, t0);
        return infer(c, id, bmp, legacy, t, t0);
    }

    /** Reads the image body into {@code c.body}; returns an error response, or null on success. */
    private ApiResponse readBody(ApiRequest req, Ctx c) throws IOException {
        String cl = req.header("content-length");
        long len;
        try { len = cl == null ? -1 : Long.parseLong(cl.trim()); } catch (NumberFormatException e) { len = -1; }
        if (len <= 0) return ApiError.LENGTH_REQUIRED.response("Content-Length with the image size is required");
        if (len > cfg.maxBodyBytes) return ApiError.PAYLOAD_TOO_LARGE.response("image larger than " + cfg.maxBodyBytes / (1024 * 1024) + " MB");
        byte[] body;
        try { body = readFully(req.body, (int) len); }
        catch (EOFException e) { return ApiError.BAD_REQUEST.response("body shorter than Content-Length"); }
        c.bytes = body.length;
        c.body = body;
        return null;
    }

    // ---- peer routing ----

    /** Peer to forward {@code id} to, or null: never for a request that is already a hop, polls on demand when unknown. */
    private Peer peerFor(String id, Ctx c) {
        if (!peering.enabled() || c.hop > 0) return null;
        Peer p = peering.directory.find(id);
        if (p == null && peering.directory.refreshIfDue()) p = peering.directory.find(id);
        return p;
    }

    /**
     * Forwards one run to {@code peer} with this gateway's token for that peer and {@code X-Gateway-Hop: hop+1}.
     * The peer's JSON comes back with {@code servedBy} = the peer's configured name and {@code via} = this gateway.
     */
    private ApiResponse forward(Ctx c, Peer peer, String id, String contentType, byte[] body) {
        c.peer = peer.name;
        long t0 = clock.nowMs();
        ApiResponse r;
        Map<String, String> h = new LinkedHashMap<>();
        h.put(PeerDirectory.HOP_HEADER, String.valueOf(c.hop + 1));
        h.put("Content-Type", contentType);
        h.put("Accept", "application/json");
        try {
            PeerTransport.Response pr = peering.transport.send(peer, "POST", "/v1/models/" + id + "/run", h, body,
                    cfg.timeoutSeconds * 1000 + 5_000);
            r = peerAnswer(peer, id, pr);
        } catch (SocketTimeoutException e) {
            peering.directory.markFailed(peer, "timeout");
            r = ApiError.TIMEOUT.response("peer " + peer.name + " did not answer in time");
        } catch (IOException e) {
            peering.directory.markFailed(peer, e.getMessage());
            r = ApiError.PEER_UNAVAILABLE.response("peer " + peer.name + " unreachable: " + e.getMessage());
        }
        metrics.forwarded(peer.name, id, r.status, (clock.nowMs() - t0) / 1000.0);
        return r;
    }

    private ApiResponse peerAnswer(Peer peer, String id, PeerTransport.Response pr) {
        JSONObject o;
        try { o = new JSONObject(pr.body == null ? "" : pr.body); }
        catch (JSONException e) { return ApiError.PEER_UNAVAILABLE.response("peer " + peer.name + " answered " + pr.status + " without JSON"); }
        if (pr.status == 200) {
            try {
                return ok(o.put("servedBy", peer.name).put("via", cfg.name));
            } catch (JSONException e) { throw new IllegalStateException(e); }
        }
        JSONObject err = o.optJSONObject("error");
        String code = err == null ? "" : err.optString("code");
        if (pr.status == 401 || pr.status == 403)  // our credentials for the peer, not the client's: do not echo 401
            return ApiError.PEER_UNAVAILABLE.response("peer " + peer.name + " rejected this gateway (" + pr.status + " " + code + "); check its token");
        if ("model_not_found".equals(code)) peering.directory.forgetModel(peer, id);
        if (err == null) return ApiError.PEER_UNAVAILABLE.response("peer " + peer.name + " answered " + pr.status);
        ApiResponse r = ApiResponse.json(pr.status, o.toString());
        if (pr.retryAfter != null) r.header("Retry-After", pr.retryAfter);
        return r;
    }

    private static int hop(String v) {
        if (v == null || v.trim().isEmpty()) return 0;
        try {
            int n = Integer.parseInt(v.trim());
            return n < 0 || n > 64 ? -1 : n;
        } catch (NumberFormatException e) {
            return -1;
        }
    }

    private static JSONObject remoteJson(JSONObject peerModel, Peer peer) throws JSONException {
        JSONObject o = new JSONObject(peerModel.toString());
        o.put("location", "peer:" + peer.name);
        return o;
    }

    /** GET /v1/nodes (key "nodes") and its legacy alias GET /v1/peers (key "peers"). */
    private JSONObject nodesJson(String key) throws JSONException {
        JSONArray a = new JSONArray();
        if (peering.directory != null) {
            long now = clock.nowMs();
            for (PeerDirectory.State s : peering.directory.snapshot()) {
                JSONArray ids = new JSONArray();
                for (JSONObject m : s.models) ids.put(m.optString("id"));
                JSONObject o = new JSONObject().put("name", s.peer.name).put("url", s.peer.url).put("certSha256", s.peer.certSha256)
                        .put("source", s.registered ? "registered" : "config")
                        .put("reachable", peering.directory.reachable(s.peer)).put("models", ids)
                        .put("modelDetails", new JSONArray(s.models))
                        .put("lastPollSecondsAgo", s.lastPollMs == 0 ? JSONObject.NULL : (now - s.lastPollMs) / 1000)
                        .put("lastSeenSecondsAgo", s.lastOkMs == 0 ? JSONObject.NULL : (now - s.lastOkMs) / 1000)
                        .put("error", s.error == null ? JSONObject.NULL : s.error);
                if (s.info != null) for (String k : new String[]{"label", "version", "capacity"}) if (s.info.has(k)) o.put(k, s.info.get(k));
                a.put(o);
            }
        }
        JSONArray disc = peering.discovered == null ? null : peering.discovered.get();
        return new JSONObject().put(key, a).put("discovered", disc == null ? new JSONArray() : disc).put("servedBy", cfg.name);
    }

    private static final String[] MODEL_KEYS = {"id", "version", "name", "task", "state", "backend", "input", "output", "memoryMB"};

    /**
     * POST /v1/nodes/register (node tokens only). The node's name is its token's client name, so a node can only
     * (re)register itself; its URL must point at the address it registers from, and the hub then pins the reported
     * certificate and calls the node with the reported callback token.
     */
    private ApiResponse registerNode(ApiRequest req, Ctx c) throws Exception {
        if (peering.directory == null) return ApiError.UNAVAILABLE.response("node registration is not enabled on this gateway");
        String cl = req.header("content-length");
        long len;
        try { len = cl == null ? -1 : Long.parseLong(cl.trim()); } catch (NumberFormatException e) { len = -1; }
        if (len <= 0) return ApiError.LENGTH_REQUIRED.response("Content-Length is required");
        if (len > MAX_REGISTER_BYTES) return ApiError.PAYLOAD_TOO_LARGE.response("registration larger than " + MAX_REGISTER_BYTES / 1024 + " KB");
        byte[] body;
        try { body = readFully(req.body, (int) len); }
        catch (EOFException e) { return ApiError.BAD_REQUEST.response("body shorter than Content-Length"); }
        c.bytes = body.length;
        JSONObject o;
        try { o = new JSONObject(new String(body, java.nio.charset.StandardCharsets.UTF_8)); }
        catch (JSONException e) { return ApiError.BAD_REQUEST.response("registration must be a JSON object"); }
        String nodeName = c.client.client;
        if (nodeName.equals(cfg.name)) return ApiError.CONFLICT.response("node name \"" + nodeName + "\" is this hub's own name");
        Peer peer;
        try { peer = Peer.of(nodeName, o.optString("url", null), o.optString("callbackToken", null), o.optString("certSha256", null)); }
        catch (IllegalArgumentException e) { return ApiError.BAD_REQUEST.response(e.getMessage().replace("token:", "callbackToken:")); }
        if (!peer.host.equals(req.remoteIp))
            return ApiError.BAD_REQUEST.response("url: host must be the address the node registers from (" + req.remoteIp + ")");
        JSONArray in = o.optJSONArray("models");
        if (in == null) return ApiError.BAD_REQUEST.response("models: list required");
        if (in.length() > 64) return ApiError.BAD_REQUEST.response("models: at most 64");
        java.util.List<JSONObject> models = new java.util.ArrayList<>();
        for (int i = 0; i < in.length(); i++) {
            JSONObject m = in.optJSONObject(i);
            if (m == null || !MODEL_ID.matcher(m.optString("id")).matches()) return ApiError.BAD_REQUEST.response("models[" + i + "].id: invalid");
            JSONObject k = new JSONObject();
            for (String key : MODEL_KEYS) if (m.has(key)) k.put(key, m.get(key));
            models.add(k.put("location", "local"));
        }
        JSONObject info = new JSONObject().put("label", truncate(o.optString("name", nodeName), 64))
                .put("version", truncate(o.optString("version", "?"), 64));
        JSONObject cap = o.optJSONObject("capacity");
        if (cap != null) {
            JSONObject kept = new JSONObject();
            for (java.util.Iterator<String> it = cap.keys(); it.hasNext() && kept.length() < 16; ) {
                String k = it.next();
                if (k.length() <= 32 && cap.opt(k) instanceof Number) kept.put(k, cap.get(k));
            }
            info.put("capacity", kept);
        }
        c.peer = nodeName;
        String err = peering.directory.register(peer, models, info);
        if (err != null) return ApiError.CONFLICT.response(err);
        return ok(new JSONObject().put("ok", true).put("hub", cfg.name).put("node", nodeName)
                .put("ttlSeconds", PeerDirectory.NODE_TTL_MS / 1000).put("intervalSeconds", NodeRegistrar.INTERVAL_MS / 1000));
    }

    /** The one inference path shared by HTTP and same-device callers: scheduler → runner (its preprocessing) → JSON. */
    private ApiResponse infer(Ctx c, String id, Bitmap bmp, boolean legacy, Timings t, long t0) throws Exception {
        c.inference = true;
        Future<ModelScheduler.Outcome> f;
        try { f = sched.submit(id, bmp, t); }
        catch (SchedulerException e) { return schedulerError(e); }
        ModelScheduler.Outcome o;
        try {
            o = f.get(cfg.timeoutSeconds, TimeUnit.SECONDS);
        } catch (TimeoutException e) {
            f.cancel(false);
            return ApiError.TIMEOUT.response("inference took longer than " + cfg.timeoutSeconds + " s");
        } catch (ExecutionException e) {
            Throwable cause = e.getCause();
            if (cause instanceof SchedulerException) return schedulerError((SchedulerException) cause);
            return ApiError.INFERENCE_FAILED.response(cause == null ? "unknown" : cause.getClass().getSimpleName() + ": " + cause.getMessage());
        }
        t.since(Timings.TOTAL, t0);
        android.util.Log.d(LOG_TAG, "run " + id + " on " + o.backend + ": " + t); // adb logcat -s aigateway:D
        return ok(runJson(sched.pkg(id), o, legacy));
    }

    private static final String LOG_TAG = "aigateway";

    private static ApiResponse schedulerError(SchedulerException e) {
        switch (e.reason) {
            case UNKNOWN_MODEL: return ApiError.MODEL_NOT_FOUND.response(e.getMessage());
            case QUEUE_FULL: return ApiError.BUSY.response(e.getMessage()).header("Retry-After", "1");
            default: return ApiError.UNAVAILABLE.response(e.getMessage()).header("Retry-After", "5");
        }
    }

    JSONObject runJson(ModelPackage pkg, ModelScheduler.Outcome o, boolean legacy) throws JSONException {
        JSONObject out = new JSONObject();
        RunResult r = o.result;
        JSONArray emb = null;
        if (r.isEmbedding()) {
            emb = new JSONArray();
            for (float v : r.embedding()) emb.put((double) v);
            out.put("embedding", emb);
        } else {
            JSONArray labels = new JSONArray();
            for (RunResult.Label l : r.labels()) labels.put(new JSONObject().put("label", l.label).put("score", (double) l.score));
            out.put("labels", labels);
        }
        JSONObject res = new JSONObject()
                .put("model", new JSONObject().put("id", pkg.manifest.id).put("version", pkg.manifest.version))
                .put("output", out).put("ms", o.ms).put("backend", o.backend).put("servedBy", servedBy());
        if (o.timings != null) {
            JSONObject tj = new JSONObject();
            for (Map.Entry<String, Double> e : o.timings.ms().entrySet()) tj.put(e.getKey(), e.getValue().doubleValue());
            res.put("timings", tj);
        }
        if (legacy && emb != null) res.put("dim", emb.length()).put("embedding", emb);
        return res;
    }

    private ApiResponse health() throws JSONException {
        int loaded = 0, queue = 0;
        long served = 0;
        for (ModelStatus s : sched.snapshot()) {
            if (s.state == ModelStatus.State.LOADED) loaded++;
            queue += s.queueDepth;
            served += s.runs;
        }
        String def = defaultEmbeddingModel();
        ModelStatus ds = def == null ? null : sched.status(def);
        return ok(new JSONObject().put("ok", true).put("name", cfg.name).put("version", cfg.appVersion)
                .put("models", new JSONObject().put("installed", sched.ids().size()).put("loaded", loaded).put("rejected", rejected.size()))
                .put("queue", queue).put("served", served)
                .put("model", def == null ? JSONObject.NULL : def)                       // legacy MVP field
                .put("backend", ds == null || ds.backend == null ? JSONObject.NULL : ds.backend));
    }

    /** Installed models (in scope), plus peers' models when {@code includeRemote} (never for a polling peer: no re-export). */
    private ApiResponse models(ClientToken client, boolean includeRemote) throws JSONException {
        JSONArray a = new JSONArray();
        for (ModelStatus s : sched.snapshot()) if (client.allows(s.manifest.id)) a.put(modelJson(s));
        if (includeRemote && peering.enabled())
            for (Map.Entry<String, Peer> e : peering.directory.remoteModels().entrySet()) {
                if (sched.has(e.getKey()) || !client.allows(e.getKey())) continue;
                JSONObject pm = peering.directory.model(e.getValue(), e.getKey());
                if (pm != null) a.put(remoteJson(pm, e.getValue()));
            }
        JSONArray rej = new JSONArray();
        for (Map.Entry<String, String> e : rejected.entrySet()) rej.put(new JSONObject().put("dir", e.getKey()).put("error", e.getValue()));
        return ok(new JSONObject().put("models", a).put("rejected", rej).put("servedBy", cfg.name));
    }

    /** One installed model as served by GET /v1/models (also what a node sends its hub when registering). */
    public static JSONObject modelJson(ModelStatus s) throws JSONException {
        ModelManifest m = s.manifest;
        JSONObject o = new JSONObject().put("id", m.id).put("version", m.version).put("name", m.name).put("task", m.task.wire)
                .put("state", s.state.wire()).put("backend", s.backend == null ? JSONObject.NULL : s.backend)
                .put("input", m.inputSummary()).put("output", m.outputSummary()).put("memoryMB", m.memoryMB)
                .put("queue", s.queueDepth).put("runs", s.runs).put("failures", s.failures).put("location", "local");
        if (s.error != null) o.put("error", s.error);
        return o;
    }

    private static ApiResponse ok(JSONObject o) { return ApiResponse.json(200, o.toString()); }

    private static ApiResponse notAllowed(String allow) {
        return ApiError.METHOD_NOT_ALLOWED.response("use " + allow).header("Allow", allow);
    }

    private static byte[] readFully(InputStream in, int len) throws IOException {
        byte[] b = new byte[len];
        int off = 0;
        while (off < len) {
            int r = in == null ? -1 : in.read(b, off, len - off);
            if (r < 0) throw new EOFException();
            off += r;
        }
        return b;
    }

    private static String truncate(String s, int n) { return s == null ? null : s.length() <= n ? s : s.substring(0, n) + "…"; }
}
