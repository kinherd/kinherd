// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.sched.ModelStatus;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.Base64;
import java.util.List;
import java.util.Map;
import java.util.regex.Pattern;

/**
 * JSON text frames of the node ↔ hub WebSocket (docs/NODE_PROTOCOL.md). Node → hub: {@code hello}, {@code heartbeat},
 * {@code result}, {@code benchmark}, {@code recipeStatus}. Hub → node: {@code welcome}, {@code run}, optionally
 * {@code benchmark} (an on-demand request, this node's extension), and {@code recipes} (handed to the link's
 * {@link HubLink.Extension} as an {@link Other}). Unknown types are ignored so either side can add messages; unknown fields
 * are ignored too.
 */
public final class NodeProtocol {
    private static final Pattern MODEL_ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,63}");
    /** Longest request id accepted from the hub. */
    public static final int MAX_ID = 128;
    private static final Pattern WS = Pattern.compile("\\s+");

    private NodeProtocol() {}

    /** A malformed hub message. {@link #requestId} is set when the message was a run whose id could be read. */
    public static final class ProtocolException extends Exception {
        public final String requestId;
        ProtocolException(String msg, String requestId) { super(msg); this.requestId = requestId; }
    }

    /** A parsed hub → node message. */
    public abstract static class Incoming {
        public final String type;
        Incoming(String type) { this.type = type; }
    }

    public static final class Welcome extends Incoming {
        public final String hub;
        public final int heartbeatSec;
        /** Optional extras: the name the hub registered this node under (null if absent), and its job limit (0 = none). */
        public final String node;
        public final int maxInFlight;
        /** Paired but not yet approved by a hub admin: no jobs or recipes until an {@link Approval} arrives. */
        public final boolean pending;
        /**
         * Direct-connection ticket keys (keyId → Ed25519 public key) from {@code "tickets"} / {@code "ticketKeys"};
         * null when the welcome has neither (docs/DIRECT.md).
         */
        public final java.util.Map<String, byte[]> ticketKeys;
        /** The hub's LAN endpoints ({@code "lan"}, cleaned by {@link #lan}); empty when the welcome has none. */
        public final java.util.List<LanEndpoint> lan;
        /** The nonce to sign with the sealing device key ({@code "sealingNonce"}, docs/E2E.md §2), or null. */
        public String sealingNonce;
        /**
         * The opaque name other accounts know this node by ({@code "sealAlias"}, sent only when the hello listed
         * {@link #FEATURE_SEAL_ALIAS}; docs/E2E.md §3 "Seller alias"), or null.
         */
        public String sealAlias;
        /**
         * The hub routes only to nodes whose protections say {@code "serving": true} ({@code "routesOnServing"}), so
         * a paused node may keep reporting its models. False for older hubs, which would route jobs to a paused node.
         */
        public boolean routesOnServing;
        /** The hub publishes signed revocation lists ({@code "revocations"}, docs/REVOCATION.md). */
        public boolean revocations;
        Welcome(String hub, int heartbeatSec, String node, int maxInFlight, boolean pending, java.util.Map<String, byte[]> ticketKeys,
                java.util.List<LanEndpoint> lan) {
            super("welcome"); this.hub = hub; this.heartbeatSec = heartbeatSec; this.node = node; this.maxInFlight = maxInFlight; this.pending = pending;
            this.ticketKeys = ticketKeys; this.lan = lan;
        }
    }

    /** One LAN address of the hub's node endpoint from a welcome: always {@code wss://}, optionally pinned. */
    public static final class LanEndpoint {
        public final String url, certSha256;
        public LanEndpoint(String url, String certSha256) { this.url = url; this.certSha256 = certSha256; }
        @Override public boolean equals(Object o) {
            return o instanceof LanEndpoint && url.equals(((LanEndpoint) o).url) && java.util.Objects.equals(certSha256, ((LanEndpoint) o).certSha256);
        }
        @Override public int hashCode() { return url.hashCode(); }
        @Override public String toString() { return url; }
        public JSONObject json() {
            try { return new JSONObject().put("url", url).put("certSha256", certSha256 == null ? "" : certSha256); }
            catch (JSONException e) { throw new IllegalStateException(e); }
        }
    }

    /** At most this many LAN endpoints are kept. */
    public static final int MAX_LAN = 4;

    /**
     * The LAN endpoints a node may dial from a welcome's (or a saved) {@code "lan"} array: {@code wss://} only, so
     * the token never goes out in clear; no user info, query or fragment; a pin of 64 hex digits or none (then the
     * system trust store and host name apply); duplicates dropped, at most {@link #MAX_LAN}. Anything else is
     * skipped, never an error: an odd entry must not break the public link.
     */
    public static java.util.List<LanEndpoint> lan(JSONArray a) {
        java.util.List<LanEndpoint> out = new java.util.ArrayList<>();
        if (a == null) return out;
        for (int i = 0; i < a.length() && out.size() < MAX_LAN; i++) {
            JSONObject e = a.optJSONObject(i);
            if (e == null) continue;
            String url = e.optString("url", "").trim(), pin = e.optString("certSha256", "").replace(":", "").trim().toLowerCase(java.util.Locale.ROOT);
            if (!url.toLowerCase(java.util.Locale.ROOT).startsWith("wss://")) continue;
            if (!pin.isEmpty() && !pin.matches("[0-9a-f]{64}")) continue;
            HubEndpoint ep;
            try { ep = HubEndpoint.of(url, "x".repeat(32), pin.isEmpty() ? null : pin); } catch (IllegalArgumentException ex) { continue; }
            LanEndpoint le = new LanEndpoint(ep.url, ep.certSha256);
            boolean dup = false;
            for (LanEndpoint x : out) dup |= x.url.equals(le.url);
            if (!dup) out.add(le);
        }
        return out;
    }

    /** {@code [{"url","certSha256"}]} for saving the list. */
    public static JSONArray lanJson(java.util.List<LanEndpoint> eps) {
        JSONArray a = new JSONArray();
        for (LanEndpoint e : eps) a.put(e.json());
        return a;
    }

    public static final class Run extends Incoming {
        public final String id, model, contentType;
        public final byte[] body;
        /**
         * How the request reached this node through the hub: {@code "hub-lan"} (client and this node's link both on
         * the hub's LAN) or {@code "hub-public"}; null when the hub did not say (older hubs) or sent something unknown.
         */
        public final String path;
        /**
         * A sealed run's binding ({@code "bind"}): {@link #BIND_ALIAS} when the request is bound to the welcome's
         * {@code sealAlias}, otherwise ({@link #BIND_NAME} or absent) to the node's name. Exactly one is opened.
         */
        public final String bind;
        /**
         * Per-buyer keys ({@link #FEATURE_PER_BUYER_KEYS}): the buyer pseudonym whose keys a sealed run is sealed to,
         * and the alias it is bound to ({@code "buyer"}, {@code "alias"}); both null when absent.
         */
        public final String buyer, alias;
        /** The job is for another owner than this node's ({@code "otherOwner"}, docs/REVOCATION.md). */
        public Boolean otherOwner; // null: the frame did not say
        /** The hub asks for {@code chunk} frames before the result ({@link #FEATURE_CHAT_STREAM}, chat models only). */
        public boolean stream;
        Run(String id, String model, String contentType, byte[] body) { this(id, model, contentType, body, null); }
        Run(String id, String model, String contentType, byte[] body, String path) { this(id, model, contentType, body, path, null); }
        Run(String id, String model, String contentType, byte[] body, String path, String bind) { this(id, model, contentType, body, path, bind, null, null); }
        Run(String id, String model, String contentType, byte[] body, String path, String bind, String buyer, String alias) {
            super("run"); this.id = id; this.model = model; this.contentType = contentType; this.body = body;
            this.path = dev.kinherd.app.api.RecentJobs.known(path);
            this.bind = BIND_ALIAS.equals(bind) ? BIND_ALIAS : BIND_NAME;
            this.buyer = buyer == null || buyer.isEmpty() ? null : buyer;
            this.alias = alias == null || alias.isEmpty() || alias.length() > 128 ? null : alias;
        }
    }

    /** Hub → node {@code {"type":"jobKeyFor","buyer","nonce"}}: the job key for one buyer pseudonym (per-buyer keys). */
    public static final class JobKeyFor extends Incoming {
        public final String buyer, nonce;
        JobKeyFor(String buyer, String nonce) { super("jobKeyFor"); this.buyer = buyer; this.nonce = nonce; }
    }

    /** Hub → node {@code {"type":"approval","status":"approved"}}: a pending node was approved. */
    public static final class Approval extends Incoming {
        public final String status;
        Approval(String status) { super("approval"); this.status = status; }
    }

    /** Hub → node {@code {"type":"tickets","tickets":{…},"ticketKeys":[…]}}: the ticket keys were rotated (docs/DIRECT.md). */
    public static final class TicketKeys extends Incoming {
        /** keyId → Ed25519 public key; empty when the frame lists none. */
        public final java.util.Map<String, byte[]> keys;
        TicketKeys(java.util.Map<String, byte[]> keys) { super("tickets"); this.keys = keys; }
    }

    /** Hub → node {@code {"type":"cancel","id"}}: stop run {@code id} ({@link #FEATURE_CANCEL}). */
    public static final class Cancel extends Incoming {
        public final String id;
        Cancel(String id) { super("cancel"); this.id = id; }
    }

    /** Hub asks for benchmark results now (optional extension). */
    public static final class BenchmarkRequest extends Incoming {
        BenchmarkRequest() { super("benchmark"); }
    }

    /** A type this node does not know; ignored. */
    public static final class Other extends Incoming {
        Other(String type) { super(type); }
    }

    /** Default heartbeat when the welcome has none; the hub's value is clamped to 5..300 s. */
    public static final int DEFAULT_HEARTBEAT_SEC = 30;

    /** Hello feature: sealed runs carry {@code "bind"} and may be bound to the welcome's {@code sealAlias} (docs/E2E.md §3). */
    public static final String FEATURE_SEAL_ALIAS = "seal-alias";
    /**
     * Hello feature: the node answers {@code jobKeyFor} with keys derived for that buyer pseudonym and opens sealed runs
     * that carry {@code "buyer"} with them, bound to the run's {@code "alias"} (docs/E2E.md §3, "Per-buyer keys").
     */
    public static final String FEATURE_PER_BUYER_KEYS = "per-buyer-keys";
    /**
     * Hello feature: a run with {@code "stream": true} for a chat model is answered with {@code chunk} frames before
     * its result (docs/NODE_PROTOCOL.md "Chat models and streaming").
     */
    public static final String FEATURE_CHAT_STREAM = "chat-stream";
    /** Hello feature: the node stops a run on the hub's {@code cancel} frame and still sends its result. */
    public static final String FEATURE_CANCEL = "cancel";
    /** The node applies signed revocation lists and their max-age rule (docs/REVOCATION.md). */
    public static final String FEATURE_REVOCATIONS = "revocations";
    /** The node runs another owner's chat only when it came sealed (GatewayApi.chatRun), so the hub sends it no other. */
    public static final String FEATURE_SEALED_OTHERS = "sealed-others";
    /** {@link Run#bind} values. */
    public static final String BIND_NAME = "name", BIND_ALIAS = "alias";

    public static Incoming parse(String text) throws ProtocolException {
        JSONObject o;
        try { o = new JSONObject(text); } catch (JSONException | NullPointerException e) { throw new ProtocolException("not a JSON object", null); }
        String type = o.optString("type", "");
        switch (type) {
            case "welcome": {
                int hb = o.optInt("heartbeatSec", DEFAULT_HEARTBEAT_SEC);
                String node = o.optString("node", "");
                Welcome w = new Welcome(o.optString("hub", "hub"), Math.max(5, Math.min(300, hb <= 0 ? DEFAULT_HEARTBEAT_SEC : hb)),
                        node.isEmpty() ? null : node, Math.max(0, o.optInt("maxInFlight", 0)), o.optBoolean("pending", false),
                        dev.kinherd.app.direct.TicketVerifier.keysFromWelcome(o), lan(o.optJSONArray("lan")));
                String nonce = o.optString("sealingNonce", "");
                w.sealingNonce = nonce.isEmpty() || nonce.length() > 256 ? null : nonce;
                String alias = o.optString("sealAlias", "");
                w.sealAlias = alias.isEmpty() || alias.length() > 128 ? null : alias;
                w.routesOnServing = o.optBoolean("routesOnServing", false);
                w.revocations = o.optBoolean("revocations", false);
                return w;
            }
            case "run": {
                Object rawId = o.opt("id");
                String id = rawId instanceof String ? (String) rawId : rawId instanceof Number ? String.valueOf(rawId) : null;
                if (id == null || id.isEmpty() || id.length() > MAX_ID) throw new ProtocolException("run: id must be a string of 1.." + MAX_ID + " characters", null);
                String model = o.optString("model", "");
                if (!MODEL_ID.matcher(model).matches()) throw new ProtocolException("run: model must match " + MODEL_ID.pattern(), id);
                String b64 = o.optString("bodyB64", null);
                if (b64 == null || b64.isEmpty()) throw new ProtocolException("run: bodyB64 is required", id);
                byte[] body;
                try { body = Base64.getDecoder().decode(WS.matcher(b64).replaceAll("")); } // strict, line breaks tolerated
                catch (IllegalArgumentException e) { throw new ProtocolException("run: bodyB64 is not base64", id); }
                Run r = new Run(id, model, o.optString("contentType", "application/octet-stream"), body, o.optString("path", null),
                        o.optString("bind", null), o.optString("buyer", null), o.optString("alias", null));
                r.otherOwner = o.has("otherOwner") ? o.optBoolean("otherOwner", true) : null;
                r.stream = o.optBoolean("stream", false);
                return r;
            }
            case "cancel": {
                Object rawId = o.opt("id");
                String id = rawId instanceof String ? (String) rawId : rawId instanceof Number ? String.valueOf(rawId) : null;
                return id == null || id.isEmpty() || id.length() > MAX_ID ? new Other(type) : new Cancel(id);
            }
            case "jobKeyFor": return new JobKeyFor(o.optString("buyer", ""), o.optString("nonce", ""));
            case "benchmark": return new BenchmarkRequest();
            case "approval": return new Approval(o.optString("status", ""));
            case "tickets": {
                java.util.Map<String, byte[]> k = dev.kinherd.app.direct.TicketVerifier.keysFromWelcome(o);
                return new TicketKeys(k == null ? new java.util.LinkedHashMap<>() : k);
            }
            case "": throw new ProtocolException("message has no \"type\"", null);
            default: return new Other(type);
        }
    }

    /**
     * {@code [{"id","version","task","backend","state"}]} for hello and heartbeat, plus the optional extras
     * {@code name}, {@code memoryMB}, {@code input}, {@code output} (as on {@code GET /v1/models}), and for a signed
     * package {@code manifestSha256}: its entry in {@code manifestSums} (model id → SHA-256 of the manifest.json).
     */
    public static JSONArray models(List<ModelStatus> snapshot, Map<String, String> manifestSums) {
        JSONArray a = new JSONArray();
        try {
            for (ModelStatus s : snapshot) {
                JSONObject m = new JSONObject().put("id", s.manifest.id).put("version", s.manifest.version).put("task", s.manifest.task.wire)
                        .put("backend", s.backend == null ? JSONObject.NULL : s.backend).put("state", s.state.wire())
                        .put("name", s.manifest.name).put("memoryMB", s.manifest.memoryMB)
                        .put("input", s.manifest.inputSummary()).put("output", s.manifest.outputSummary());
                a.put(m.putOpt("manifestSha256", signedSum(s.manifest, manifestSums)));
            }
        } catch (JSONException e) { throw new IllegalStateException(e); }
        return a;
    }

    /**
     * The entry of the loaded package {@code m} in {@code manifestSums}, or null when it is unsigned or its manifest
     * could not be read. A package that names a key was loaded only because its signature verified (SignatureVerifier).
     */
    public static String signedSum(ModelManifest m, Map<String, String> manifestSums) {
        String sum = m.signatureKeyId == null ? null : manifestSums.get(m.id);
        return sum == null || sum.isEmpty() ? null : sum;
    }

    public static String hello(String name, String appVersion, JSONArray models, JSONObject device) {
        return hello(name, appVersion, models, device, null);
    }

    /** As above; {@code direct} (the node's direct listener, docs/DIRECT.md) is added when non-null. */
    public static String hello(String name, String appVersion, JSONArray models, JSONObject device, JSONObject direct) {
        return hello(name, appVersion, models, device, direct, null);
    }

    /** As above; {@code probe} (the device probe, docs/DEVICE_PROBE.md) is added when non-null. */
    public static String hello(String name, String appVersion, JSONArray models, JSONObject device, JSONObject direct, JSONObject probe) {
        return hello(name, appVersion, models, device, direct, probe, null);
    }

    /** As above; {@code protections} (the owner protections, docs/NODE_PROTOCOL.md) is added when non-null. */
    public static String hello(String name, String appVersion, JSONArray models, JSONObject device, JSONObject direct, JSONObject probe,
                               JSONObject protections) {
        try {
            JSONObject o = new JSONObject().put("type", "hello").put("name", name).put("appVersion", appVersion).put("models", models)
                    .put("device", device == null ? new JSONObject() : device);
            if (direct != null) o.put("direct", direct);
            if (probe != null) o.put("probe", probe);
            if (protections != null) o.put("protections", protections);
            return o.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** Adds the hello's {@code "features"} list (protocol extensions the node supports); none = the frame unchanged. */
    public static String withFeatures(String frame, String... features) {
        if (features == null || features.length == 0) return frame;
        try {
            JSONArray a = new JSONArray();
            for (String f : features) a.put(f);
            return new JSONObject(frame).put("features", a).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** Adds the optional end-to-end sealing {@code jobKey} bundle (docs/E2E.md) to a hello or heartbeat frame. */
    public static String withJobKey(String frame, JSONObject jobKey) {
        if (jobKey == null) return frame;
        try {
            return new JSONObject(frame).put("jobKey", jobKey).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    public static String heartbeat(JSONArray models, int queue) { return heartbeat(models, queue, null); }

    /** As above, with the optional {@code direct} object. */
    public static String heartbeat(JSONArray models, int queue, JSONObject direct) { return heartbeat(models, queue, direct, null); }

    /** As above, with the optional {@code protections} object (the current state). */
    public static String heartbeat(JSONArray models, int queue, JSONObject direct, JSONObject protections) {
        try {
            JSONObject o = new JSONObject().put("type", "heartbeat").put("models", models).put("queue", queue);
            if (direct != null) o.put("direct", direct);
            if (protections != null) o.put("protections", protections);
            return o.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /**
     * A job's answer. {@code bodyJson} is the native run JSON or the {@code {"error":…}} object; a body that is not a
     * JSON object becomes an {@code internal} error so the hub always gets an object.
     */
    public static String result(String id, int status, String bodyJson) { return result(id, status, bodyJson, 0); }

    /** As {@link #result(String, int, String)}; {@code retryAfterSec} > 0 adds the optional {@code "retryAfter"} (429/503). */
    public static String result(String id, int status, String bodyJson, int retryAfterSec) { return result(id, status, bodyJson, retryAfterSec, null); }

    /** As above; {@code usage} ({@code input_tokens} / {@code output_tokens}, chat models) is added when non-null. */
    public static String result(String id, int status, String bodyJson, int retryAfterSec, JSONObject usage) {
        try {
            JSONObject body;
            try { body = new JSONObject(bodyJson); }
            catch (JSONException | NullPointerException e) {
                status = 500;
                body = new JSONObject().put("error", new JSONObject().put("code", "internal").put("message", "node produced no JSON answer"));
            }
            JSONObject r = new JSONObject().put("type", "result").put("id", id).put("status", status).put("body", body);
            if (retryAfterSec > 0) r.put("retryAfter", retryAfterSec);
            if (usage != null) r.put("usage", usage);
            return r.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /**
     * {@code {"type":"chunk","id","data"}}: one {@code chat.completion.chunk} of a streamed run. {@code chunkJson} is
     * one JSON object (the engine's chunk), embedded as it is.
     */
    public static String chunk(String id, String chunkJson) {
        return "{\"type\":\"chunk\",\"id\":" + JSONObject.quote(id) + ",\"data\":" + chunkJson + "}";
    }

    /** {@code {"error":{"code","message"}}} as a result body. */
    public static String error(String id, int status, String code, String message) {
        try {
            return result(id, status, new JSONObject().put("error", new JSONObject().put("code", code).put("message", message)).toString(),
                    status == 429 ? 1 : status == 503 ? 5 : 0);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** node → hub: the outcome of applying a recipe ({@code status}: applied | failed | skipped). */
    public static String recipeStatus(String recipe, int version, String status, String notes) { return recipeStatus(recipe, version, status, notes, null); }

    /** As above; {@code request} names the provision request an add-on recipe was applied for (docs/PROVISION.md). */
    public static String recipeStatus(String recipe, int version, String status, String notes, String request) {
        try {
            JSONObject o = new JSONObject().put("type", "recipeStatus").put("recipe", recipe).put("version", version).put("status", status)
                    .put("notes", notes == null ? "" : notes);
            if (request != null) o.put("request", request);
            return o.toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    public static String benchmark(JSONArray results) {
        try { return new JSONObject().put("type", "benchmark").put("results", results).toString(); }
        catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
