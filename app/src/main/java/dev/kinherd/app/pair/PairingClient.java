// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import dev.kinherd.app.net.HttpBodies;
import dev.kinherd.app.node.HubEndpoint;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;

import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;

/**
 * Redeems a pairing code: {@code POST {hub}/v1/nodes/pair} (no auth) with
 * {@code {"code", "name", "device": {…hello device…}}}; the hub answers {@code {"nodeToken", "hubName", "wsUrl"}}
 * (optionally {@code "trustedPublishers"}). The code is single-use, so a failed answer is final for that code.
 */
public final class PairingClient {
    private static final MediaType JSON = MediaType.get("application/json; charset=utf-8");

    private final OkHttpClient http;

    public PairingClient(OkHttpClient http) { this.http = http; }

    public static final class PairingException extends Exception {
        public final int httpStatus;
        public PairingException(String msg, int httpStatus) { super(msg); this.httpStatus = httpStatus; }
    }

    /** The hub's answer. {@link #wsUrl} is normalised (a missing one is derived from the hub URL). */
    public static final class Result {
        public final String nodeToken, hubName, wsUrl;
        /**
         * Publisher keys the hub offers. Never trusted as such: only keys whose keyId the pairing payload listed
         * out of band ({@code "publishers"}), or that the user confirms by fingerprint on screen. Never null.
         */
        public final JSONArray trustedPublishers;
        /** The hub still needs an admin to approve this node (it gets no jobs or recipes until then). */
        public final boolean pending;
        Result(String nodeToken, String hubName, String wsUrl, JSONArray trustedPublishers, boolean pending) {
            this.nodeToken = nodeToken; this.hubName = hubName; this.wsUrl = wsUrl; this.trustedPublishers = trustedPublishers; this.pending = pending;
        }
        @Override public String toString() { return "paired with " + hubName + " at " + wsUrl; } // never the token
    }

    public Result pair(PairingPayload p, String name, JSONObject device) throws PairingException {
        String body;
        try { body = new JSONObject().put("code", p.code).put("name", name).put("device", device == null ? new JSONObject() : device).toString(); }
        catch (JSONException e) { throw new IllegalStateException(e); }
        Request req = new Request.Builder().url(p.hub + "/v1/nodes/pair").post(RequestBody.create(body, JSON))
                .header("Accept", "application/json").build();
        int code;
        String text;
        try (Response r = http.newCall(req).execute(); ResponseBody rb = r.body()) {
            code = r.code();
            text = HttpBodies.utf8(rb, HttpBodies.MAX_JSON);
        } catch (IOException e) {
            throw new PairingException("cannot reach " + p.hub + ": " + e.getMessage(), 0);
        }
        JSONObject o;
        try { o = new JSONObject(text); } catch (JSONException e) { o = null; }
        if (code < 200 || code > 299) {
            String msg = o != null && o.optJSONObject("error") != null ? o.optJSONObject("error").optString("message", "") : "";
            String hint = code == 403 || code == 404 || code == 410 ? "the code is unknown, used or expired: create a new one on the hub"
                    : code == 429 ? "too many attempts, wait a minute" : "the hub refused the pairing";
            throw new PairingException(hint + " (HTTP " + code + (msg.isEmpty() ? "" : ": " + msg) + ")", code);
        }
        if (o == null) throw new PairingException("hub answered with something that is not JSON", code);
        return result(o, p, code);
    }

    /** Validates a successful pairing answer (also the device flow's). */
    static Result result(JSONObject o, PairingPayload p, int code) throws PairingException {
        String token = o.optString("nodeToken", "");
        if (token.isEmpty()) throw new PairingException("hub answer has no nodeToken", code);
        String ws = o.optString("wsUrl", "");
        if (ws.isEmpty()) ws = "wss://" + p.hub.substring("https://".length()).replaceAll("/.*$", "") + HubEndpoint.PATH;
        HubEndpoint ep;
        try { ep = HubEndpoint.of(ws, token, p.hubCertSha256); }
        catch (IllegalArgumentException e) { throw new PairingException("hub answer: " + e.getMessage(), code); }
        JSONArray tp = o.optJSONArray("trustedPublishers");
        if (tp == null) tp = o.optJSONArray("publishers");
        return new Result(token, o.optString("hubName", "hub"), ep.url, tp == null ? new JSONArray() : tp, o.optBoolean("pending", false));
    }
}
