// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.audit;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.time.Instant;

/**
 * Request audit trail as JSON Lines ({@code audit.jsonl}), one object per request:
 * {@code {"time","client","ip","method","endpoint","model","status","ms","bytes"}}, plus {@code "peer"} for requests
 * forwarded to another gateway. Rotated to {@code audit.jsonl.1}
 * when it exceeds {@code maxBytes}. Never receives tokens or image data: callers pass only these fields.
 */
public final class AuditLog {
    /** One audited request. {@code client} / {@code model} may be null. */
    public static final class Entry {
        public final String client, ip, method, endpoint, model;
        /** Peer gateway the request was forwarded to, or null when served locally. */
        public final String peer;
        public final int status;
        public final long ms, bytes;

        public Entry(String client, String ip, String method, String endpoint, String model, int status, long ms, long bytes) {
            this(client, ip, method, endpoint, model, status, ms, bytes, null);
        }

        public Entry(String client, String ip, String method, String endpoint, String model, int status, long ms, long bytes, String peer) {
            this.client = client; this.ip = ip; this.method = method; this.endpoint = endpoint; this.model = model;
            this.status = status; this.ms = ms; this.bytes = bytes; this.peer = peer;
        }
    }

    /** Where entries go; the API depends on this, so tests can capture entries. */
    public interface Sink {
        void record(Entry e);
    }

    private AuditLog() {}

    /** File-backed, size-rotated sink. */
    public static Sink file(File dir, long maxBytes) {
        File f = new File(dir, "audit.jsonl");
        return new Sink() {
            @Override public synchronized void record(Entry e) {
                try {
                    if (f.length() > maxBytes) {
                        File old = new File(f.getPath() + ".1");
                        if (old.exists() && !old.delete()) return;
                        if (!f.renameTo(old)) return;
                    }
                    try (OutputStream out = new FileOutputStream(f, true)) {
                        out.write((toJson(e, Instant.now()) + "\n").getBytes(StandardCharsets.UTF_8));
                    }
                } catch (IOException ignored) {
                    // auditing must never break serving
                }
            }
        };
    }

    /** One JSON line (no trailing newline). */
    public static String toJson(Entry e, Instant time) {
        try {
            return new JSONObject().put("time", time.toString()).put("client", e.client == null ? JSONObject.NULL : e.client)
                    .put("ip", e.ip).put("method", e.method).put("endpoint", e.endpoint)
                    .put("model", e.model == null ? JSONObject.NULL : e.model).put("status", e.status).put("ms", e.ms)
                    .put("bytes", e.bytes).putOpt("peer", e.peer).toString();
        } catch (JSONException x) { throw new IllegalStateException(x); }
    }
}
