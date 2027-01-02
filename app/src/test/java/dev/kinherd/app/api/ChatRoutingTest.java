// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** Hub jobs for a chat model go to the chat engine, with usage for the result frame; image jobs are unchanged. */
public class ChatRoutingTest {
    final List<String> runs = Collections.synchronizedList(new ArrayList<>());
    final List<AuditLog.Entry> audit = Collections.synchronizedList(new ArrayList<>());
    ModelScheduler sched;
    GatewayApi api;
    /** The digest of the chat package's signed manifest; null: unsigned, or not readable. */
    String signed = "ab".repeat(32);

    final ChatModels fake = new ChatModels() {
        @Override public boolean has(String id) { return "gemma".equals(id); }
        @Override public String version(String id) { return "1"; }
        @Override public String manifestSha256(String id) { return signed; }
        @Override public JSONArray models() { return new JSONArray(); }
        @Override public Result run(String id, byte[] body) {
            runs.add(id + " " + new String(body, StandardCharsets.UTF_8));
            try {
                return new Result(200, "{\"object\":\"chat.completion\"}", new JSONObject().put("input_tokens", 5).put("output_tokens", 2), 0);
            } catch (Exception e) { throw new RuntimeException(e); }
        }
        @Override public Result runOther(String id, byte[] body, Job job) {
            Result r = run("other's " + id, body);
            return new Result(r.status, "{\"answer\":\"the secret answer\"}", r.usage, 0);
        }
        @Override public String endpointProblem() { return null; }
        @Override public void close() {}
    };

    @Before public void setUp() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true));
        sched = new ModelScheduler(pk, new RunnerSelector((p, acc) -> null), new ModelScheduler.Options(1, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        api = new GatewayApi(new GatewayApi.Settings("pixel-test", "0.2", null, 100, 1024, 5),
                TokenStore.parse(new JSONObject().put("m".repeat(40), "mac"), 120), new RateLimiter(() -> 0L), sched, (b, m) -> null,
                new Metrics(), audit::add, () -> 0L, new HashMap<>());
    }

    @After public void tearDown() { sched.shutdown(); }

    static byte[] body(String s) { return s.getBytes(StandardCharsets.UTF_8); }

    @Test public void chatJobsReachTheEngineWithUsage() throws Exception {
        api.chat(fake);
        ApiResponse r = api.hubRun("home-hub", "gemma", "application/json", body("{\"messages\":[]}"), "hub-lan", false);
        assertEquals(200, r.status);
        assertEquals("chat.completion", new JSONObject(r.body).getString("object"));
        assertEquals(5, r.usage().getInt("input_tokens"));
        assertEquals(List.of("gemma {\"messages\":[]}"), runs);
        assertEquals("gemma", audit.get(audit.size() - 1).model);
    }

    static final ChatModels.Job SEALED = new ChatModels.Job(null, true), OPEN = new ChatModels.Job(null);

    private ApiResponse other(String body, Boolean otherOwner, ChatModels.Job job) {
        return api.hubRun("home-hub", "gemma", "application/json", body(body), "hub-public", otherOwner, job);
    }

    @Test public void anotherOwnersJobRunsOnlySealedAndOnASignedPackage() throws Exception {
        api.chat(fake);
        for (Boolean owner : new Boolean[]{true, null}) { // null: the hub did not say whose it is
            for (ChatModels.Job job : new ChatModels.Job[]{OPEN, null}) {
                ApiResponse r = other("{\"sealed\":true}", owner, job); // what the request says about itself does not count
                assertEquals(403, r.status);
                assertTrue(r.body, r.body.contains("only when the request is sealed"));
            }
            signed = null;
            ApiResponse r = other("{}", owner, SEALED);
            assertEquals(403, r.status);
            assertTrue(r.body, r.body.contains("it serves its owner only"));
            signed = "ab".repeat(32);
            assertTrue(runs.toString(), runs.isEmpty());
            assertEquals(200, other("{}", owner, SEALED).status);
            assertEquals(List.of("other's gemma {}"), runs);
            runs.clear();
        }
        signed = null;
        assertEquals("the owner needs neither", 200, other("{}", false, OPEN).status);
        assertEquals("the owner's own sealed job has the owner's limits", 200, other("{}", false, SEALED).status);
        assertEquals(List.of("gemma {}", "gemma {}"), runs);
    }

    @Test public void aRevokedPackageOrAStaleListStopsOtherOwners() {
        api.chat(fake);
        api.revocations((model, version, otherOwner) -> Boolean.FALSE.equals(otherOwner) ? null : "jobs of other owners are refused: the list is old");
        assertEquals(503, other("{}", true, SEALED).status);
        assertEquals(503, other("{}", null, SEALED).status);
        assertEquals(200, other("{}", false, OPEN).status);
        assertEquals(List.of("gemma {}"), runs);
    }

    /** What stays of another owner's job: the model, the time and the status, here and in the audit log; no text. */
    @Test public void nothingOfAnotherOwnersTextIsKept() throws Exception {
        api.chat(fake);
        assertTrue(other("{\"q\":\"my secret question\"}", true, SEALED).body.contains("the secret answer"));
        for (Object o : new Object[]{api.recentJobs().get(0), audit.get(0)}) {
            StringBuilder kept = new StringBuilder();
            for (java.lang.reflect.Field f : o.getClass().getFields()) kept.append(f.getName()).append('=').append(f.get(o)).append(' ');
            assertTrue(kept.toString(), kept.toString().contains("model=gemma ") && kept.toString().contains("status=200 "));
            assertFalse(kept.toString(), kept.toString().contains("secret"));
        }
    }

    @Test public void badBodiesAreRefused() throws Exception {
        api.chat(fake);
        assertEquals(415, api.hubRun("home-hub", "gemma", "image/jpeg", body("{}"), null, false).status);
        assertEquals(411, api.hubRun("home-hub", "gemma", "application/json", new byte[0], null, false).status);
        assertEquals(413, api.hubRun("home-hub", "gemma", "application/json", new byte[101], null, false).status);
        assertTrue(runs.isEmpty());
    }

    @Test public void aRevokedChatPackageNeverRuns() throws Exception {
        api.chat(fake);
        List<String> asked = new ArrayList<>();
        api.revocations((model, version, otherOwner) -> {
            asked.add(model + " " + version);
            return "gemma".equals(model) ? "model gemma is revoked by list serial 7" : null;
        });
        ApiResponse r = api.hubRun("home-hub", "gemma", "application/json", body("{\"messages\":[]}"), null, false);
        assertEquals(503, r.status);
        assertTrue(r.body, r.body.contains("revoked by list serial 7"));
        assertEquals("the chat package's version is what the list is checked against", List.of("gemma 1"), asked);
        assertTrue("the engine never saw it", runs.isEmpty());
    }

    @Test public void withoutTheEngineAChatModelIsUnknown() throws Exception {
        ApiResponse r = api.hubRun("home-hub", "gemma", "application/json", body("{}"), null, false);
        assertEquals(404, r.status);
        assertNull(r.usage());
        assertTrue(runs.isEmpty());
    }
}
