// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TrustUpdate;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

/**
 * Applies the hub's signed trust updates ({@code {"type":"trust","updates":[…]}}, docs/RECIPES.md "Rotating the
 * publisher key with a trust update") to gateway.conf: {@code trustedPublishers} becomes the new key set and
 * {@code "_trust": {"serial", "threshold", "updatedAt"}} records the applied serial, in one config text that the
 * caller writes atomically. Every other key is kept; the result is validated like every other node edit.
 */
public final class TrustEdits {
    private TrustEdits() {}

    /** The new config text (null when nothing was applied), the trust state, and one log line per update considered. */
    public static final class Result {
        public final String text;
        public final TrustUpdate.State state;
        public final List<String> log;
        Result(String text, TrustUpdate.State state, List<String> log) { this.text = text; this.state = state; this.log = log; }
    }

    /** The trust state gateway.conf holds: its {@code trustedPublishers} and {@code _trust} serial / threshold. */
    public static TrustUpdate.State state(JSONObject conf) {
        List<TrustUpdate.Key> keys = new ArrayList<>();
        JSONArray a = conf.optJSONArray("trustedPublishers");
        if (a != null) for (int i = 0; i < a.length(); i++) {
            JSONObject k = a.optJSONObject(i);
            if (k != null) keys.add(new TrustUpdate.Key(k.optString("keyId", "").toLowerCase(java.util.Locale.ROOT), k.optString("publicKey", ""), k.optString("name", "")));
        }
        JSONObject t = conf.optJSONObject("_trust");
        return new TrustUpdate.State(keys, t == null ? 0 : t.optLong("serial", 0), t == null ? 0 : t.optInt("threshold", 0));
    }

    public static Result apply(String conf, String frame, long nowMs, String vaultToken, String defaultName) throws ConfigException {
        List<String> log = new ArrayList<>();
        JSONObject o;
        try { o = conf == null || conf.trim().isEmpty() ? new JSONObject() : new JSONObject(conf); }
        catch (JSONException e) { throw new ConfigException("gateway.conf is not valid JSON: " + e.getMessage()); }
        TrustUpdate.State st = state(o);
        List<TrustUpdate> ups = new ArrayList<>();
        try {
            Object list = CanonicalJson.parseObject(frame).get("updates");
            if (!(list instanceof List)) throw new CanonicalJson.JsonException("no \"updates\" list");
            int i = 0;
            for (Object u : (List<?>) list) {
                try {
                    if (!(u instanceof Map)) throw new TrustUpdate.RefusedException("invalid", "not an object");
                    @SuppressWarnings("unchecked") Map<String, Object> m = (Map<String, Object>) u;
                    ups.add(TrustUpdate.of(m));
                } catch (TrustUpdate.RefusedException e) { log.add("trust update #" + i + " refused: " + e.getMessage()); }
                i++;
            }
        } catch (CanonicalJson.JsonException e) {
            log.add("bad trust frame: " + e.getMessage());
            return new Result(null, st, log);
        }
        TrustUpdate.ChainResult r = TrustUpdate.applyChain(st, ups, nowMs);
        for (TrustUpdate.Outcome x : r.outcomes) {
            if (x.error != null) log.add("trust update " + x.serial + " refused (" + x.error.code + "): " + x.error.getMessage());
            else log.add("publisher trust updated to serial " + x.serial + ": signed by " + String.join(",", x.change.signers)
                    + ", added " + none(x.change.added) + ", removed " + none(x.change.removed) + "; trusted now " + String.join(",", r.state.keyIds()));
        }
        if (r.state.serial == st.serial) return new Result(null, st, log);
        try {
            JSONArray keys = new JSONArray();
            for (TrustUpdate.Key k : r.state.keys) {
                JSONObject e = new JSONObject().put("keyId", k.keyId).put("publicKey", k.publicKey);
                if (!k.name.isEmpty()) e.put("name", k.name);
                keys.put(e);
            }
            o.put("trustedPublishers", keys);
            JSONObject t = new JSONObject().put("serial", r.state.serial).put("updatedAt", Instant.ofEpochMilli(nowMs).toString());
            if (r.state.threshold > 1) t.put("threshold", r.state.threshold);
            o.put("_trust", t);
            String text = o.toString(2);
            GatewayConfig.parse(text, defaultName, vaultToken, null); // never write a config the node cannot start with
            return new Result(text, r.state, log);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static String none(List<String> l) { return l.isEmpty() ? "none" : String.join(",", l); }
}
