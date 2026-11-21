// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** Per-request samples of the route benchmark and their per-path summary (nearest-rank p50 / p95). Plain Java. */
final class BenchStats {
    private final JSONArray requests = new JSONArray();
    private final Map<String, List<Long>> byPath = new LinkedHashMap<>();
    /** "<path>.route" / "<path>.call" / "<path>.server" → samples (direct only reports route and call). */
    private final Map<String, List<Long>> parts = new LinkedHashMap<>();
    private int errors;

    /** One request: the path the client used ("ipc" | "direct" | "relay" | "fallback"), client-side ms, serving gateway. */
    synchronized JSONObject ok(int i, String path, long ms, String servedBy, String gateway, long gatewayMs) {
        return ok(i, path, ms, servedBy, gateway, gatewayMs, -1, -1);
    }

    /** As above with the direct path's breakdown: route call to the hub and the call to the node (-1 = n/a). */
    synchronized JSONObject ok(int i, String path, long ms, String servedBy, String gateway, long gatewayMs, long routeMs, long callMs) {
        byPath.computeIfAbsent(path, k -> new ArrayList<>()).add(ms);
        parts.computeIfAbsent(path + ".server", k -> new ArrayList<>()).add(gatewayMs);
        if (routeMs >= 0) parts.computeIfAbsent(path + ".route", k -> new ArrayList<>()).add(routeMs);
        if (callMs >= 0) parts.computeIfAbsent(path + ".call", k -> new ArrayList<>()).add(callMs);
        return add(i, new JSONObject(), "path", path, "ms", ms, "servedBy", servedBy, "gateway", gateway, "gatewayMs", gatewayMs,
                "routeMs", routeMs < 0 ? null : routeMs, "callMs", callMs < 0 ? null : callMs);
    }

    synchronized JSONObject error(int i, long ms, String error) {
        errors++;
        return add(i, new JSONObject(), "path", "error", "ms", ms, "error", error);
    }

    private JSONObject add(int i, JSONObject o, Object... kv) {
        try {
            o.put("i", i);
            for (int k = 0; k < kv.length; k += 2) o.put((String) kv[k], kv[k + 1] == null ? JSONObject.NULL : kv[k + 1]);
        } catch (JSONException e) { throw new IllegalStateException(e); }
        requests.put(o);
        return o;
    }

    static long percentile(List<Long> sorted, double p) {
        if (sorted.isEmpty()) return -1;
        int rank = (int) Math.ceil(p / 100.0 * sorted.size());
        return sorted.get(Math.max(0, Math.min(sorted.size() - 1, rank - 1)));
    }

    /** {"<path>": {"n","p50","p95","min","max"}}. */
    synchronized JSONObject summary() {
        JSONObject out = new JSONObject();
        try {
            for (Map.Entry<String, List<Long>> e : byPath.entrySet()) {
                List<Long> s = new ArrayList<>(e.getValue());
                Collections.sort(s);
                JSONObject o = new JSONObject().put("n", s.size()).put("p50", percentile(s, 50)).put("p95", percentile(s, 95))
                        .put("min", s.get(0)).put("max", s.get(s.size() - 1));
                for (String part : new String[]{"route", "call", "server"}) {
                    List<Long> p = parts.get(e.getKey() + "." + part);
                    if (p == null || p.isEmpty()) continue;
                    List<Long> ps = new ArrayList<>(p);
                    Collections.sort(ps);
                    o.put(part + "P50", percentile(ps, 50));
                }
                out.put(e.getKey(), o);
            }
            if (errors > 0) out.put("errors", errors);
        } catch (JSONException e) { throw new IllegalStateException(e); }
        return out;
    }

    synchronized JSONArray requests() { return requests; }

    /**
     * The hub's https base URL from a paired node's gateway.conf {@code hub.url} ({@code wss://host[:port]/v1/nodes/connect}
     * → {@code https://host[:port]}); null when there is none or it is not TLS (the client needs https).
     */
    static String hubBase(String gatewayConf) {
        try {
            JSONObject h = new JSONObject(gatewayConf).optJSONObject("hub");
            String u = h == null ? "" : h.optString("url", "");
            java.net.URI uri = new java.net.URI(u);
            if (!"wss".equals(uri.getScheme()) && !"https".equals(uri.getScheme())) return null;
            return "https://" + uri.getRawAuthority();
        } catch (Exception e) {
            return null;
        }
    }
}
