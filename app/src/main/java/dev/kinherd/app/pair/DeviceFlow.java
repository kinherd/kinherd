// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.function.LongSupplier;

import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;

import dev.kinherd.app.net.HttpBodies;

/**
 * Pairing for devices without a usable screen or keyboard: the hub's device authorization flow (RFC 8628 style).
 * {@code POST {hub}/v1/nodes/pair/device {"name","device"}} → {@code {deviceCode, userCode, verificationUrl,
 * interval, expiresIn}}; the node shows / logs the {@code userCode} and polls
 * {@code POST {hub}/v1/nodes/pair/device/token {"deviceCode"}} every {@code interval} seconds until an admin approves
 * it in the hub dashboard (200, the same answer as {@code /v1/nodes/pair}). {@code authorization_pending} keeps
 * polling, {@code slow_down} adds 5 s to the interval, {@code access_denied} and {@code expired_token} end it, as
 * does reaching {@code expiresIn}. Network errors are retried until then.
 */
public final class DeviceFlow {
    private static final MediaType JSON = MediaType.get("application/json; charset=utf-8");
    public static final int DEFAULT_INTERVAL = 5, DEFAULT_EXPIRES = 600, SLOW_DOWN_STEP = 5;

    /** Waits between polls; tests pass a recording fake. */
    public interface Sleeper { void sleep(long ms) throws InterruptedException; }

    /** Progress for logs, the notification and pairing-status.json. */
    public interface Listener {
        void started(Authorization a);
        void polling(Authorization a, int intervalSec);
    }

    public static final class Authorization {
        public final String deviceCode, userCode, verificationUrl, verificationUrlComplete;
        public final int interval, expiresIn;
        Authorization(String deviceCode, String userCode, String verificationUrl, String verificationUrlComplete, int interval, int expiresIn) {
            this.deviceCode = deviceCode; this.userCode = userCode; this.verificationUrl = verificationUrl;
            this.verificationUrlComplete = verificationUrlComplete; this.interval = interval; this.expiresIn = expiresIn;
        }
        @Override public String toString() { return "user code " + userCode + " at " + verificationUrl; } // never the device code
    }

    private final OkHttpClient http;
    private final Sleeper sleeper;
    private final LongSupplier clock;

    public DeviceFlow(OkHttpClient http, Sleeper sleeper, LongSupplier clockMs) { this.http = http; this.sleeper = sleeper; this.clock = clockMs; }

    private static final class Answer {
        final int code;
        final JSONObject body;
        Answer(int code, JSONObject body) { this.code = code; this.body = body; }
        /** The error code: {"error":"x"} (RFC 8628) or {"error":{"code":"x"}} (the hub's error schema). */
        String error() {
            if (body == null) return "";
            JSONObject e = body.optJSONObject("error");
            return e != null ? e.optString("code", "") : body.optString("error", "");
        }
        String message() {
            JSONObject e = body == null ? null : body.optJSONObject("error");
            return e != null ? e.optString("message", "") : body == null ? "" : body.optString("error_description", "");
        }
    }

    private Answer post(String url, JSONObject body) throws IOException {
        Request req = new Request.Builder().url(url).post(RequestBody.create(body.toString(), JSON)).header("Accept", "application/json").build();
        try (Response r = http.newCall(req).execute(); ResponseBody rb = r.body()) {
            String t = HttpBodies.utf8(rb, HttpBodies.MAX_JSON);
            JSONObject o;
            try { o = new JSONObject(t); } catch (JSONException e) { o = null; }
            return new Answer(r.code(), o);
        }
    }

    public Authorization start(PairingPayload p, String name, JSONObject device) throws PairingClient.PairingException {
        Answer a;
        try { a = post(p.hub + "/v1/nodes/pair/device", new JSONObject().put("name", name).put("device", device == null ? new JSONObject() : device)); }
        catch (IOException e) { throw new PairingClient.PairingException("cannot reach " + p.hub + ": " + e.getMessage(), 0); }
        catch (JSONException e) { throw new IllegalStateException(e); }
        if (a.code != 200 && a.code != 201)
            throw new PairingClient.PairingException("the hub refused the device authorization (HTTP " + a.code + (a.message().isEmpty() ? "" : ": " + a.message()) + ")", a.code);
        String dc = a.body == null ? "" : a.body.optString("deviceCode", ""), uc = a.body == null ? "" : a.body.optString("userCode", "");
        if (dc.isEmpty() || uc.isEmpty()) throw new PairingClient.PairingException("hub answer has no deviceCode / userCode", a.code);
        int interval = a.body.optInt("interval", DEFAULT_INTERVAL), expires = a.body.optInt("expiresIn", DEFAULT_EXPIRES);
        return new Authorization(dc, uc, a.body.optString("verificationUrl", p.hub), a.body.optString("verificationUrlComplete", ""),
                Math.max(1, Math.min(60, interval)), Math.max(10, Math.min(3600, expires)));
    }

    /** Polls until approved (returns the pairing result) or denied / expired (throws). */
    public PairingClient.Result poll(PairingPayload p, Authorization auth, Listener l) throws PairingClient.PairingException, InterruptedException {
        long deadline = clock.getAsLong() + auth.expiresIn * 1000L;
        int interval = auth.interval;
        while (true) {
            if (l != null) l.polling(auth, interval);
            sleeper.sleep(interval * 1000L);
            if (clock.getAsLong() >= deadline) throw new PairingClient.PairingException("the authorization expired before an admin approved it; start again", 0);
            Answer a;
            try { a = post(p.hub + "/v1/nodes/pair/device/token", new JSONObject().put("deviceCode", auth.deviceCode)); }
            catch (IOException e) { continue; } // network blip: keep trying until the deadline
            catch (JSONException e) { throw new IllegalStateException(e); }
            if (a.code == 200 || a.code == 201) {
                if (a.body == null) throw new PairingClient.PairingException("hub answered with something that is not JSON", a.code);
                return PairingClient.result(a.body, p, a.code);
            }
            switch (a.error()) {
                case "authorization_pending": continue;
                case "slow_down": interval = Math.min(60, interval + SLOW_DOWN_STEP); continue;
                // the hub's own words when it gives them (an account at its device limit used to answer access_denied)
                case "device_limit": throw new PairingClient.PairingException("device_limit: " + (a.message().isEmpty()
                        ? "this account has reached its device limit" : a.message()), a.code);
                case "access_denied": throw new PairingClient.PairingException(a.message().isEmpty()
                        ? "this device was denied on the hub" : "denied: " + a.message(), a.code);
                case "expired_token": throw new PairingClient.PairingException("the authorization expired or was already used; start again", a.code);
                default:
                    if (a.code >= 500 || a.code == 429) continue; // hub trouble or rate limit: keep polling
                    throw new PairingClient.PairingException("the hub refused the authorization (HTTP " + a.code + (a.message().isEmpty() ? "" : ": " + a.message()) + ")", a.code);
            }
        }
    }
}
