// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import dev.kinherd.app.trust.Ed25519;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Objects;

/**
 * Publisher keys the paired hub offered that were not verified out of band and still wait for the person's
 * fingerprint confirmation ({@code TRUST_KEY} prompt), kept across app restarts so an offer is never lost when the
 * process dies or the device is switched off before anyone answers. Never a source of trust: an entry only makes
 * the prompt appear again; trusting still goes through the on-screen confirmation.
 *
 * <p>Stored atomically (write to {@code .tmp}, then rename) in app-private storage:
 * <pre>{"v":1,"hub":"https://hub.example","keys":[{"keyId":"…","publicKey":"&lt;base64&gt;","hub":"https://hub.example",
 *   "offeredAt":1700000000000,"state":"pending"|"ignored"}]}</pre>
 * Tied to the paired hub's pairing origin: offers from another hub replace the store, {@link #bindTo} with another
 * hub (or none: unpaired) empties it. A key answered with Trust, or found trusted by any other path, is removed;
 * Ignore keeps it as {@code ignored} (not offered again automatically, still reviewable in Settings).
 */
public final class OfferedPublisherKeys {
    public static final String FILE = "offered-publisher-keys.json";

    public enum State {
        PENDING, IGNORED;
        String wire() { return name().toLowerCase(Locale.ROOT); }
        static State of(String s) { return "ignored".equals(s) ? IGNORED : PENDING; }
    }

    public static final class Entry {
        public final String keyId, publicKey, hub;
        public final long offeredAt;
        public final State state;
        Entry(String keyId, String publicKey, String hub, long offeredAt, State state) {
            this.keyId = keyId; this.publicKey = publicKey; this.hub = hub; this.offeredAt = offeredAt; this.state = state;
        }
        Entry with(State s) { return new Entry(keyId, publicKey, hub, offeredAt, s); }
        /** {@code {"keyId","publicKey"}}, the shape {@code trustedPublishers} and the prompt take. */
        public JSONObject key() {
            try { return new JSONObject().put("keyId", keyId).put("publicKey", publicKey); }
            catch (JSONException e) { throw new IllegalStateException(e); }
        }
    }

    private final File file;
    private String hub;
    private final LinkedHashMap<String, Entry> keys = new LinkedHashMap<>();

    private OfferedPublisherKeys(File file) { this.file = file; }

    /** Reads the store (missing or unreadable: empty), keeping it only if it belongs to {@code currentHub}. */
    public static OfferedPublisherKeys load(File file, String currentHub) {
        OfferedPublisherKeys s = new OfferedPublisherKeys(file);
        try {
            if (file.isFile()) {
                JSONObject o = new JSONObject(new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8));
                s.hub = HubPin.origin(o.optString("hub", null));
                JSONArray a = o.optJSONArray("keys");
                if (a != null) for (int i = 0; i < a.length(); i++) {
                    JSONObject k = a.optJSONObject(i);
                    Entry e = k == null ? null : entry(k, s.hub, k.optLong("offeredAt", 0), State.of(k.optString("state")));
                    if (e != null) s.keys.put(e.keyId, e);
                }
            }
        } catch (IOException | JSONException | RuntimeException e) {
            s.hub = null;
            s.keys.clear();
        }
        s.bindTo(currentHub);
        return s;
    }

    /** A well-formed key ({@code publicKey} a 32-byte Ed25519 key; the keyId is recomputed from it), else null. */
    private static Entry entry(JSONObject k, String hub, long at, State st) {
        byte[] pk = Ed25519.decode(k.optString("publicKey", null));
        if (pk == null || pk.length != Ed25519.PUBLIC_KEY_SIZE) return null;
        return new Entry(Ed25519.keyId(pk), java.util.Base64.getEncoder().encodeToString(pk), hub, at, st);
    }

    /** The hub the entries belong to; another hub (or null: not paired) empties the store. */
    public synchronized void bindTo(String currentHub) {
        String h = HubPin.origin(currentHub);
        if (Objects.equals(h, hub)) return;
        boolean had = !keys.isEmpty() || file.exists();
        hub = h;
        keys.clear();
        if (had) save();
    }

    /**
     * A pairing with {@code pairHub} offered {@code unconfirmed} keys (pending again, even if ignored before: the person
     * is asked now) and trusted {@code accepted} ones (removed). Another hub than before replaces the whole store.
     */
    public synchronized void offered(String pairHub, JSONArray unconfirmed, JSONArray accepted, long now) {
        String h = HubPin.origin(pairHub);
        if (!Objects.equals(h, hub)) { hub = h; keys.clear(); }
        if (unconfirmed != null) for (int i = 0; i < unconfirmed.length(); i++) {
            JSONObject k = unconfirmed.optJSONObject(i);
            Entry e = k == null ? null : entry(k, hub, now, State.PENDING);
            if (e == null) continue;
            Entry old = keys.get(e.keyId);
            keys.put(e.keyId, old == null ? e : old.with(State.PENDING));
        }
        if (accepted != null) for (int i = 0; i < accepted.length(); i++) {
            JSONObject k = accepted.optJSONObject(i);
            if (k != null) keys.remove(k.optString("keyId", "").toLowerCase(Locale.ROOT));
        }
        save();
    }

    /**
     * The person answered the prompt for {@code keyId}: {@code true} (Trust, after it was written to gateway.conf)
     * removes it, {@code false} (Ignore) marks it ignored, {@code null} (dismissed) leaves it pending.
     */
    public synchronized void answered(String keyId, Boolean trusted) {
        if (trusted == null || keyId == null) return;
        if (trusted) remove(keyId);
        else ignore(keyId);
    }

    public synchronized boolean remove(String keyId) {
        boolean r = keys.remove(norm(keyId)) != null;
        if (r) save();
        return r;
    }

    public synchronized boolean ignore(String keyId) {
        Entry e = keys.get(norm(keyId));
        if (e == null || e.state == State.IGNORED) return false;
        keys.put(e.keyId, e.with(State.IGNORED));
        save();
        return true;
    }

    /** Pairing reset: forgets every offer. */
    public synchronized void clear() {
        hub = null;
        keys.clear();
        save();
    }

    /** Removes keys that are trusted now (by whatever path); returns how many. */
    public synchronized int prune(Collection<String> trustedKeyIds) {
        int n = 0;
        for (String id : trustedKeyIds) if (keys.remove(norm(id)) != null) n++;
        if (n > 0) save();
        return n;
    }

    /** Pending keys to show again: not trusted yet and not already waiting in the prompt queue. */
    public synchronized List<Entry> toReoffer(Collection<String> trustedKeyIds, Collection<String> queuedKeyIds) {
        List<String> skip = new ArrayList<>();
        for (String id : trustedKeyIds) skip.add(norm(id));
        for (String id : queuedKeyIds) skip.add(norm(id));
        List<Entry> out = new ArrayList<>();
        for (Entry e : keys.values()) if (e.state == State.PENDING && !skip.contains(e.keyId)) out.add(e);
        return out;
    }

    public synchronized List<Entry> entries() { return new ArrayList<>(keys.values()); }

    public synchronized int count(State s) {
        int n = 0;
        for (Entry e : keys.values()) if (e.state == s) n++;
        return n;
    }

    public synchronized String hub() { return hub; }

    private static String norm(String keyId) { return keyId == null ? "" : keyId.toLowerCase(Locale.ROOT); }

    private void save() {
        try {
            if (keys.isEmpty() && hub == null) { Files.deleteIfExists(file.toPath()); return; }
            JSONArray a = new JSONArray();
            for (Entry e : keys.values())
                a.put(new JSONObject().put("keyId", e.keyId).put("publicKey", e.publicKey).put("hub", e.hub)
                        .put("offeredAt", e.offeredAt).put("state", e.state.wire()));
            JSONObject o = new JSONObject().put("v", 1).put("keys", a);
            if (hub != null) o.put("hub", hub);
            File dir = file.getAbsoluteFile().getParentFile();
            if (dir != null && !dir.isDirectory()) //noinspection ResultOfMethodCallIgnored
                dir.mkdirs();
            File tmp = new File(file.getPath() + ".tmp");
            Files.write(tmp.toPath(), o.toString(2).getBytes(StandardCharsets.UTF_8));
            Files.move(tmp.toPath(), file.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
        } catch (IOException | JSONException ignored) {
            // best effort: the offer is still kept in memory for this process
        }
    }
}
