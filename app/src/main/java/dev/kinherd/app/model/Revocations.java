// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import dev.kinherd.app.trust.RevocationList;
import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.time.Duration;
import java.time.Instant;

/**
 * The node's signed revocation list (docs/REVOCATION.md), in app-internal {@code revocations.json}, kept per hub
 * (a node paired with another hub starts over: that hub has its own serials). Thread-safe; lives for the process.
 *
 * <p>A list is taken only when a trusted publisher key signed it, it is not expired, and its serial is not below the
 * stored one: the serial never goes back. The same list again only confirms it ({@code checkedAt}).
 *
 * <p>Max age: once the node holds a list, or the hub said it publishes lists, jobs for other owners are refused
 * while the list is missing, expired, no longer signed by a trusted key or not confirmed by the hub for longer than
 * the max age (default 24 h). Own-owner jobs keep running. Before any of that, nothing changes.
 */
public final class Revocations {
    public static final long DEFAULT_MAX_AGE_MS = 24 * 3600_000L, DEFAULT_FETCH_MS = 15 * 60_000L;

    private final File file;
    private String hub = "";
    private RevocationList list;
    private long checkedAtMs;
    private long serial; // the highest serial taken; kept even when the stored list no longer parses
    private boolean hubPublishes;
    /** Largest serial jump from the held list (docs/REVOCATION.md); without a list any serial is taken. */
    public static final long MAX_STEP = 1000, CLOCK_SKEW_MS = 5 * 60_000L;

    /** What {@link #accept} did. */
    public static final class Outcome {
        /** What the list revokes changed: the core must apply it (a newer serial with the same entries only confirms). */
        public final boolean changed;
        public final String error, log;
        Outcome(boolean changed, String error, String log) { this.changed = changed; this.error = error; this.log = log; }
    }

    private static final java.util.Map<String, Revocations> SHARED = new java.util.HashMap<>();

    /** The one store for {@code file} in this process (the core and the frame handler share it), for {@code hub}. */
    public static Revocations shared(File file, String hub) {
        Revocations r;
        synchronized (SHARED) { r = SHARED.computeIfAbsent(file.getAbsolutePath(), k -> new Revocations(file, hub)); }
        r.forHub(hub);
        return r;
    }

    public Revocations(File file, String hub) {
        this.file = file;
        load(hub == null ? "" : hub);
    }

    private void load(String forHub) {
        hub = forHub;
        if (file == null || !file.isFile()) return;
        try {
            JSONObject o = new JSONObject(new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8));
            if (!forHub.equals(o.optString("hub", ""))) return; // another pairing
            hubPublishes = o.optBoolean("hubPublishes", false);
            serial = o.optLong("serial", 0);
            String text = o.optString("list", "");
            if (!text.isEmpty()) {
                list = RevocationList.parse(text);
                checkedAtMs = o.optLong("checkedAtMs", 0);
            }
        } catch (IOException | JSONException | RevocationList.RefusedException e) {
            hubPublishes = true; // fail closed: the rule applies until the hub sends its list again; the serial stays
            list = null;
        }
        if (list != null) serial = Math.max(serial, list.serial);
    }

    /** The hub this store belongs to changed (a new pairing): start over. */
    public synchronized void forHub(String newHub) {
        String h = newHub == null ? "" : newHub;
        if (h.equals(hub)) return;
        hub = h; list = null; checkedAtMs = 0; serial = 0; hubPublishes = false;
        save();
    }

    public synchronized RevocationList list() { return list; }

    /** The hub publishes lists (welcome {@code "revocations"}, or GET /v1/revocations): never unset for this hub. */
    public synchronized boolean setHubPublishes() {
        if (hubPublishes) return false;
        hubPublishes = true;
        save();
        return true;
    }

    /** Takes a list from the hub (canonical or not); null or "null" is nothing. */
    public synchronized Outcome accept(String text, TrustedPublishers trusted, long nowMs) {
        if (text == null || text.trim().isEmpty() || "null".equals(text.trim())) return new Outcome(false, null, null);
        RevocationList l;
        String kid;
        try {
            l = RevocationList.parse(text);
            kid = l.check(trusted, nowMs);
        } catch (RevocationList.RefusedException e) {
            return new Outcome(false, e.code + ": " + e.getMessage(), null);
        }
        if (serial > 0 && l.serial > serial + MAX_STEP)
            return new Outcome(false, "invalid: serial " + l.serial + " jumps more than " + MAX_STEP + " above " + serial, null);
        if (l.serial < serial)
            return new Outcome(false, "stale: serial " + l.serial + ", this device has " + serial, null);
        if (list != null && l.serial == list.serial) {
            if (!list.canonical().equals(l.canonical())) return new Outcome(false, "stale: a different list with serial " + l.serial, null);
            checkedAtMs = nowMs; // confirmed
            save();
            return new Outcome(false, null, null);
        }
        boolean same = list != null && entries(list).equals(entries(l));
        list = l; serial = l.serial; checkedAtMs = nowMs; hubPublishes = true;
        save();
        return new Outcome(!same, null, "revocation list serial " + l.serial + " applied: signed by " + kid + ", " + l.packages.size()
                + " package(s), " + l.recipes.size() + " recipe(s), until " + Instant.ofEpochMilli(l.notAfterMs));
    }

    /** Whether the hub said it publishes lists. */
    public synchronized boolean hubPublishes() { return hubPublishes; }

    /**
     * A {@code GET /v1/revocations} answer. 200 renews the local token lease and takes the list. 401 (the node key is
     * refused) ends the lease. 403 ends it only when the hub said it publishes lists; from a hub that never did, 403
     * and 404 mean it has no revocation lists (an older hub refuses the path for node keys), and nothing changes.
     */
    public Outcome answer(int status, String body, dev.kinherd.app.security.HubLease lease, TrustedPublishers trusted, long nowMs) {
        if (status == 401 || (status == 403 && hubPublishes())) {
            if (lease != null) lease.revoke();
            return new Outcome(false, "the hub refused this node (HTTP " + status + ")", null);
        }
        if (status != 200 || body == null) return new Outcome(false, null, null); // 403/404: no list support; else offline
        if (lease != null) lease.confirm(nowMs);
        try {
            JSONObject o = new JSONObject(body);
            if (o.optBoolean("published", false)) setHubPublishes();
            Object list = o.opt("list");
            return accept(list == null || list == JSONObject.NULL ? null : list.toString(), trusted, nowMs);
        } catch (JSONException e) {
            return new Outcome(false, "bad answer: " + e.getMessage(), null);
        }
    }

    /** The entries of a list, to tell whether a new serial changed anything. */
    private static String entries(RevocationList l) {
        StringBuilder b = new StringBuilder();
        for (RevocationList.Package p : l.packages) b.append('p').append(p.id).append('@').append(p.version).append('#').append(p.manifestSha256).append('\n');
        for (RevocationList.Recipe r : l.recipes) b.append('r').append(r.id).append('@').append(r.version).append('\n');
        return b.toString();
    }

    /** Whether the rule applies at all (a list is held, or the hub publishes lists). */
    public synchronized boolean active() { return list != null || serial > 0 || hubPublishes; }

    /** Why jobs for other owners are refused now, or null when they are not. */
    public synchronized String otherOwnersRefused(TrustedPublishers trusted, long nowMs, long maxAgeMs) {
        if (!active()) return null;
        if (list == null) return "no revocation list from the hub yet";
        try { list.verify(trusted); }
        catch (RevocationList.RefusedException e) { return "revocation list serial " + list.serial + " is not signed by a publisher key this device trusts now"; }
        if (list.expired(nowMs)) return "revocation list serial " + list.serial + " expired at " + Instant.ofEpochMilli(list.notAfterMs);
        if (checkedAtMs > nowMs + CLOCK_SKEW_MS) return "revocation list serial " + list.serial + " was confirmed in the future (check the clock)";
        long age = nowMs - checkedAtMs, max = maxAgeMs > 0 ? maxAgeMs : DEFAULT_MAX_AGE_MS;
        if (age > max) return "revocation list serial " + list.serial + " not confirmed by the hub for " + Duration.ofMillis(age).toMinutes() / 60 + " h (max age " + max / 3600_000 + " h)";
        return null;
    }

    /** Whether the list names this model. */
    public synchronized boolean revoked(String id, String version, String manifestSha256) {
        return list != null && list.packageRevoked(id, version, manifestSha256);
    }

    /** A line for the status screen, or null before the rule applies. */
    public synchronized String status(TrustedPublishers trusted, long nowMs, long maxAgeMs) {
        if (!active()) return null;
        String why = otherOwnersRefused(trusted, nowMs, maxAgeMs);
        String head = list == null ? "Revocation list: none yet (the hub publishes lists)"
                : "Revocation list: serial " + list.serial + ", until " + Instant.ofEpochMilli(list.notAfterMs) + ", confirmed " + Instant.ofEpochMilli(checkedAtMs);
        return why == null ? head : head + ". Jobs of other owners are refused: " + why + " (your own jobs still run).";
    }

    /** Tests: the time of the last confirmation. */
    synchronized void checkedAt(long ms) { checkedAtMs = ms; }

    private void save() {
        if (file == null) return;
        try {
            JSONObject o = new JSONObject().put("hub", hub).put("hubPublishes", hubPublishes);
            o.put("serial", serial);
            if (list != null) o.put("list", list.canonical()).put("checkedAtMs", checkedAtMs);
            File dir = file.getAbsoluteFile().getParentFile();
            if (dir != null && !dir.isDirectory()) //noinspection ResultOfMethodCallIgnored
                dir.mkdirs();
            File tmp = new File(file.getPath() + ".tmp");
            Files.write(tmp.toPath(), o.toString(2).getBytes(StandardCharsets.UTF_8));
            Files.move(tmp.toPath(), file.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
        } catch (IOException | JSONException ignored) {
            // kept in memory for this process; the serial check still holds until a restart
        }
    }
}
