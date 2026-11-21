// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import dev.kinherd.app.sched.Clock;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;

/**
 * Usage of direct (ticketed) runs, reported to the hub over the WebSocket hub link as
 * {@code {"type":"directUsage","items":[{"jti","seq","sub","model","status","ms","bytes","at","ip"?,"receipt"?,"bodySha256"?}]}}
 * ({@code seq}: which use of the ticket, 1..uses, so the hub dedupes per (jti, seq); {@code at}: Unix seconds;
 * {@code ip}: the client's LAN address as the node saw it). Items are batched: a frame goes out when {@link #BATCH} items are waiting, and {@link #tick} (every
 * {@link #FLUSH_MS}) sends whatever is left. Unsent items are persisted to {@code store} after every change, so a
 * restart or a hub outage loses nothing (at most {@link #MAX_PENDING}; the oldest are dropped beyond that).
 * Thread-safe.
 */
public final class DirectUsage {
    public static final int BATCH = 50, MAX_PENDING = 5_000;
    public static final long FLUSH_MS = 10_000;

    /** Sends one frame on the hub link; false when there is no welcomed connection (the items stay queued). */
    public interface Sender { boolean send(String frame); }

    private final File store;
    private final Clock clock;
    private volatile Sender sender;
    private final List<JSONObject> pending = new ArrayList<>(); // guarded by this
    private String lastError;
    /** Direct runs recorded since this instance started (for the dashboard), and those answered 2xx. */
    private long served, servedOk; // guarded by this

    public DirectUsage(File store, Clock clock) {
        this.store = store; this.clock = clock;
        load();
    }

    public void setSender(Sender s) { sender = s; }

    /** Records one direct run. */
    public void record(String jti, String sub, String model, int status, long ms, long bytes, String ip) {
        record(jti, 1, sub, model, status, ms, bytes, ip);
    }

    /** As above for use {@code seq} of a multi-use ticket. */
    public void record(String jti, int seq, String sub, String model, int status, long ms, long bytes, String ip) {
        record(jti, seq, sub, model, status, ms, bytes, ip, null, null);
    }

    /**
     * As above with the client's {@code X-Use-Receipt} header verbatim ({@code receipt}, null when it sent none) and
     * the lower-case hex SHA-256 of the body the node received ({@code bodySha256}, null when no body was read).
     */
    public void record(String jti, int seq, String sub, String model, int status, long ms, long bytes, String ip, String receipt,
                       String bodySha256) {
        JSONObject item;
        try {
            item = new JSONObject().put("jti", jti).put("seq", seq).put("sub", sub).put("model", model).put("status", status).put("ms", ms)
                    .put("bytes", bytes).put("at", clock.nowMs() / 1000);
            if (ip != null && !ip.isEmpty()) item.put("ip", ip);
            if (receipt != null && !receipt.isEmpty()) item.put("receipt", receipt.length() > 256 ? receipt.substring(0, 256) : receipt);
            if (bodySha256 != null) item.put("bodySha256", bodySha256);
        } catch (JSONException e) { throw new IllegalStateException(e); }
        boolean full;
        synchronized (this) {
            served++;
            if (status >= 200 && status < 300) servedOk++;
            pending.add(item);
            while (pending.size() > MAX_PENDING) pending.remove(0);
            full = pending.size() >= BATCH;
            if (!full) persist();
        }
        if (full) flush();
    }

    /** Periodic flush (call every {@link #FLUSH_MS}). */
    public void tick() { flush(); }

    /** Sends every waiting item in frames of at most {@link #BATCH}; stops at the first refused frame. */
    public synchronized void flush() {
        Sender s = sender;
        boolean changed = false;
        while (!pending.isEmpty() && s != null) {
            int n = Math.min(BATCH, pending.size());
            JSONArray items = new JSONArray();
            for (int i = 0; i < n; i++) items.put(pending.get(i));
            String frame;
            try { frame = new JSONObject().put("type", "directUsage").put("items", items).toString(); }
            catch (JSONException e) { throw new IllegalStateException(e); }
            boolean ok;
            try { ok = s.send(frame); } catch (RuntimeException e) { ok = false; }
            if (!ok) break;
            pending.subList(0, n).clear();
            changed = true;
        }
        if (changed || pending.size() >= BATCH) persist();
    }

    public synchronized int pending() { return pending.size(); }

    /** Direct runs recorded since start (any status); read-only, for the dashboard. */
    public synchronized long served() { return served; }

    /** Of those, the ones answered with a 2xx status. */
    public synchronized long servedOk() { return servedOk; }

    public synchronized String lastError() { return lastError; }

    /** Lock held. */
    private void persist() {
        if (store == null) return;
        JSONArray a = new JSONArray();
        for (JSONObject o : pending) a.put(o);
        File tmp = new File(store.getPath() + ".tmp");
        try {
            File dir = store.getParentFile();
            if (dir != null && !dir.isDirectory() && !dir.mkdirs()) throw new IOException("cannot create " + dir);
            try (FileOutputStream out = new FileOutputStream(tmp)) {
                out.write(a.toString().getBytes(StandardCharsets.UTF_8));
                out.getFD().sync();
            }
            if (!tmp.renameTo(store)) throw new IOException("cannot replace " + store.getName());
            lastError = null;
        } catch (IOException e) {
            lastError = "usage not saved: " + e.getMessage();
        }
    }

    private void load() {
        if (store == null || !store.isFile()) return;
        try {
            JSONArray a = new JSONArray(new String(Files.readAllBytes(store.toPath()), StandardCharsets.UTF_8));
            synchronized (this) {
                for (int i = 0; i < a.length(); i++) {
                    JSONObject o = a.optJSONObject(i);
                    if (o != null && o.has("jti")) pending.add(o);
                }
                while (pending.size() > MAX_PENDING) pending.remove(0);
            }
        } catch (IOException | JSONException e) {
            lastError = "saved usage unreadable, dropped: " + e.getMessage();
        }
    }
}
