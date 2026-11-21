// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.metrics;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.sched.ModelStatus;

import org.junit.Test;

import java.util.List;

public class PrometheusFormatTest {

    @Test public void rendersCountersHistogramsAndGauges() throws Exception {
        Metrics m = new Metrics();
        m.request("clip", 200);
        m.request("clip", 200);
        m.request("clip", 429);
        m.request(null, 401);
        m.duration("clip", 0.04);
        m.duration("clip", 1.5);
        m.duration("clip", 120);
        List<ModelStatus> models = List.of(
                new ModelStatus(GatewayApiTest.pkg("clip", true).manifest, ModelStatus.State.LOADED, "litert-gpu", null, 2, 3, 0),
                new ModelStatus(GatewayApiTest.pkg("pets", false).manifest, ModelStatus.State.UNLOADED, null, null, 0, 0, 0));
        String text = PrometheusFormat.render(m.snapshot(), models, 700, 1500);

        String expected = String.join("\n",
                "# HELP aigateway_requests_total HTTP requests by model and status code.",
                "# TYPE aigateway_requests_total counter",
                "aigateway_requests_total{model=\"clip\",status=\"200\"} 2",
                "aigateway_requests_total{model=\"clip\",status=\"429\"} 1",
                "aigateway_requests_total{model=\"none\",status=\"401\"} 1",
                "# HELP aigateway_request_duration_seconds Inference request duration (queue + load + run).",
                "# TYPE aigateway_request_duration_seconds histogram",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"0.05\"} 1",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"0.1\"} 1",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"0.25\"} 1",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"0.5\"} 1",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"1\"} 1",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"2.5\"} 2",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"5\"} 2",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"10\"} 2",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"30\"} 2",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"60\"} 2",
                "aigateway_request_duration_seconds_bucket{model=\"clip\",le=\"+Inf\"} 3",
                "aigateway_request_duration_seconds_sum{model=\"clip\"} 121.54",
                "aigateway_request_duration_seconds_count{model=\"clip\"} 3",
                "# HELP aigateway_queue_depth Requests waiting in each model's queue.",
                "# TYPE aigateway_queue_depth gauge",
                "aigateway_queue_depth{model=\"clip\"} 2",
                "aigateway_queue_depth{model=\"pets\"} 0",
                "# HELP aigateway_model_loaded 1 if the model is loaded, else 0.",
                "# TYPE aigateway_model_loaded gauge",
                "aigateway_model_loaded{model=\"clip\"} 1",
                "aigateway_model_loaded{model=\"pets\"} 0",
                "# HELP aigateway_models_loaded Number of loaded models.",
                "# TYPE aigateway_models_loaded gauge",
                "aigateway_models_loaded 1",
                "# HELP aigateway_memory_budget_used_megabytes Memory budget reserved by loaded models (manifest memoryMB).",
                "# TYPE aigateway_memory_budget_used_megabytes gauge",
                "aigateway_memory_budget_used_megabytes 700",
                "# HELP aigateway_memory_budget_megabytes Configured memory budget.",
                "# TYPE aigateway_memory_budget_megabytes gauge",
                "aigateway_memory_budget_megabytes 1500", "");
        assertEquals(expected, text);
    }

    @Test public void escapesLabelValues() {
        assertEquals("a\\\"b\\\\c\\nd", PrometheusFormat.esc("a\"b\\c\nd"));
        assertEquals("0.25", PrometheusFormat.num(0.25));
        assertEquals("3", PrometheusFormat.num(3.0));
        assertTrue(PrometheusFormat.render(new Metrics().snapshot(), List.of(), 0, 1).endsWith("aigateway_memory_budget_megabytes 1\n"));
    }
}
