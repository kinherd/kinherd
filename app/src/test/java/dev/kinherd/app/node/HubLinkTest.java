// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.sched.RunStats;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Base64;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

/** The hub link's state machine and job dispatch, with a fake socket, a manual timer and a fake scheduler backend. */
public class HubLinkTest {
    static final String TOKEN = "n".repeat(40);

    final AtomicLong now = new AtomicLong(1_000_000);

    /** A socket that records frames; tests deliver the hub's side through {@link #events}. */
    static final class FakeSocket implements HubLink.Socket {
        final List<String> sent = Collections.synchronizedList(new ArrayList<>());
        final HubLink.Events events;
        volatile Integer closedWith;
        FakeSocket(HubLink.Events e) { events = e; }
        @Override public boolean send(String text) { if (closedWith != null) return false; sent.add(text); return true; }
        @Override public void close(int code, String reason) { closedWith = code; }
        JSONObject last() throws Exception { return new JSONObject(sent.get(sent.size() - 1)); }
        List<JSONObject> ofType(String type) throws Exception {
            List<JSONObject> out = new ArrayList<>();
            synchronized (sent) { for (String s : sent) { JSONObject o = new JSONObject(s); if (type.equals(o.optString("type"))) out.add(o); } }
            return out;
        }
        void open() { events.opened(this); }
        void hub(String json) { events.text(this, json); }
    }

    final List<FakeSocket> sockets = new ArrayList<>();
    final HubLink.Connector connector = (hub, ev) -> { FakeSocket s = new FakeSocket(ev); sockets.add(s); return s; };

    /** Manual timer: tasks run when {@link #advance} passes their due time. */
    final class ManualTimer implements HubLink.Timer {
        final class Task { long due; Runnable r; boolean cancelled; }
        final List<Task> tasks = new ArrayList<>();
        @Override public synchronized HubLink.Cancellable schedule(Runnable r, long ms) {
            Task t = new Task(); t.due = now.get() + ms; t.r = r; tasks.add(t);
            return () -> t.cancelled = true;
        }
        void advance(long ms) {
            long target = now.get() + ms;
            while (true) {
                Task next = null;
                synchronized (this) {
                    for (Task t : tasks) if (!t.cancelled && t.due <= target && (next == null || t.due < next.due)) next = t;
                    if (next != null) tasks.remove(next);
                }
                if (next == null) break;
                now.set(Math.max(now.get(), next.due));
                next.r.run();
            }
            now.set(target);
        }
        synchronized int pending() { int n = 0; for (Task t : tasks) if (!t.cancelled) n++; return n; }
    }

    final ManualTimer timer = new ManualTimer();

    /** Stands in for GatewayApi + ModelScheduler. */
    final class FakeBackend implements HubLink.Backend {
        volatile CountDownLatch gate;
        final List<String> calls = Collections.synchronizedList(new ArrayList<>());
        volatile List<RunStats> stats = List.of();
        final List<String> paths = Collections.synchronizedList(new ArrayList<>());
        @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body, String path) {
            paths.add(String.valueOf(path));
            return run(hubName, model, ct, body);
        }
        @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body) {
            calls.add(hubName + " " + model + " " + ct + " " + new String(body, StandardCharsets.UTF_8));
            CountDownLatch g = gate;
            if (g != null) try { g.await(5, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            if (model.equals("gemma")) { // a chat model: usage goes into the result frame
                try { return new HubLink.Answer(200, "{\"object\":\"chat.completion\"}", 0, new JSONObject().put("input_tokens", 12).put("output_tokens", 3)); }
                catch (Exception e) { throw new RuntimeException(e); }
            }
            if (!model.equals("clip"))
                return new HubLink.Answer(404, "{\"error\":{\"code\":\"model_not_found\",\"message\":\"no model\"}}");
            return new HubLink.Answer(200, "{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[0.6,0.8]},\"servedBy\":\"pixel\"}");
        }
        @Override public JSONArray models() {
            try { return new JSONArray().put(new JSONObject().put("id", "clip").put("version", "1").put("task", "image-embedding")
                    .put("backend", JSONObject.NULL).put("state", "unloaded")); }
            catch (Exception e) { throw new RuntimeException(e); }
        }
        @Override public int queue() { return 2; }
        @Override public List<RunStats> stats() { return stats; }
        volatile JSONObject direct;
        final List<java.util.Map<String, byte[]>> keys = Collections.synchronizedList(new ArrayList<>());
        @Override public JSONObject direct() { return direct; }
        @Override public void ticketKeys(java.util.Map<String, byte[]> k) { keys.add(k); }
        final java.util.concurrent.atomic.AtomicInteger approved = new java.util.concurrent.atomic.AtomicInteger();
        @Override public void approved() { approved.incrementAndGet(); }
        volatile JSONObject protections;
        @Override public JSONObject protections() { return protections; }
        final List<String> contacts = Collections.synchronizedList(new ArrayList<>());
        @Override public void hubContact(boolean accepted, boolean publishes) { contacts.add(accepted + "/" + publishes); }
        /** The chat engine has a model loaded (hello features chat-stream and cancel). */
        volatile boolean streams;
        final List<dev.kinherd.app.chat.ChatModels.Job> jobs = Collections.synchronizedList(new ArrayList<>());
        @Override public boolean chatStream() { return streams; }
        /** "gemma" streams "Hel", waits for the gate (or a cancel), then "lo"; other models answer as before. */
        @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body, String path, Boolean otherOwner,
                                            dev.kinherd.app.chat.ChatModels.Job job) {
            jobs.add(job);
            if (!model.equals("gemma")) return run(hubName, model, ct, body, path, otherOwner);
            dev.kinherd.app.chat.ChatModels.Job.Sink sink = job.sink();
            if (sink != null) sink.chunk(CHUNK_HEL);
            CountDownLatch g = gate;
            boolean[] stopped = {false};
            if (!job.running(() -> { stopped[0] = true; if (g != null) g.countDown(); })) stopped[0] = true;
            if (g != null && !stopped[0]) try { g.await(5, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            job.running(null);
            if (stopped[0]) return new HubLink.Answer(499, "{\"error\":{\"code\":\"cancelled\",\"message\":\"cancelled\"}}");
            if (sink != null) sink.chunk(CHUNK_LO);
            calls.add(hubName + " " + model + " " + ct + " " + new String(body, StandardCharsets.UTF_8));
            try { return new HubLink.Answer(200, "{\"object\":\"chat.completion\"}", 0, new JSONObject().put("input_tokens", 12).put("output_tokens", 3)); }
            catch (Exception e) { throw new RuntimeException(e); }
        }
    }

    static final String CHUNK_HEL = "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"},\"finish_reason\":null}]}";
    static final String CHUNK_LO = "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":null}]}";

    final FakeBackend backend = new FakeBackend();
    ExecutorService pool;
    HubLink link;

    HubLink link(java.util.concurrent.Executor jobs, int maxInFlight) throws Exception {
        return new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, backend, timer, jobs, maxInFlight,
                new Backoff(1_000, 60_000, () -> 0.0), now::get, "pixel-7-pro", "0.3", new JSONObject().put("model", "Pixel 7 Pro"));
    }

    @Before public void setUp() throws Exception { link = link(Runnable::run, 4); }

    @After public void tearDown() { if (pool != null) pool.shutdownNow(); }

    FakeSocket connected() {
        link.start();
        FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        return s;
    }

    static String run(String id, String model, String body) throws Exception {
        return new JSONObject().put("type", "run").put("id", id).put("model", model).put("contentType", "image/jpeg")
                .put("bodyB64", Base64.getEncoder().encodeToString(body.getBytes(StandardCharsets.UTF_8))).toString();
    }

    /** The hub's vouching for the local token lease (docs/REVOCATION.md): a pending welcome does not count, a 4401 ends it. */
    @Test public void hubContactForTheTokenLease() throws Exception {
        link.start();
        FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"pending\":true}");
        assertEquals(List.of(), backend.contacts);
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"revocations\":true}");
        assertEquals(List.of("true/true"), backend.contacts);
        org.json.JSONArray f = s.ofType("hello").get(0).getJSONArray("features");
        assertEquals("revocations", f.getString(f.length() - 1));
        s.events.closed(s, 4401, "node key revoked");
        assertEquals(List.of("true/true", "false/false"), backend.contacts);
    }

    @Test public void runFramesCarryThePath() throws Exception {
        FakeSocket s = connected();
        s.hub(new JSONObject(run("r1", "clip", "a")).put("path", "hub-lan").toString());
        s.hub(new JSONObject(run("r2", "clip", "b")).put("path", "hub-public").toString());
        s.hub(run("r3", "clip", "c"));                       // an older hub: the public URL link is never local
        assertEquals(List.of("hub-lan", "hub-public", "hub-public"), backend.paths); // jobs run inline here
    }

    // ---- handshake, heartbeat ----

    @Test public void helloThenWelcomeThenHeartbeats() throws Exception {
        link.start();
        assertEquals(HubLink.State.CONNECTING, link.status().state);
        assertEquals(1, sockets.size());
        FakeSocket s = sockets.get(0);
        assertTrue(s.sent.isEmpty());                       // nothing before the socket is open
        s.open();
        JSONObject hello = s.last();
        assertEquals("hello", hello.getString("type"));
        assertEquals("pixel-7-pro", hello.getString("name"));
        assertEquals("0.3", hello.getString("appVersion"));
        assertEquals("clip", hello.getJSONArray("models").getJSONObject(0).getString("id"));
        assertEquals("Pixel 7 Pro", hello.getJSONObject("device").getString("model"));

        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":10}");
        HubLink.Status st = link.status();
        assertEquals(HubLink.State.CONNECTED, st.state);
        assertEquals("home-hub", st.hubName);
        assertEquals("connected to home-hub", st.headline());
        assertTrue(link.describe().contains("wss://hub.example.com/v1/nodes/connect"));

        timer.advance(9_999);
        assertTrue(s.ofType("heartbeat").isEmpty());
        timer.advance(1);
        assertEquals(1, s.ofType("heartbeat").size());
        assertEquals(2, s.ofType("heartbeat").get(0).getInt("queue"));
        timer.advance(10_000);
        assertEquals(2, s.ofType("heartbeat").size());     // keeps going
    }

    // A hosted account approves a device after it paired: the publisher-key question waits for that moment.
    @Test public void approvalIsReportedOnceThePendingNodeIsApproved() throws Exception {
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"pending\":true}");
        assertTrue(link.status().pending);
        assertEquals(0, backend.approved.get());
        s.hub("{\"type\":\"approval\",\"status\":\"approved\"}");
        assertFalse(link.status().pending);
        assertEquals(1, backend.approved.get());
        s.hub("{\"type\":\"approval\",\"status\":\"approved\"}"); // already approved: not again
        assertEquals(1, backend.approved.get());
    }

    /**
     * Paused by the owner protections: a hub that routes on "serving" (welcome routesOnServing) still gets the
     * models, next to "serving": false (A3-04); the hello cannot know the hub yet, so a heartbeat follows the welcome.
     */
    @Test public void aPausedNodeStillReportsItsModelsToAHubThatRoutesOnServing() throws Exception {
        backend.protections = new JSONObject().put("requireCharging", true).put("serving", false).put("reason", "screen on");
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        JSONObject hello = s.ofType("hello").get(0);
        assertEquals(0, hello.getJSONArray("models").length());
        assertFalse(hello.getJSONObject("protections").getBoolean("serving"));
        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30,\"routesOnServing\":true}");
        JSONObject hb = s.ofType("heartbeat").get(0);                   // at once, not after heartbeatSec
        assertEquals("clip", hb.getJSONArray("models").getJSONObject(0).getString("id"));
        assertEquals("screen on", hb.getJSONObject("protections").getString("reason"));
        timer.advance(30_000);
        assertEquals(1, s.ofType("heartbeat").get(1).getJSONArray("models").length());
    }

    /** An older hub ignores "serving" and would route jobs to a paused node: it gets no models while paused. */
    @Test public void aPausedNodeHidesItsModelsFromAnOlderHub() throws Exception {
        backend.protections = new JSONObject().put("requireCharging", true).put("serving", false).put("reason", "screen on");
        FakeSocket s = connected();
        assertEquals(0, s.ofType("hello").get(0).getJSONArray("models").length());
        assertTrue(s.ofType("heartbeat").isEmpty());
        timer.advance(30_000);
        assertEquals(0, s.ofType("heartbeat").get(0).getJSONArray("models").length());
        backend.protections = new JSONObject().put("requireCharging", true).put("serving", true);
        timer.advance(30_000);
        assertEquals(1, s.ofType("heartbeat").get(1).getJSONArray("models").length()); // serving again: listed
    }

    /** Reconnects of an approved node do not run the approval work again (it re-asked the Trust question each time). */
    @Test public void approvedRunsOncePerApprovalNotPerReconnect() throws Exception {
        FakeSocket s = connected();
        assertEquals(1, backend.approved.get());
        s.events.closed(s, 1006, "gone");
        timer.advance(60_000);
        FakeSocket s2 = sockets.get(sockets.size() - 1);
        assertTrue(s2 != s);
        s2.open();
        s2.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        assertEquals(HubLink.State.CONNECTED, link.status().state);
        assertEquals(1, backend.approved.get());
    }

    @Test public void aWelcomeWithoutPendingReportsApproved() throws Exception {
        connected();
        assertEquals(1, backend.approved.get());
    }

    // ---- direct connections (docs/DIRECT.md) ----

    static final String PUB = "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=";

    @Test public void directAdvertisementAndTicketKeys() throws Exception {
        backend.direct = new JSONObject().put("endpoints", new JSONArray().put("https://192.168.100.2:9443")).put("certSha256", "ab".repeat(32))
                .put("subnets", new JSONArray().put("192.168.100.0/24"));
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        assertEquals("https://192.168.100.2:9443", s.last().getJSONObject("direct").getJSONArray("endpoints").getString(0));
        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"node\":\"phone\",\"heartbeatSec\":10,"
                + "\"tickets\":{\"keyId\":\"56475aa75463474c\",\"publicKey\":\"" + PUB + "\"},"
                + "\"ticketKeys\":[{\"keyId\":\"56475aa75463474c\",\"publicKey\":\"" + PUB + "\"}]}");
        assertEquals(1, backend.keys.size());
        assertEquals(32, backend.keys.get(0).get("56475aa75463474c").length);
        assertEquals("phone", link.nodeName());
        timer.advance(10_000);
        assertEquals("192.168.100.0/24", s.ofType("heartbeat").get(0).getJSONObject("direct").getJSONArray("subnets").getString(0));

        // rotation frame
        s.hub("{\"type\":\"tickets\",\"tickets\":{\"keyId\":\"k2\",\"publicKey\":\"" + PUB + "\"},\"ticketKeys\":[{\"keyId\":\"k2\",\"publicKey\":\"" + PUB + "\"},"
                + "{\"keyId\":\"56475aa75463474c\",\"publicKey\":\"" + PUB + "\"}]}");
        assertEquals(2, backend.keys.size());
        assertEquals(2, backend.keys.get(1).size());

        // listener gone: an immediate heartbeat withdraws it with "direct": {}
        backend.direct = new JSONObject();
        assertTrue(link.heartbeatNow());
        assertEquals(0, s.last().getJSONObject("direct").length());
    }

    @Test public void aWelcomeWithoutKeysClearsThem() throws Exception {
        connected();
        assertEquals(1, backend.keys.size());
        assertNull(backend.keys.get(0));                  // GatewayCore turns null into "no keys": direct off on this hub
        assertTrue(sockets.get(0).ofType("hello").get(0).isNull("direct") || !sockets.get(0).ofType("hello").get(0).has("direct"));
    }

    @Test public void ticketKeysBeforeTheWelcomeAreIgnored() throws Exception {
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        s.hub("{\"type\":\"tickets\",\"ticketKeys\":[{\"keyId\":\"k\",\"publicKey\":\"" + PUB + "\"}]}");
        assertTrue(backend.keys.isEmpty());
        assertFalse(link.heartbeatNow());
    }

    @Test public void noWelcomeMeansReconnect() throws Exception {
        link.start();
        sockets.get(0).open();
        timer.advance(HubLink.HANDSHAKE_MS);
        assertEquals(Integer.valueOf(1002), sockets.get(0).closedWith);
        assertEquals(HubLink.State.BACKOFF, link.status().state);
        assertTrue(link.status().lastError.contains("no welcome"));
    }

    // ---- reconnect ----

    @Test public void reconnectsWithBackoffAndResetsAfterWelcome() throws Exception {
        link.start();
        long[] expect = {1_000, 1_000, 2_000, 4_000, 8_000};    // random = 0 → half the cap, at least 1 s
        for (int i = 0; i < expect.length; i++) {
            FakeSocket s = sockets.get(sockets.size() - 1);
            s.events.failed(s, "connection refused", 0);
            HubLink.Status st = link.status();
            assertEquals(HubLink.State.BACKOFF, st.state);
            assertEquals("connection refused", st.lastError);
            assertEquals(expect[i] / 1000, st.backoffSeconds);
            assertEquals("backoff " + expect[i] / 1000 + " s", st.headline());
            int before = sockets.size();
            timer.advance(expect[i] - 1);
            assertEquals(before, sockets.size());
            timer.advance(1);
            assertEquals(before + 1, sockets.size());
            assertEquals(HubLink.State.CONNECTING, link.status().state);
        }
        FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"h\"}");
        assertNull(link.status().lastError);
        s.events.closed(s, 1001, "hub restarting");
        assertTrue(link.status().lastError.contains("1001 hub restarting"));
        assertEquals(1, link.status().backoffSeconds);     // attempt counter was reset by the welcome
    }

    @Test public void rejectedTokenRetriesSlowly() {
        link.start();
        FakeSocket s = sockets.get(0);
        s.events.failed(s, "Expected HTTP 101 response but was '401 Unauthorized'", 401);
        assertEquals("hub rejected the node token (HTTP 401)", link.status().lastError);
        assertEquals(30, link.status().backoffSeconds);    // max cap 60 s, random 0 → 30 s
    }

    @Test public void hubCloseCodesThatWillRecurRetrySlowly() throws Exception {
        FakeSocket s = connected();
        s.events.closed(s, HubLink.CLOSE_REPLACED, "replaced by a new connection from the same node");
        assertEquals(30, link.status().backoffSeconds);
        assertTrue(link.status().lastError.contains("4409"));
    }

    @Test public void welcomeExtrasNameTheNodeAndLowerTheJobLimit() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 4);
        backend.gate = new CountDownLatch(1);
        link.start();
        FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30,\"node\":\"phone\",\"maxInFlight\":1}");
        assertEquals("phone", link.status().nodeName);
        assertTrue(link.describe().contains("Registered as: phone"));
        s.hub(run("a", "clip", "1"));
        s.hub(run("b", "clip", "2"));
        JSONObject busy = s.ofType("result").get(0);
        assertEquals("b", busy.getString("id"));
        assertEquals(429, busy.getInt("status"));
        assertEquals(1, busy.getInt("retryAfter"));
        backend.gate.countDown();
    }

    @Test public void staleSocketEventsAreIgnored() throws Exception {
        FakeSocket old = connected();
        link.network("cell");                               // first network report: a change → reconnect
        assertEquals(Integer.valueOf(1001), old.closedWith);
        FakeSocket fresh = sockets.get(sockets.size() - 1);
        old.events.failed(old, "late failure", 0);
        old.hub(run("x", "clip", "img"));
        assertEquals(HubLink.State.CONNECTING, link.status().state);
        assertTrue(backend.calls.isEmpty());
        assertTrue(fresh.sent.isEmpty());
    }

    // ---- network ----

    @Test public void pausesWithoutNetworkAndReconnectsAtOnceWhenItReturns() throws Exception {
        link.network("wifi");
        FakeSocket s = connected();
        link.network(null);
        assertEquals(HubLink.State.OFFLINE, link.status().state);
        assertEquals("no network", link.status().headline());
        assertEquals(Integer.valueOf(1001), s.closedWith);
        int n = sockets.size();
        timer.advance(10 * 60_000);
        assertEquals(n, sockets.size());                    // no retries while offline
        link.network("wifi");
        assertEquals(n + 1, sockets.size());                // straight away, no backoff
        assertEquals(HubLink.State.CONNECTING, link.status().state);
    }

    @Test public void networkChangeReconnectsButTheSameNetworkDoesNot() throws Exception {
        link.network("wifi");
        FakeSocket s = connected();
        link.network("wifi");
        assertNull(s.closedWith);
        link.network("cell");
        assertEquals(Integer.valueOf(1001), s.closedWith);
        assertEquals(2, sockets.size());
    }

    @Test public void startsOfflineWhenThereIsNoNetwork() {
        link.network(null);
        link.start();
        assertEquals(HubLink.State.OFFLINE, link.status().state);
        assertTrue(sockets.isEmpty());
        link.network("wifi");
        assertEquals(1, sockets.size());
    }

    @Test public void stopClosesAndStaysDown() throws Exception {
        FakeSocket s = connected();
        link.stop();
        assertEquals(HubLink.State.STOPPED, link.status().state);
        assertEquals(Integer.valueOf(1001), s.closedWith);
        timer.advance(10 * 60_000);
        assertEquals(1, sockets.size());
    }

    // ---- jobs ----

    @Test public void runsJobsAndAnswersWithTheRequestId() throws Exception {
        FakeSocket s = connected();
        s.hub(run("req-1", "clip", "jpeg-bytes"));
        assertEquals(List.of("home-hub clip image/jpeg jpeg-bytes"), backend.calls);   // audited as the hub
        JSONObject r = s.ofType("result").get(0);
        assertEquals("req-1", r.getString("id"));
        assertEquals(200, r.getInt("status"));
        assertEquals("pixel", r.getJSONObject("body").getString("servedBy"));
        s.hub(run("req-2", "nope", "x"));
        JSONObject miss = s.ofType("result").get(1);
        assertEquals(404, miss.getInt("status"));
        assertEquals("model_not_found", miss.getJSONObject("body").getJSONObject("error").getString("code"));
        assertEquals(1, link.status().served);
        assertEquals(1, link.status().failed);
    }

    @Test public void chatUsageGoesIntoTheResultFrame() throws Exception {
        FakeSocket s = connected();
        s.hub(run("req-c", "gemma", "{}"));
        JSONObject r = s.ofType("result").get(0);
        assertEquals(200, r.getInt("status"));
        assertEquals(12, r.getJSONObject("usage").getInt("input_tokens"));
        assertEquals(3, r.getJSONObject("usage").getInt("output_tokens"));
        s.hub(run("req-i", "clip", "jpeg"));
        assertFalse("image results carry no usage", s.ofType("result").get(1).has("usage"));
    }

    static String chatRun(String id, boolean stream) throws Exception {
        JSONObject o = new JSONObject(run(id, "gemma", "{\"messages\":[]}")).put("contentType", "application/json");
        if (stream) o.put("stream", true);
        return o.toString();
    }

    static List<String> features(FakeSocket s) throws Exception {
        JSONObject h = s.ofType("hello").get(0);
        List<String> out = new ArrayList<>();
        org.json.JSONArray f = h.optJSONArray("features");
        for (int i = 0; f != null && i < f.length(); i++) out.add(f.getString(i));
        return out;
    }

    @Test public void helloAnnouncesChatStreamAndCancelOnlyWithALoadedChatEngine() throws Exception {
        FakeSocket off = connected();
        assertEquals(List.of("sealed-others", "revocations"), features(off));
        link.stop();
        backend.streams = true;
        FakeSocket on = connected();
        assertEquals(List.of("chat-stream", "cancel", "sealed-others", "revocations"), features(on));
    }

    @Test public void aStreamedChatRunSendsChunksThenItsResult() throws Exception {
        backend.streams = true;
        FakeSocket s = connected();
        s.hub(chatRun("c1", true));
        List<JSONObject> chunks = s.ofType("chunk");
        assertEquals(2, chunks.size());
        assertEquals("c1", chunks.get(0).getString("id"));
        assertEquals("Hel", chunks.get(0).getJSONObject("data").getJSONArray("choices").getJSONObject(0).getJSONObject("delta").getString("content"));
        assertEquals("lo", chunks.get(1).getJSONObject("data").getJSONArray("choices").getJSONObject(0).getJSONObject("delta").getString("content"));
        JSONObject r = s.ofType("result").get(0);
        assertEquals(200, r.getInt("status"));
        assertEquals(3, r.getJSONObject("usage").getInt("output_tokens"));
        int last = -1, firstResult = -1;
        synchronized (s.sent) {
            for (int i = 0; i < s.sent.size(); i++) {
                String t = new JSONObject(s.sent.get(i)).getString("type");
                if (t.equals("chunk")) last = i;
                if (t.equals("result") && firstResult < 0) firstResult = i;
            }
        }
        assertTrue("chunks before the result", last < firstResult);
        // the same run without "stream": one piece
        s.hub(chatRun("c2", false));
        assertEquals(2, s.ofType("chunk").size());
        assertEquals(200, s.ofType("result").get(1).getInt("status"));
    }

    @Test public void noChunksWhenTheHelloDidNotAnnounceChatStream() throws Exception {
        FakeSocket s = connected();         // the engine was still loading at hello time
        backend.streams = true;
        s.hub(chatRun("c1", true));         // a hub that streams anyway gets one piece
        assertTrue(s.ofType("chunk").isEmpty());
        assertEquals(200, s.ofType("result").get(0).getInt("status"));
        assertTrue(backend.jobs.get(0).sink() == null);
    }

    @Test public void aCancelFrameStopsTheRunWhichStillAnswers() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 2);
        backend.streams = true;
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(chatRun("c1", true));
        long end = System.currentTimeMillis() + 5_000;
        while (s.ofType("chunk").isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        s.hub("{\"type\":\"cancel\",\"id\":\"other\"}"); // unknown ids are ignored
        s.hub("{\"type\":\"cancel\",\"id\":\"c1\"}");
        while (s.ofType("result").isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        JSONObject r = s.ofType("result").get(0);
        assertEquals("c1", r.getString("id"));
        assertEquals(499, r.getInt("status"));
        assertEquals(1, s.ofType("chunk").size());
        assertEquals(0, link.status().inFlight);
    }

    @Test public void noChunkFollowsACancelFrame() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 2);
        backend.streams = true;
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(chatRun("c1", true));
        long end = System.currentTimeMillis() + 5_000;
        while (s.ofType("chunk").isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        dev.kinherd.app.chat.ChatModels.Job.Sink sink = backend.jobs.get(0).sink();
        s.hub("{\"type\":\"cancel\",\"id\":\"c1\"}");
        assertFalse("a chunk the engine had in hand after the cancel is not sent", sink.chunk(CHUNK_LO));
        while (s.ofType("result").isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        assertEquals(1, s.ofType("chunk").size());
        assertEquals(499, s.ofType("result").get(0).getInt("status"));
    }

    @Test public void aRepeatedRunIdIsRefusedAndTheRunningJobKeepsItsCancel() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 4);
        backend.streams = true;
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(chatRun("c1", true));
        long end = System.currentTimeMillis() + 5_000;
        while (s.ofType("chunk").isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        s.hub(chatRun("c1", true));
        JSONObject dup = s.ofType("result").get(0);
        assertEquals("c1", dup.getString("id"));
        assertEquals(409, dup.getInt("status"));
        assertEquals(1, backend.jobs.size());
        assertEquals(1, link.status().inFlight);
        s.hub("{\"type\":\"cancel\",\"id\":\"c1\"}"); // still reaches the first run
        while (s.ofType("result").size() < 2 && System.currentTimeMillis() < end) Thread.sleep(5);
        assertEquals(499, s.ofType("result").get(1).getInt("status"));
        assertEquals(0, link.status().inFlight);
    }

    @Test public void aDroppedLinkCancelsItsRuns() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 2);
        backend.streams = true;
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(chatRun("c1", true));
        long end = System.currentTimeMillis() + 5_000;
        while (backend.jobs.isEmpty() && System.currentTimeMillis() < end) Thread.sleep(5);
        s.events.failed(s, "reset", 0);
        while (!backend.jobs.get(0).cancelled() && System.currentTimeMillis() < end) Thread.sleep(5);
        assertTrue(backend.jobs.get(0).cancelled());
        assertTrue("its result is dropped", s.ofType("result").isEmpty());
    }

    @Test public void aChatEngineThatLoadsAfterTheHelloSaysSoInANewHelloWhenIdle() throws Exception {
        FakeSocket s = connected();
        assertFalse(features(s).contains("chat-stream"));
        backend.streams = true;              // the model finished loading
        timer.advance(30_000);               // next heartbeat: no job in flight, so a new hello
        assertEquals(2, sockets.size());
        assertEquals(Integer.valueOf(1000), s.closedWith);
        FakeSocket again = sockets.get(1);
        again.open();
        assertEquals(List.of("chat-stream", "cancel", "sealed-others", "revocations"), features(again));
        again.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        timer.advance(30_000);
        assertEquals("no further reconnects", 2, sockets.size());
    }

    @Test public void malformedRunGetsA400AndUnknownMessagesAreIgnored() throws Exception {
        FakeSocket s = connected();
        s.hub("{\"type\":\"run\",\"id\":\"r9\",\"model\":\"clip\",\"bodyB64\":\"%%%\"}");
        JSONObject r = s.ofType("result").get(0);
        assertEquals("r9", r.getString("id"));
        assertEquals(400, r.getInt("status"));
        int n = s.sent.size();
        s.hub("{\"type\":\"something-new\"}");
        assertEquals(n, s.sent.size());
        assertEquals(HubLink.State.CONNECTED, link.status().state);
    }

    @Test public void runsBeforeWelcomeAreRefused() throws Exception {
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        s.hub(run("early", "clip", "x"));
        assertEquals(503, s.ofType("result").get(0).getInt("status"));
        assertTrue(backend.calls.isEmpty());
    }

    @Test public void concurrentJobsUpToTheLimitThenBusy() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 2);
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        s.hub(run("b", "clip", "2"));
        s.hub(run("c", "clip", "3"));                      // a and b still running
        JSONObject busy = s.ofType("result").get(0);
        assertEquals("c", busy.getString("id"));
        assertEquals(429, busy.getInt("status"));
        assertEquals("busy", busy.getJSONObject("body").getJSONObject("error").getString("code"));
        assertEquals(2, link.status().inFlight);
        backend.gate.countDown();
        long deadline = System.currentTimeMillis() + 5_000;
        while (s.ofType("result").size() < 3 && System.currentTimeMillis() < deadline) Thread.sleep(5);
        List<String> ids = new ArrayList<>();
        for (JSONObject o : s.ofType("result")) ids.add(o.getString("id") + ":" + o.getInt("status"));
        assertTrue(ids.toString(), ids.containsAll(List.of("a:200", "b:200", "c:429")));
        assertEquals(0, link.status().inFlight);
        assertEquals(1, link.status().busy);
    }

    @Test public void resultsForADeadSocketAreDropped() throws Exception {
        pool = Executors.newCachedThreadPool();
        link = link(pool, 2);
        backend.gate = new CountDownLatch(1);
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        s.events.failed(s, "reset", 0);
        backend.gate.countDown();
        pool.shutdown();
        pool.awaitTermination(5, TimeUnit.SECONDS);
        assertTrue(s.ofType("result").isEmpty());
        assertEquals(0, link.status().inFlight);
    }

    // ---- benchmarks ----

    static RunStats stats(String id, ModelStatus.State st, String backend, String err, int samples) {
        double[] d = new double[samples];
        for (int i = 0; i < samples; i++) d[i] = 10 + i;
        return new RunStats(id, "1", st, backend, err, st == ModelStatus.State.LOADED ? 1 : 0, List.of(), d);
    }

    @Test public void benchmarksAfterWelcomeHeartbeatAndOnRequest() throws Exception {
        FakeSocket s = connected();
        assertTrue(s.ofType("benchmark").isEmpty());       // nothing measured yet
        backend.stats = List.of(stats("clip", ModelStatus.State.LOADED, "litert-gpu", null, 3));
        timer.advance(30_000);
        assertTrue(s.ofType("benchmark").isEmpty());       // 3 samples < MIN_SAMPLES
        s.hub("{\"type\":\"benchmark\"}");                  // on demand: any sample counts
        JSONObject b = s.ofType("benchmark").get(0);
        JSONObject r = b.getJSONArray("results").getJSONObject(0);
        assertEquals("clip", r.getString("model"));
        assertEquals("works", r.getString("status"));
        assertEquals("litert-gpu", r.getString("backend"));
        assertEquals(11.0, r.getDouble("p50ms"), 0.01);
        assertEquals(12.0, r.getDouble("p95ms"), 0.01);
        backend.stats = List.of(stats("clip", ModelStatus.State.LOADED, "litert-gpu", null, 10),
                stats("yolo", ModelStatus.State.ERROR, null, "no accelerator could load yolo", 0));
        timer.advance(30_000);
        List<JSONObject> all = s.ofType("benchmark");
        assertEquals(2, all.size());
        JSONArray rs = all.get(1).getJSONArray("results");
        assertEquals(1, rs.length());                       // clip was sent < 6 h ago
        assertEquals("fails", rs.getJSONObject(0).getString("status"));
        assertTrue(rs.getJSONObject(0).getString("notes").contains("no accelerator"));
        link.rehello();                                     // the old connection may have been dead: both again, once
        FakeSocket next = sockets.get(1);
        next.open();
        next.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        timer.advance(30_000);
        assertEquals(1, next.ofType("benchmark").size());
        assertEquals(2, next.ofType("benchmark").get(0).getJSONArray("results").length());
    }

    @Test public void describeShowsJobsAndLastError() throws Exception {
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        s.events.failed(s, "Software caused connection abort", 0);
        String d = link.describe();
        assertTrue(d, d.contains("backoff 1 s"));
        assertTrue(d, d.contains("Jobs served: 1"));
        assertTrue(d, d.contains("Last error: Software caused connection abort"));
        assertFalse(d, d.contains(TOKEN));
    }

    @Test public void endpointNeverPrintsTheToken() {
        HubEndpoint e = HubEndpoint.of("wss://hub.example.com", TOKEN, null);
        assertFalse(e.toString().contains(TOKEN));
    }

    // ---- recipes extension ----

    @Test public void recipesFramesReachTheExtensionAndQueuedFramesGoOutAfterWelcome() throws Exception {
        java.util.concurrent.ScheduledExecutorService w = java.util.concurrent.Executors.newSingleThreadScheduledExecutor();
        dev.kinherd.app.recipe.RecipeManager m = new dev.kinherd.app.recipe.RecipeManager(new dev.kinherd.app.recipe.RecipeStore(null),
                () -> null, () -> false, w, now::get);
        link.setExtension(m);
        m.send(NodeProtocol.recipeStatus("tv", 2, "applied", "ok")); // no link yet: queued
        FakeSocket s = connected();
        JSONObject st = s.ofType("recipeStatus").get(0);
        assertEquals("tv", st.getString("recipe"));
        assertEquals(2, st.getInt("version"));
        assertEquals("applied", st.getString("status"));
        s.hub("{\"type\":\"recipes\",\"recipes\":[{\"schema\":1,\"id\":\"r\",\"version\":1,\"match\":{},\"node\":{\"adapter\":\"android\"}}]}");
        assertEquals(1, m.entries().size());
        assertTrue(link.send("{\"type\":\"x\"}"));
        link.stop();
        assertFalse(link.send("{\"type\":\"x\"}"));
        w.shutdownNow();
    }

    @Test public void httpBaseOfTheHub() {
        assertEquals("https://hub.example.com", HubEndpoint.of("wss://hub.example.com", TOKEN, null).httpBase());
        assertEquals("https://10.0.0.2:8095", HubEndpoint.of("wss://10.0.0.2:8095/v1/nodes/connect", TOKEN, null).httpBase());
    }

    @Test public void pendingNodeShowsWaitingForApprovalUntilApproved() throws Exception {
        link.start();
        FakeSocket s = sockets.get(0);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30,\"pending\":true}");
        assertTrue(link.status().pending);
        assertEquals("connected to home-hub · waiting for approval on the hub", link.status().headline());
        s.hub("{\"type\":\"approval\",\"status\":\"approved\"}");
        assertFalse(link.status().pending);
        assertEquals("connected to home-hub", link.status().headline());
    }

    // ---- a new hello (a fresh device probe) ----

    @Test public void aNewHelloWaitsForTheRunningJobsAndTheirResults() throws Exception {
        List<Runnable> jobs = new ArrayList<>();
        link = link(jobs::add, 4);
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        s.hub(run("b", "clip", "2"));
        link.rehelloWhenIdle();
        link.rehelloWhenIdle();                             // asked twice: still one
        assertNull(s.closedWith);
        jobs.get(0).run();
        assertNull(s.closedWith);
        jobs.get(1).run();
        assertEquals(2, s.ofType("result").size());         // both were sent before the close
        assertEquals(Integer.valueOf(1000), s.closedWith);
        assertEquals(2, sockets.size());
        sockets.get(1).open();
        assertEquals(1, sockets.get(1).ofType("hello").size());
        timer.advance(HubLink.REHELLO_MAX_MS);
        assertEquals("the time limit is gone with the wait", 0, sockets.stream().skip(1).filter(x -> Integer.valueOf(1000).equals(x.closedWith)).count());
    }

    @Test public void aNewHelloWaitsTenMinutesAtMostAndNotAtAllWhenIdle() throws Exception {
        link = link(r -> {}, 4);                            // a job that never ends
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        link.rehelloWhenIdle();
        timer.advance(HubLink.REHELLO_MAX_MS - 1);
        assertNull(s.closedWith);
        timer.advance(1);
        assertEquals(Integer.valueOf(1000), s.closedWith);

        link.stop();
        link = link(Runnable::run, 4);
        FakeSocket idle = connected();
        link.rehelloWhenIdle();
        assertEquals(Integer.valueOf(1000), idle.closedWith);
    }

    @Test public void aReconnectMeanwhileIsTheNewHello() throws Exception {
        List<Runnable> jobs = new ArrayList<>();
        link = link(jobs::add, 4);
        FakeSocket s = connected();
        s.hub(run("a", "clip", "1"));
        link.rehelloWhenIdle();
        s.events.closed(s, 1006, "");
        timer.advance(1_000);
        FakeSocket next = sockets.get(1);
        next.open();
        next.hub("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        jobs.get(0).run();
        timer.advance(HubLink.REHELLO_MAX_MS);
        assertNull(next.closedWith);
        assertEquals(2, sockets.size());
    }
}
