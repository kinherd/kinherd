// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.metrics;

import dev.kinherd.app.sched.ModelStatus;

import java.util.List;
import java.util.Locale;
import java.util.Map;

/** Renders metrics in the Prometheus text exposition format 0.0.4. */
public final class PrometheusFormat {
    public static final String CONTENT_TYPE = "text/plain; version=0.0.4; charset=utf-8";

    private PrometheusFormat() {}

    public static String render(Metrics.Snapshot m, List<ModelStatus> models, int usedMB, int budgetMB) {
        StringBuilder sb = new StringBuilder(2048);
        header(sb, "aigateway_requests_total", "counter", "HTTP requests by model and status code.");
        for (Map.Entry<String, Map<Integer, Long>> e : m.requests.entrySet())
            for (Map.Entry<Integer, Long> s : e.getValue().entrySet())
                sb.append("aigateway_requests_total{model=\"").append(esc(e.getKey())).append("\",status=\"").append(s.getKey())
                        .append("\"} ").append(s.getValue()).append('\n');

        header(sb, "aigateway_request_duration_seconds", "histogram", "Inference request duration (queue + load + run).");
        for (Map.Entry<String, Metrics.Histogram> e : m.durations.entrySet()) {
            String lbl = "model=\"" + esc(e.getKey()) + "\"";
            Metrics.Histogram h = e.getValue();
            long cum = 0;
            for (int i = 0; i < Metrics.BUCKETS.length; i++) {
                cum += h.counts[i];
                sb.append("aigateway_request_duration_seconds_bucket{").append(lbl).append(",le=\"").append(num(Metrics.BUCKETS[i]))
                        .append("\"} ").append(cum).append('\n');
            }
            sb.append("aigateway_request_duration_seconds_bucket{").append(lbl).append(",le=\"+Inf\"} ").append(h.count).append('\n');
            sb.append("aigateway_request_duration_seconds_sum{").append(lbl).append("} ").append(num(h.sum)).append('\n');
            sb.append("aigateway_request_duration_seconds_count{").append(lbl).append("} ").append(h.count).append('\n');
        }

        if (!m.forwarded.isEmpty()) { // only once this gateway has forwarded anything
            header(sb, "aigateway_forwarded_requests_total", "counter", "Requests forwarded to peer gateways by peer, model and status.");
            for (Map.Entry<String, Map<Integer, Long>> e : m.forwarded.entrySet()) {
                String[] pm = e.getKey().split("\u0000", 2);
                for (Map.Entry<Integer, Long> s : e.getValue().entrySet())
                    sb.append("aigateway_forwarded_requests_total{peer=\"").append(esc(pm[0])).append("\",model=\"").append(esc(pm[1]))
                            .append("\",status=\"").append(s.getKey()).append("\"} ").append(s.getValue()).append('\n');
            }
            header(sb, "aigateway_forwarded_seconds_total", "counter", "Wall time spent on forwarded requests by peer and model.");
            for (Map.Entry<String, Double> e : m.forwardedSeconds.entrySet()) {
                String[] pm = e.getKey().split("\u0000", 2);
                sb.append("aigateway_forwarded_seconds_total{peer=\"").append(esc(pm[0])).append("\",model=\"").append(esc(pm[1]))
                        .append("\"} ").append(num(e.getValue())).append('\n');
            }
        }

        header(sb, "aigateway_queue_depth", "gauge", "Requests waiting in each model's queue.");
        for (ModelStatus s : models)
            sb.append("aigateway_queue_depth{model=\"").append(esc(s.manifest.id)).append("\"} ").append(s.queueDepth).append('\n');

        header(sb, "aigateway_model_loaded", "gauge", "1 if the model is loaded, else 0.");
        int loaded = 0;
        for (ModelStatus s : models) {
            boolean l = s.state == ModelStatus.State.LOADED;
            if (l) loaded++;
            sb.append("aigateway_model_loaded{model=\"").append(esc(s.manifest.id)).append("\"} ").append(l ? 1 : 0).append('\n');
        }
        header(sb, "aigateway_models_loaded", "gauge", "Number of loaded models.");
        sb.append("aigateway_models_loaded ").append(loaded).append('\n');

        header(sb, "aigateway_memory_budget_used_megabytes", "gauge", "Memory budget reserved by loaded models (manifest memoryMB).");
        sb.append("aigateway_memory_budget_used_megabytes ").append(usedMB).append('\n');
        header(sb, "aigateway_memory_budget_megabytes", "gauge", "Configured memory budget.");
        sb.append("aigateway_memory_budget_megabytes ").append(budgetMB).append('\n');
        return sb.toString();
    }

    private static void header(StringBuilder sb, String name, String type, String help) {
        sb.append("# HELP ").append(name).append(' ').append(help).append('\n');
        sb.append("# TYPE ").append(name).append(' ').append(type).append('\n');
    }

    /** Escapes a label value: backslash, double quote and newline. */
    static String esc(String v) { return v.replace("\\", "\\\\").replace("\"", "\\\"").replace("\n", "\\n"); }

    static String num(double d) {
        if (d == Math.rint(d) && Math.abs(d) < 1e15) return Long.toString((long) d);
        return String.format(Locale.ROOT, "%s", d);
    }
}
