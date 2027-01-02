// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.HashMap;
import java.util.Map;
import java.util.concurrent.Executor;
import java.util.function.LongSupplier;

/**
 * Name, task and download size of a package on the hub ({@code GET /v1/packages/{id}/{version}}), which a recipe does not
 * say. Each is asked for once; after a failure again when a minute has passed and somebody still wants to know.
 */
public final class PackageFacts {
    static final long RETRY_MS = 60_000;

    /** The body of a 200 answer; anything else throws. */
    public interface Hub { String get(String path) throws Exception; }

    public static final class Fact {
        public final String name, task;
        public final long bytes;
        Fact(String name, String task, long bytes) { this.name = name; this.task = task; this.bytes = bytes; }
    }

    private final Executor net;
    private final LongSupplier clock;
    private final Hub hub;
    // guarded by this
    private final Map<String, Fact> known = new HashMap<>();
    private final Map<String, Long> askedAt = new HashMap<>();

    public PackageFacts(Executor net, LongSupplier clock, Hub hub) { this.net = net; this.clock = clock; this.hub = hub; }

    /** What the hub at {@code url} said about the package, or null: asked now, or it has not answered yet. */
    public synchronized Fact get(String url, String id, String version) {
        String key = url + " " + id + "@" + version;
        Fact f = known.get(key);
        if (f != null) return f;
        long now = clock.getAsLong();
        Long asked = askedAt.get(key);
        if (asked != null && now - asked < RETRY_MS) return null;
        askedAt.put(key, now);
        net.execute(() -> {
            try {
                Fact got = parse(hub.get("/v1/packages/" + id + "/" + version), id);
                synchronized (this) { known.put(key, got); }
            } catch (Exception ignored) {} // asked again later
        });
        return null;
    }

    static Fact parse(String body, String id) throws JSONException {
        JSONObject p = new JSONObject(body).getJSONObject("package");
        String name = p.optString("name", ""), task = p.getString("task");
        long bytes = p.getLong("size");
        if (task.isEmpty() || bytes <= 0) throw new JSONException("no task or size");
        return new Fact(name.isEmpty() ? id : name, task, bytes);
    }
}
