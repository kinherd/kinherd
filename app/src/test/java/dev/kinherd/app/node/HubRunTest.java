// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.api.ImageDecoder;
import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

/** GatewayApi.hubRun: a hub-link job takes the normal run path (limits, decode, scheduler, audit as the hub). */
public class HubRunTest {
    final List<AuditLog.Entry> audit = Collections.synchronizedList(new ArrayList<>());
    ModelScheduler sched;
    GatewayApi api;
    volatile CountDownLatch gate;

    @Before public void setUp() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true));
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) throws Exception {
                CountDownLatch g = gate;
                if (g != null) g.await(5, TimeUnit.SECONDS);
                return RunResult.embedding(new float[]{0.6f, 0.8f});
            }
            @Override public void unload() {}
            @Override public String backend() { return "fake-gpu"; }
        });
        sched = new ModelScheduler(pk, sel, new ModelScheduler.Options(1, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        ImageDecoder dec = (bytes, max) -> {
            if (new String(bytes, StandardCharsets.UTF_8).startsWith("bad")) throw new IOException("not a decodable image");
            return null;
        };
        api = new GatewayApi(new GatewayApi.Settings("pixel-7-pro", "0.3", null, 100, 1024, 5, 120, Role.NODE), TokenStore.empty(),
                new RateLimiter(() -> 0L), sched, dec, new Metrics(), audit::add, () -> 0L, null, GatewayApi.Peering.NONE);
    }

    @After public void tearDown() { sched.shutdown(); }

    static byte[] b(String s) { return s.getBytes(StandardCharsets.UTF_8); }

    @Test public void runsAndAuditsAsTheHub() throws Exception {
        ApiResponse r = api.hubRun("home-hub", "clip", "image/jpeg", b("jpeg"));
        assertEquals(r.body, 200, r.status);
        JSONObject o = new JSONObject(r.body);
        assertEquals("pixel-7-pro", o.getString("servedBy"));
        assertEquals("fake-gpu", o.getString("backend"));
        assertEquals(2, o.getJSONObject("output").getJSONArray("embedding").length());
        assertTrue(o.getJSONObject("timings").has("decode"));
        AuditLog.Entry e = audit.get(0);
        assertEquals("home-hub", e.client);
        assertEquals(GatewayApi.HUB_LINK_IP, e.ip);
        assertEquals("WS", e.method);
        assertEquals("/v1/models/clip/run", e.endpoint);
        assertEquals("clip", e.model);
        assertEquals(200, e.status);
    }

    @Test public void recentJobsRecordThePathTheHubReported() throws Exception {
        assertEquals(200, api.hubRun("home-hub", "clip", "image/jpeg", b("jpeg"), "hub-lan").status);
        assertEquals(200, api.hubRun("home-hub", "clip", "image/jpeg", b("jpeg"), "hub-public").status);
        assertEquals(200, api.hubRun("home-hub", "clip", "image/jpeg", b("jpeg"), "bogus").status);
        java.util.List<dev.kinherd.app.api.RecentJobs.Job> jobs = api.recentJobs();
        assertEquals(3, jobs.size());
        assertEquals(null, jobs.get(0).path);              // unknown values are not trusted
        assertEquals("hub-public", jobs.get(1).path);
        assertEquals(false, jobs.get(1).local());
        assertEquals("hub-lan", jobs.get(2).path);
        assertEquals(true, jobs.get(2).local());
        assertEquals("clip", jobs.get(2).model);
        assertEquals(200, jobs.get(2).status);
        // validation failures never reached a model: not jobs
        api.hubRun("h", "nope", "image/jpeg", b("x"), "hub-lan");
        assertEquals(3, api.recentJobs().size());
    }

    static String code(ApiResponse r) throws Exception { return new JSONObject(r.body).getJSONObject("error").getString("code"); }

    @Test public void sameValidationAsHttp() throws Exception {
        assertEquals(404, api.hubRun("h", "nope", "image/jpeg", b("x")).status);
        assertEquals(404, api.hubRun("h", "../etc", "image/jpeg", b("x")).status);
        ApiResponse big = api.hubRun("h", "clip", "image/jpeg", new byte[101]);
        assertEquals(413, big.status);
        assertEquals("payload_too_large", code(big));
        assertEquals(411, api.hubRun("h", "clip", "image/jpeg", new byte[0]).status);
        ApiResponse bad = api.hubRun("h", "clip", "image/png", b("bad image"));
        assertEquals(415, bad.status);
        assertEquals("unsupported_media_type", code(bad));
    }

    @Test public void fullQueueIsA429() throws Exception {
        gate = new CountDownLatch(1);
        Thread a = new Thread(() -> api.hubRun("h", "clip", "image/jpeg", b("1")));
        Thread c = new Thread(() -> api.hubRun("h", "clip", "image/jpeg", b("2")));
        a.start();
        Thread.sleep(100);
        c.start();
        Thread.sleep(100);                                    // one running, one queued (queueSize 1)
        ApiResponse r = api.hubRun("h", "clip", "image/jpeg", b("3"));
        gate.countDown();
        a.join(); c.join();
        assertEquals(429, r.status);
        assertEquals("busy", code(r));
    }
}
