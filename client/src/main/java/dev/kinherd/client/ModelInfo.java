// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import org.json.JSONObject;

/** A model a gateway offers (one entry of {@code GET /v1/models}), plus where the client saw it. */
public final class ModelInfo {
    public final String id, version, name, task, state, backend;
    /** {@code "local"} (installed on that gateway) or {@code "peer:<name>"} (that gateway forwards to a peer). */
    public final String location;
    /** Path the client would use to reach this gateway. */
    public final Path path;
    /** {@code "ipc"} or the hub's base URL. */
    public final String gateway;

    public ModelInfo(String id, String version, String name, String task, String state, String backend, String location, Path path,
                     String gateway) {
        this.id = id; this.version = version; this.name = name; this.task = task; this.state = state; this.backend = backend;
        this.location = location == null || location.isEmpty() ? "local" : location;
        this.path = path; this.gateway = gateway;
    }

    /** True when the model is installed on the gateway itself (not forwarded to a peer). */
    public boolean isLocal() { return "local".equals(location); }

    static ModelInfo fromJson(JSONObject o, Path path, String gateway) {
        return new ModelInfo(o.optString("id"), o.optString("version"), o.optString("name", null), o.optString("task", null),
                o.optString("state", null), o.isNull("backend") ? null : o.optString("backend", null), o.optString("location", "local"),
                path, gateway);
    }

    @Override public String toString() { return id + " v" + version + " (" + location + " via " + gateway + ")"; }
}
