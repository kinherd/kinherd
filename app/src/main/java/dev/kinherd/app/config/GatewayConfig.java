// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.peer.Peer;
import dev.kinherd.app.security.TokenStore;
import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.List;

/**
 * Validated gateway.conf. Fatal problems (bad JSON, no keystore password, no usable token, out-of-range numbers) throw
 * {@link ConfigException}; recoverable ones (an ignored token, an unknown key) are kept in {@link #warnings}.
 * See README.md "Config reference" for every key.
 *
 * <p>Roles: a <b>hub</b> (default) serves clients and routes to model nodes ({@code "nodes"}, legacy {@code "peers"},
 * plus nodes that register themselves). A <b>node</b> serves models to its hub only: it accepts tokens marked
 * {@code "hub": true} and, with a {@code "hub"} block, registers itself with that hub and accepts the hub's
 * per-start callback token.
 *
 * <p>Hub link transports (node mode, {@code "hub": {…, "transport": …}}): {@code "websocket"} (default) dials out to
 * the hub ({@link #hubLink}) and takes jobs over that socket, so the node needs no inbound port ({@code "listen"}
 * defaults to false); {@code "https"} keeps the older self-registration ({@link #hub}), where the hub calls the node
 * back over pinned HTTPS, so the node must listen.
 */
public final class GatewayConfig {
    /** What this gateway is in the home: the one hub clients talk to, or a model node behind it. */
    public enum Role {
        HUB("hub"), NODE("node");
        public final String wire;
        Role(String w) { wire = w; }
    }

    public final String name;
    public final int port;
    public final char[] keystorePassword;
    public final TokenStore tokens;
    public final int rateLimitPerMinute, queueSize, memoryBudgetMB, maxBodyBytes, maxImageSide, requestTimeoutSeconds;
    public final long idleUnloadMs, auditMaxBytes;
    public final boolean keepAwake, requireSignature;
    /** Model served by POST /v1/embed; null = first embedding model. */
    public final String defaultEmbeddingModel;
    public final Role role;
    /** Hub mode: statically configured model nodes (gateway.conf "nodes", legacy "peers"), in priority order. */
    public final List<Peer> nodes;
    /** Node mode, transport "https": the hub to register with ({@code "hub": {"url","token","certSha256"}}; the token is a node token the hub issued), or null. */
    public final Peer hub;
    /** Node mode, transport "websocket" (default): the hub to dial out to, or null. */
    public final HubEndpoint hubLink;
    /** Whether the inbound HTTPS server runs (gateway.conf "listen"); false only for a websocket-linked node. */
    public final boolean listen;
    /** Publisher keys recipes and downloaded packages must be signed with ("trustedPublishers"). */
    public final TrustedPublishers trustedPublishers;
    /** Apply matching recipes from the hub without a tap ("autoApplyRecipes"; default true for a websocket-linked node). */
    public final boolean autoApplyRecipes;
    /** True when the hub link's token came from the pairing vault rather than gateway.conf. */
    public final boolean pairedToken;
    /** No screen to confirm on ("headless"): pairing only by provisioning file or the hub's device authorization. */
    public final boolean headless;
    /**
     * Direct connections (docs/DIRECT.md): a websocket-linked node also serves ticketed runs from LAN clients on its own
     * HTTPS port ({@code "direct"}, default true for a websocket-linked node; always false otherwise).
     */
    public final boolean direct;
    /**
     * Chat (GGUF) models on the phone build's llama.cpp engine and its on-device endpoint on 127.0.0.1
     * ({@code "chatEngine"}, default false; the owner's gateway.conf only, never a recipe). Off: chat packages are installed but not loaded.
     */
    public final boolean chatEngine;
    /** Port of the on-device chat endpoint on 127.0.0.1 ({@code "chatEndpointPort"}, default 8089). */
    public final int chatEndpointPort;
    /** Port of the direct listener ({@code "directPort"}, default 9443; 8443 clashes with Google Cast on TVs). */
    public final int directPort;
    /**
     * Signed revocation lists (docs/REVOCATION.md): how long other owners' jobs are served without the hub confirming
     * the list ({@code "revocationMaxAgeHours"}, default 24) and how often the node asks for it
     * ({@code "revocationFetchMinutes"}, default 15).
     */
    public final long revocationMaxAgeMs, revocationFetchMs;
    /** Node mode with a hub: how long local bearer tokens work after the hub last confirmed this node ({@code "localTokenHours"}, default 24). */
    public final long localTokenMs;
    public final List<String> warnings;

    private static final List<String> PEER_KEYS = List.of("name", "url", "token", "certSha256");
    private static final List<String> KEYS = List.of("name", "port", "keystore_password", "tokens", "rateLimitPerMinute",
            "queueSize", "idleUnloadMinutes", "memoryBudgetMB", "maxBodyMB", "maxImageSide", "requestTimeoutSeconds",
            "keepAwake", "requireSignature", "defaultEmbeddingModel", "auditMaxMB", "peers", "nodes", "role", "hub", "listen",
            "trustedPublishers", "autoApplyRecipes", "headless", "direct", "directPort", "revocationMaxAgeHours", "revocationFetchMinutes",
            "localTokenHours", "chatEngine", "chatEndpointPort");
    private static final List<String> HUB_KEYS = List.of("url", "token", "certSha256", "transport");

    private GatewayConfig(JSONObject o, String defaultName, String vaultToken, String pin, List<String> warn) throws ConfigException {
        String n = o.optString("name", "").trim();
        name = n.isEmpty() ? defaultName : n;
        if (name.length() > 64) throw new ConfigException("name: at most 64 characters");
        port = range(o, "port", 8443, 1024, 65535);
        rateLimitPerMinute = range(o, "rateLimitPerMinute", 120, 1, 100_000);
        queueSize = range(o, "queueSize", 4, 1, 64);
        idleUnloadMs = range(o, "idleUnloadMinutes", 10, 0, 24 * 60) * 60_000L;
        memoryBudgetMB = range(o, "memoryBudgetMB", 1500, 50, 64_000);
        maxBodyBytes = range(o, "maxBodyMB", 10, 1, 50) * 1024 * 1024;
        maxImageSide = range(o, "maxImageSide", 1024, 64, 4096);
        requestTimeoutSeconds = range(o, "requestTimeoutSeconds", 60, 1, 600);
        auditMaxBytes = range(o, "auditMaxMB", 5, 1, 100) * 1024L * 1024L;
        keepAwake = bool(o, "keepAwake");
        requireSignature = bool(o, "requireSignature");
        String dm = o.optString("defaultEmbeddingModel", "");
        defaultEmbeddingModel = dm.isEmpty() ? null : dm;
        String r = o.has("role") ? String.valueOf(o.opt("role")) : "hub";
        if ("hub".equals(r)) role = Role.HUB;
        else if ("node".equals(r)) role = Role.NODE;
        else throw new ConfigException("role: must be \"hub\" or \"node\"");
        JSONObject hb = o.optJSONObject("hub");
        pairedToken = role == Role.NODE && hb != null && hb.optString("token", "").isEmpty() && !"https".equals(hb.opt("transport")) && vaultToken != null && !vaultToken.isEmpty();
        Object link = role == Role.NODE ? hub(o, pairedToken ? vaultToken : null) : null;
        hub = link instanceof Peer ? (Peer) link : null;
        hubLink = link instanceof HubEndpoint ? (HubEndpoint) link : null;
        if (role == Role.HUB && o.has("hub")) warn.add("hub: only used with \"role\": \"node\", ignored");
        boolean listenDefault = hubLink == null;
        listen = o.has("listen") ? bool(o, "listen") : listenDefault;
        try { trustedPublishers = TrustedPublishers.parse(o.has("trustedPublishers") ? o.optJSONArray("trustedPublishers") : null); }
        catch (IllegalArgumentException e) { throw new ConfigException(e.getMessage()); }
        if (o.has("trustedPublishers") && o.optJSONArray("trustedPublishers") == null)
            throw new ConfigException("trustedPublishers: must be a list of {\"keyId\", \"publicKey\"}");
        autoApplyRecipes = o.has("autoApplyRecipes") ? bool(o, "autoApplyRecipes") : false; // pairing sets it explicitly
        headless = bool(o, "headless");
        directPort = range(o, "directPort", 9443, 1024, 65535);
        chatEngine = bool(o, "chatEngine");
        chatEndpointPort = range(o, "chatEndpointPort", 8089, 1024, 65535);
        revocationMaxAgeMs = range(o, "revocationMaxAgeHours", 24, 1, 24 * 31) * 3600_000L;
        revocationFetchMs = range(o, "revocationFetchMinutes", 15, 1, 24 * 60) * 60_000L;
        localTokenMs = range(o, "localTokenHours", 24, 1, 24 * 31) * 3600_000L;
        boolean wantDirect = o.has("direct") ? bool(o, "direct") : hubLink != null;
        if (wantDirect && hubLink == null && o.has("direct"))
            warn.add("direct: needs \"role\": \"node\" with a websocket \"hub\" link (the hub issues the tickets), ignored");
        direct = wantDirect && hubLink != null;
        if (direct && listen && directPort == port)
            throw new ConfigException("directPort: must differ from port (" + port + ")");
        if (hubLink != null) {
            try { dev.kinherd.app.pair.HubPin.checkLink(pin, hubLink.url, hubLink.certSha256); }
            catch (dev.kinherd.app.pair.HubPin.RepointException e) { throw new ConfigException(e.getMessage()); }
        }
        if (!listen && hubLink == null)
            throw new ConfigException("listen: false needs \"role\": \"node\" with a websocket \"hub\" link (otherwise nothing could reach this gateway)");
        String pw = o.optString("keystore_password", "");
        if (pw.isEmpty() && listen) throw new ConfigException("keystore_password: required (password of gateway.p12)");
        keystorePassword = pw.toCharArray();
        JSONObject t = o.optJSONObject("tokens");
        if (t == null && !(role == Role.NODE && (hub != null || hubLink != null) && !o.has("tokens")))
            throw new ConfigException("tokens: object required, e.g. {\"<token>\": \"mac\"}");
        tokens = t == null ? TokenStore.empty() : TokenStore.parse(t, rateLimitPerMinute);
        warn.addAll(tokens.warnings());
        if (role == Role.HUB) {
            if (tokens.size() == 0) throw new ConfigException("tokens: no usable token (each needs ≥ " + TokenStore.MIN_LENGTH + " chars)");
            if (tokens.count(true, false) > 0) warn.add("tokens: \"hub\": true only matters on a node, ignored here");
            if (o.has("nodes") && o.has("peers")) throw new ConfigException("nodes: use \"nodes\" or the legacy \"peers\", not both");
            nodes = Collections.unmodifiableList(nodes(o, o.has("peers") ? "peers" : "nodes", name, warn));
        } else {
            if (hub == null && hubLink == null && tokens.count(true, false) == 0)
                throw new ConfigException("role node: needs a \"hub\" block to register with, or a token with \"hub\": true");
            if (!listen && tokens.size() > 0) warn.add("tokens: not used with \"listen\": false (nothing listens), ignored");
            int other = tokens.size() - tokens.count(true, false);
            if (other > 0) warn.add("tokens: " + other + " token(s) without \"hub\": true are refused in node mode (clients talk to the hub)");
            for (String k : new String[]{"nodes", "peers", "defaultEmbeddingModel"})
                if (o.has(k)) warn.add(k + ": not used in node mode, ignored");
            nodes = Collections.emptyList();
        }
        for (Iterator<String> it = o.keys(); it.hasNext(); ) {
            String k = it.next();
            if (!KEYS.contains(k) && !k.startsWith("_")) warn.add(k + ": unknown key, ignored");
        }
        warnings = Collections.unmodifiableList(warn);
    }

    /** Parses and validates gateway.conf; {@code defaultName} (the device model) is used when "name" is absent. */
    public static GatewayConfig parse(String json, String defaultName) throws ConfigException { return parse(json, defaultName, null, null); }

    /**
     * As {@link #parse(String, String)}; {@code vaultToken} (the node token from pairing, or null) is used for a
     * {@code "hub"} block that has no {@code "token"} of its own. {@code pin} ({@code HubPin} JSON, or null when not
     * paired) refuses a hub link to any other hub, so an edited gateway.conf cannot send the token elsewhere.
     */
    public static GatewayConfig parse(String json, String defaultName, String vaultToken, String pin) throws ConfigException {
        JSONObject o;
        try { o = new JSONObject(json); } catch (JSONException e) { throw new ConfigException("gateway.conf is not valid JSON: " + e.getMessage()); }
        return new GatewayConfig(o, defaultName, vaultToken, pin, new ArrayList<>());
    }

    /** The node's hub link: a {@link HubEndpoint} (transport "websocket", default) or a {@link Peer} ("https"), or null. */
    private static Object hub(JSONObject o, String vaultToken) throws ConfigException {
        if (!o.has("hub")) return null;
        JSONObject h = o.optJSONObject("hub");
        if (h == null) throw new ConfigException("hub: must be {\"url\",\"token\",\"certSha256\"?,\"transport\"?}");
        for (Iterator<String> it = h.keys(); it.hasNext(); ) {
            String k = it.next();
            if (!HUB_KEYS.contains(k) && !k.startsWith("_")) throw new ConfigException("hub." + k + ": unknown key");
        }
        Object tr = h.has("transport") ? h.opt("transport") : "websocket";
        if (!"websocket".equals(tr) && !"https".equals(tr)) throw new ConfigException("hub.transport: must be \"websocket\" or \"https\"");
        String token = vaultToken != null ? vaultToken : h.optString("token", null);
        if ((token == null || token.isEmpty()) && "websocket".equals(tr))
            throw new ConfigException("hub.token: required (or pair the node with its hub: \"Pair with hub\" in the app)");
        try {
            if ("websocket".equals(tr)) return HubEndpoint.of(h.optString("url", null), token, h.optString("certSha256", null));
            return Peer.of("hub", h.optString("url", null), h.optString("token", null), h.optString("certSha256", null));
        } catch (IllegalArgumentException e) {
            throw new ConfigException("hub." + e.getMessage());
        }
    }

    private static List<Peer> nodes(JSONObject o, String key, String self, List<String> warn) throws ConfigException {
        List<Peer> out = new ArrayList<>();
        if (!o.has(key)) return out;
        JSONArray a = o.optJSONArray(key);
        if (a == null) throw new ConfigException(key + ": must be a list of {\"name\",\"url\",\"token\",\"certSha256\"}");
        for (int i = 0; i < a.length(); i++) {
            JSONObject p = a.optJSONObject(i);
            String at = key + "[" + i + "]";
            if (p == null) throw new ConfigException(at + ": must be an object");
            Peer peer;
            try {
                peer = Peer.of(p.optString("name", null), p.optString("url", null), p.optString("token", null), p.optString("certSha256", null));
            } catch (IllegalArgumentException e) {
                throw new ConfigException(at + "." + e.getMessage()); // messages name the field, never echo the token
            }
            if (peer.name.equals(self)) throw new ConfigException(at + ".name: \"" + peer.name + "\" is this gateway's own name");
            for (Peer q : out) if (q.name.equals(peer.name)) throw new ConfigException(at + ".name: duplicate node \"" + peer.name + "\"");
            for (Iterator<String> it = p.keys(); it.hasNext(); ) {
                String k = it.next();
                if (!PEER_KEYS.contains(k) && !k.startsWith("_")) warn.add(at + "." + k + ": unknown key, ignored");
            }
            out.add(peer);
        }
        return out;
    }

    private static int range(JSONObject o, String key, int def, int min, int max) throws ConfigException {
        if (!o.has(key)) return def;
        Object v = o.opt(key);
        if (!(v instanceof Number) || ((Number) v).doubleValue() != ((Number) v).intValue())
            throw new ConfigException(key + ": must be a whole number");
        int i = ((Number) v).intValue();
        if (i < min || i > max) throw new ConfigException(key + ": must be " + min + ".." + max + " (got " + i + ")");
        return i;
    }

    private static boolean bool(JSONObject o, String key) throws ConfigException {
        if (!o.has(key)) return false;
        Object v = o.opt(key);
        if (!(v instanceof Boolean)) throw new ConfigException(key + ": must be true or false");
        return (Boolean) v;
    }
}
