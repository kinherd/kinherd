// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;

/**
 * How long local bearer tokens work on a node paired with a hub (docs/REVOCATION.md, *Local access*). The LAN API's
 * tokens (gateway.conf {@code "tokens"}, and the per-start {@link CallbackToken}) are local secrets the hub cannot
 * see or revoke one by one. So in node mode they work only while the hub vouches for this node: every accepted
 * contact (a welcome on the hub link, a 200 from {@code GET /v1/revocations}, a node registration) renews the lease
 * for {@code localTokenHours} (default 24 h); a refused one (HTTP 401/403, close 4401: the hub revoked or unpaired
 * this node) ends it at once. A node the hub switches off therefore stops serving its LAN clients within one check
 * (at most 15 minutes), and a node cut off from its hub stops after the lease runs out. The state is kept in
 * app-internal {@code hub-lease.json}, so a restart without the network keeps what is left and never starts over.
 * Thread-safe.
 */
public final class HubLease {
    public static final long DEFAULT_MS = 24 * 3600_000L;

    private final File file;
    private final long validMs;
    private final String pairing;
    private long confirmedAtMs;
    private boolean revoked;

    public HubLease(File file, long validMs) { this(file, validMs, ""); }

    /** {@code pairing}: the hub and pairing it belongs to; a lease from another pairing does not count. */
    public HubLease(File file, long validMs, String pairing) {
        this.file = file;
        this.validMs = validMs > 0 ? validMs : DEFAULT_MS;
        this.pairing = pairing == null ? "" : pairing;
        if (file != null && file.isFile()) {
            try {
                JSONObject o = new JSONObject(new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8));
                if (!this.pairing.equals(o.optString("pairing", ""))) return; // a new pairing starts without a lease
                confirmedAtMs = o.optLong("confirmedAtMs", 0);
                revoked = o.optBoolean("revoked", false);
            } catch (IOException | JSONException e) {
                confirmedAtMs = 0; // fail closed: no lease until the hub confirms again
            }
        }
    }

    /** The hub accepted this node now. */
    public synchronized void confirm(long nowMs) {
        if (!revoked && nowMs >= confirmedAtMs && nowMs - confirmedAtMs < 60_000) return; // at most one write a minute
        confirmedAtMs = nowMs;
        revoked = false;
        save();
    }

    /** The hub refused this node's key: local tokens stop at once. */
    public synchronized void revoke() {
        if (revoked) return;
        revoked = true;
        save();
    }

    /** When the lease ends (epoch ms); 0 when there is none (revoked, or never confirmed). */
    public synchronized long untilMs() { return revoked || confirmedAtMs == 0 ? 0 : confirmedAtMs + validMs; }

    /** Why local tokens are refused at {@code nowMs}, or null while the lease holds. */
    public synchronized String refused(long nowMs) {
        if (revoked) return "the hub no longer accepts this node (revoked or unpaired): local tokens are off";
        if (confirmedAtMs == 0) return "local tokens work once the hub has confirmed this node";
        if (confirmedAtMs > nowMs + 5 * 60_000) return "the hub's last confirmation is in the future (check the clock): local tokens are off";
        if (nowMs >= confirmedAtMs + validMs) return "the hub has not confirmed this node for " + TokenStore.human(nowMs - confirmedAtMs) + ": local tokens expired";
        return null;
    }

    private void save() {
        if (file == null) return;
        try {
            File tmp = new File(file.getPath() + ".tmp");
            Files.write(tmp.toPath(), new JSONObject().put("pairing", pairing).put("confirmedAtMs", confirmedAtMs).put("revoked", revoked).toString().getBytes(StandardCharsets.UTF_8));
            Files.move(tmp.toPath(), file.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
        } catch (IOException | JSONException ignored) {
            // in memory for this process
        }
    }
}
