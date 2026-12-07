// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import org.json.JSONException;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.util.Base64;
import java.util.function.LongSupplier;

/**
 * The node's end-to-end sealing state (docs/E2E.md): the device signer clients pin, an X25519 job key held in memory
 * only (a fresh one at every app start, rotated after {@link #ROTATE_EVERY}; the previous one keeps opening requests
 * until it expires), the signed bundle for hello, and the replay guard. {@link #serve} opens a sealed job, runs the
 * inner body through the normal path and seals the answer; nothing about the content is logged.
 */
public final class NodeSealing implements Sealing.KeyRing {
    public static final long LIFETIME = 8L * 86400, ROTATE_EVERY = 7L * 86400;

    private final Sealing.DeviceSigner device;
    private final LongSupplier nowSec;
    private final Sealing.ReplayGuard replay;
    private byte[] curSk, prevSk;
    private long curIat, curExp, prevExp;
    private JSONObject bundle;
    private volatile BuyerKeys buyers;

    public NodeSealing(Sealing.DeviceSigner device, LongSupplier nowSec) throws GeneralSecurityException {
        this(device, nowSec, () -> System.nanoTime() / 1_000_000L);
    }

    /**
     * @param nowSec    the wall clock in Unix seconds (freshness, job key times)
     * @param elapsedMs a monotonic clock in ms for the replay guard's expiry (on Android: SystemClock.elapsedRealtime,
     *                  which also counts deep sleep)
     */
    public NodeSealing(Sealing.DeviceSigner device, LongSupplier nowSec, LongSupplier elapsedMs) throws GeneralSecurityException {
        this.device = device;
        this.nowSec = nowSec;
        this.replay = new Sealing.ReplayGuard(0, elapsedMs);
        newKey();
    }

    private void newKey() throws GeneralSecurityException {
        curSk = Sealing.newX25519Key();
        curIat = nowSec.getAsLong();
        curExp = curIat + LIFETIME;
        bundle = Sealing.signJobKey(Sealing.x25519Public(curSk), device, curIat, curExp);
    }

    /**
     * Turns on per-buyer keys (docs/E2E.md §3, "Per-buyer keys"): the hello then lists {@code per-buyer-keys}, the
     * hub's {@code jobKeyFor} is answered by {@code b}, and a sealed run that names a buyer opens with that buyer's
     * keys only. Null (the default) keeps them off.
     */
    public void setBuyerKeys(BuyerKeys b) { buyers = b; }

    /** The per-buyer keys, or null when off. */
    public BuyerKeys buyerKeys() { return buyers; }

    /** The signed job key for hello ({@code "jobKey"}). */
    public synchronized JSONObject bundle() { return bundle; }

    /** Rotates when the job key is a week old; returns the new bundle to send in a heartbeat, or null. */
    public synchronized JSONObject rotateIfDue() {
        if (nowSec.getAsLong() - curIat < ROTATE_EVERY) return null;
        byte[] oldSk = curSk;
        long oldExp = curExp;
        try {
            newKey();
        } catch (GeneralSecurityException e) {
            return null; // keep the current key; it still has a day left
        }
        prevSk = oldSk;
        prevExp = oldExp;
        return bundle;
    }

    /**
     * The bundle for a heartbeat: rotated when due, and repeated every time (the hub ignores an unchanged kid), so a
     * rotation announced in a heartbeat that got lost is simply sent again.
     */
    public synchronized JSONObject heartbeatBundle() {
        rotateIfDue();
        return bundle;
    }

    private String proof, proofKid, proofState = "";
    private boolean proofRetried;

    /**
     * Starts the proof for a new connection: the {@code jobKeyProof} frame answering the welcome's hub name and
     * sealingNonce for the current bundle (null on failure, then the state says so). The state becomes "pending proof"
     * until the hub's {@code jobKeyStatus} arrives.
     */
    public synchronized String startProof(String hub, String nonce) {
        proof = null;
        proofRetried = false;
        try {
            proofKid = bundle.getString("kid");
            proof = new JSONObject().put("type", "jobKeyProof").put("kid", proofKid)
                    .put("sig", Base64.getEncoder().encodeToString(device.sign(Sealing.proofMessage(hub, nonce, proofKid)))).toString();
            proofState = "pending proof";
        } catch (GeneralSecurityException | JSONException e) {
            proofState = "proof failed: " + e.getMessage();
        }
        return proof;
    }

    /** The hub's answer ({@code jobKeyStatus}); returns a line for the log. */
    public synchronized String proofStatus(String kid, String status, String reason) {
        if (proof == null || !kid.equals(proofKid)) return null;
        if ("active".equals(status)) {
            proofState = "active";
            return "sealing: job key " + kid + " active on the hub";
        }
        proofState = "refused: " + reason;
        return "sealing: the hub refused the job key proof (" + reason + ")" + (proofRetried ? "" : "; retrying once");
    }

    /** The proof to send once more with the next heartbeat when it was refused or not answered, else null. */
    public synchronized String retryProof() {
        if (proof == null || "active".equals(proofState) || proofRetried) return null;
        proofRetried = true;
        return proof;
    }

    /** "pending proof", "active", "refused: …", or "" before any connection. */
    public synchronized String proofState() { return proofState; }

    /** "Keystore" for the hardware-backed es256 device key, "software" for the Ed25519 fallback. */
    public String mode() { return "es256".equals(device.alg()) ? "Keystore" : "software"; }

    /** The device key's full fingerprint (what clients pin). */
    public String fingerprint() { return Sealing.hex(Sealing.sha256(device.publicKey())); }

    /** The 20-hex form for the status screen. */
    public String shortFingerprint() { return Sealing.shortFingerprint(fingerprint()); }

    @Override public synchronized byte[] jobPrivate(String kid) {
        long now = nowSec.getAsLong();
        if (now < curExp && kid.equals(Sealing.keyId(Sealing.x25519Public(curSk)))) return curSk;
        if (prevSk != null && now < prevExp && kid.equals(Sealing.keyId(Sealing.x25519Public(prevSk)))) return prevSk;
        return null;
    }

    /**
     * A job's HTTP-style answer (status, JSON body, Retry-After seconds) and the token usage the node reports in the
     * clear outside the ciphertext ({@code input_tokens} / {@code output_tokens}, or null; docs/E2E.md §6).
     */
    public static final class Result {
        public final int status, retryAfter;
        public final String json;
        public final org.json.JSONObject usage;
        public Result(int status, String json, int retryAfter) { this(status, json, retryAfter, null); }
        public Result(int status, String json, int retryAfter, org.json.JSONObject usage) {
            this.status = status; this.json = json; this.retryAfter = retryAfter; this.usage = usage;
        }
    }

    /** Runs the opened body through the node's normal path. */
    public interface Inner { Result run(String contentType, byte[] body); }

    /**
     * Opens a sealed job bound to {@code node} (the hub's name for this node), {@code model} and {@code jti} (direct
     * calls; "" on the relay), checks freshness and replay, runs it and seals the answer: {@code {"sealed": …}}, plus
     * {@code error.code} (message "sealed") for a non-200 status. Envelope problems are plain errors.
     */
    public Result serve(String node, String model, String jti, byte[] env, Inner inner) { return serve(this, node, model, jti, env, inner); }

    /**
     * {@link #serve} for a relay run sealed to buyer pseudonym {@code buyer}'s per-buyer keys and bound to
     * {@code alias} only; job_key_unknown when per-buyer keys are off or the run names no alias.
     */
    public Result serveBuyer(String buyer, String alias, String model, byte[] env, Inner inner) {
        BuyerKeys b = buyers;
        if (b == null || alias == null || alias.isEmpty()) return new Result(409, error("job_key_unknown", "no per-buyer job key for this run"), 0);
        return serve(b.ring(buyer), alias, model, "", env, inner);
    }

    private Result serve(Sealing.KeyRing keys, String node, String model, String jti, byte[] env, Inner inner) {
        Sealing.Request req;
        try {
            req = Sealing.openRequest(keys, new Sealing.Binding(node == null ? "" : node, model, jti), env);
            replay.check(req, nowSec.getAsLong());
        } catch (Sealing.SealingException e) {
            return new Result(e.status(), error(e.code, e.getMessage()), "busy".equals(e.code) ? 1 : 0);
        }
        Result r = inner.run(req.contentType, req.body);
        String out = r.json == null ? error("internal", "job failed on the node") : withoutServedBy(r.json);
        try {
            byte[] renv = req.sealResponse("application/json", out.getBytes(StandardCharsets.UTF_8));
            JSONObject ans = new JSONObject().put("sealed", Base64.getEncoder().encodeToString(renv));
            if (r.status != 200) {
                JSONObject e = null;
                try { e = new JSONObject(out).optJSONObject("error"); } catch (JSONException ignored) { }
                String code = e == null ? "" : e.optString("code", "");
                ans.put("error", new JSONObject().put("code", code.isEmpty() ? "internal" : code).put("message", "sealed"));
            }
            return new Result(r.status, ans.toString(), r.retryAfter, r.usage); // token counts only, never content
        } catch (Sealing.SealingException | JSONException e) {
            return new Result(500, error("internal", "sealing the answer failed"), 0);
        }
    }

    /**
     * The inner answer without {@code servedBy}: a sealed result may reach a buyer from another account, and the hub
     * cannot rewrite what is sealed, so the node's registered name (account handle and device) never goes inside it.
     * The hub reports which device served a job outside the envelope, as it sees fit for that client.
     */
    static String withoutServedBy(String json) {
        try {
            JSONObject o = new JSONObject(json);
            if (o.remove("servedBy") == null) return json;
            return o.toString();
        } catch (JSONException e) {
            return json;
        }
    }

    public static String error(String code, String message) {
        try {
            return new JSONObject().put("error", new JSONObject().put("code", code).put("message", message)).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
