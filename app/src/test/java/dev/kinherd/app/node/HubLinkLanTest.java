// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.sched.RunStats;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Before;
import org.junit.Test;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/** LAN-first endpoint selection, fallback to the public URL and failback (docs/NODE_PROTOCOL.md "LAN-first"). */
public class HubLinkLanTest {
    static final String TOKEN = "n".repeat(40);
    static final String PUBLIC = "wss://hub.example.com/v1/nodes/connect";
    static final String LAN = "wss://192.168.20.20:8443/v1/nodes/connect";
    static final String PIN = "ab".repeat(32);

    final AtomicLong now = new AtomicLong(1_000_000);

    static final class Sock implements HubLink.Socket {
        final HubEndpoint ep;
        final HubLink.Events ev;
        final List<String> sent = Collections.synchronizedList(new ArrayList<>());
        volatile Integer closed;
        Sock(HubEndpoint ep, HubLink.Events ev) { this.ep = ep; this.ev = ev; }
        @Override public boolean send(String t) { if (closed != null) return false; sent.add(t); return true; }
        @Override public void close(int code, String reason) { closed = code; }
        void welcome(String extra) { ev.opened(this); ev.text(this, "{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30" + extra + "}"); }
        void fail(int http) { ev.failed(this, "connect failed", http); }
    }

    final List<Sock> sockets = new ArrayList<>();
    final List<String> probed = new ArrayList<>();
    volatile boolean lanUp;

    final HubLink.Connector connector = new HubLink.Connector() {
        @Override public HubLink.Socket open(HubEndpoint hub, HubLink.Events events) { Sock s = new Sock(hub, events); sockets.add(s); return s; }
        @Override public void probe(HubEndpoint ep, HubLink.Probe done) { probed.add(ep.url + " " + ep.certSha256 + " " + ep.token.length()); done.result(lanUp); }
    };

    final class Timer implements HubLink.Timer {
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
    }

    final Timer timer = new Timer();
    final List<List<NodeProtocol.LanEndpoint>> saved = new ArrayList<>();
    volatile java.util.concurrent.CountDownLatch gate;

    final HubLink.Backend backend = new HubLink.Backend() {
        @Override public HubLink.Answer run(String h, String m, String ct, byte[] b) {
            java.util.concurrent.CountDownLatch g = gate;
            if (g != null) try { g.await(); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            return new HubLink.Answer(200, "{}");
        }
        @Override public JSONArray models() { return new JSONArray(); }
        @Override public int queue() { return 0; }
        @Override public List<RunStats> stats() { return List.of(); }
        @Override public void lanEndpoints(List<NodeProtocol.LanEndpoint> eps) { saved.add(eps); }
    };

    HubLink link;

    @Before public void setUp() throws Exception {
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, backend, timer, Runnable::run, 4,
                new Backoff(1_000, 60_000, () -> 0.0), now::get, "phone", "0.3", new JSONObject());
    }

    Sock last() { return sockets.get(sockets.size() - 1); }

    static List<NodeProtocol.LanEndpoint> lan(String url, String pin) { return List.of(new NodeProtocol.LanEndpoint(url, pin)); }

    static String lanField(String url, String pin) { return ",\"lan\":[{\"url\":\"" + url + "\",\"certSha256\":\"" + pin + "\"}]"; }

    @Test public void dialsTheLanEndpointFirstWithItsPin() {
        link.setLan(lan(LAN, PIN));
        link.start();
        assertEquals(1, sockets.size());
        assertEquals(LAN, last().ep.url);
        assertEquals(PIN, last().ep.certSha256);
        assertEquals(TOKEN, last().ep.token);
        last().welcome(lanField(LAN, PIN));
        HubLink.Status st = link.status();
        assertEquals(HubLink.State.CONNECTED, st.state);
        assertTrue(st.lan);
        assertEquals(LAN, st.url);
        assertEquals("connected to home-hub (LAN)", st.headline());
        assertTrue(saved.isEmpty()); // the same list: nothing to save
        timer.advance(HubLink.FAILBACK_MS * 3);
        assertTrue(probed.isEmpty()); // already on the LAN
    }

    @Test public void aFailedLanDialFallsBackToThePublicUrlAtOnce() {
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(0);
        assertEquals(2, sockets.size());
        assertEquals(PUBLIC, last().ep.url);
        assertEquals(HubLink.State.CONNECTING, link.status().state); // no backoff between candidates
        last().welcome(lanField(LAN, PIN));
        assertFalse(link.status().lan);
        assertEquals(PUBLIC, link.status().url);
    }

    @Test public void aSilentLanEndpointTimesOutAfterTheShortHandshake() {
        link.setLan(lan(LAN, PIN));
        link.start();
        timer.advance(HubLink.LAN_HANDSHAKE_MS - 1);
        assertEquals(1, sockets.size());
        timer.advance(1);
        assertEquals(1002, (int) sockets.get(0).closed);
        assertEquals(PUBLIC, last().ep.url);
    }

    @Test public void allCandidatesFailedThenBackoffAndStartOverWithLan() {
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(0);
        last().fail(0);
        assertEquals(HubLink.State.BACKOFF, link.status().state);
        assertEquals(2, sockets.size());
        timer.advance(1_000);
        assertEquals(3, sockets.size());
        assertEquals(LAN, last().ep.url);
    }

    @Test public void aLanEndpointThatRefusesTheTokenLeadsToThePublicUrlAtOnce() {
        for (int http : new int[]{401, 403}) {
            sockets.clear();
            link.stop();
            link.setLan(lan(LAN, PIN));
            link.start();
            last().fail(http);
            assertEquals(2, sockets.size());
            assertEquals(PUBLIC, last().ep.url);
            assertFalse(link.status().lastError, link.status().lastError.contains("token")); // nobody has to pair again
            last().welcome(lanField(LAN, PIN));
            assertEquals(HubLink.State.CONNECTED, link.status().state);
            assertFalse(link.status().lan);
        }
    }

    @Test public void aTokenThePublicUrlRejectsToo() {
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(401);
        last().fail(401);
        assertEquals(HubLink.State.BACKOFF, link.status().state);
        assertTrue(link.status().lastError.contains("rejected"));
        timer.advance(29_999);                           // the slowest rate, then the LAN first again
        assertEquals(2, sockets.size());
        timer.advance(1);
        assertEquals(3, sockets.size());
        assertEquals(LAN, last().ep.url);
    }

    /** Runs {@code ms} with a LAN that answers the health check and refuses the WebSocket; the public connections dropped. */
    int publicDrops(long ms) {
        lanUp = true;
        int drops = 0;
        for (long t = 0; t < ms; t += 1_000) {
            Sock s = last();
            if (!s.ep.url.equals(PUBLIC)) s.fail(403);
            else if (s.sent.isEmpty()) s.welcome(lanField(LAN, PIN));
            timer.advance(1_000);
            if (s.closed != null && s.ep.url.equals(PUBLIC)) drops++;
        }
        return drops;
    }

    /** A proxy on the LAN that passes /healthz and refuses the upgrade must not cost the public link every two minutes. */
    @Test public void aFailbackThatTheLanRefusesDoublesTheInterval() {
        link.setLan(lan(LAN, PIN));
        link.start();
        int drops = publicDrops(2 * 3600_000);
        assertTrue("public links dropped in 2 hours: " + drops, drops >= 2 && drops <= 7);
        for (Sock s = last(); !s.ep.url.equals(LAN); s = last()) { // the LAN takes the node again
            if (s.sent.isEmpty()) s.welcome(lanField(LAN, PIN));
            timer.advance(1_000);
        }
        last().welcome(lanField(LAN, PIN));
        assertTrue(link.status().lan);
        last().ev.closed(last(), 1006, "");
        timer.advance(1_000);
        last().fail(0);
        Sock pub = last();
        pub.welcome(lanField(LAN, PIN));
        timer.advance(HubLink.FAILBACK_MS);              // after a LAN welcome: the short interval again
        assertEquals(1000, (int) pub.closed);
    }

    /** What a discovery adds is no new list from the hub: it does not start the short interval again. */
    @Test public void aDiscoveredEndpointThatRefusesDoesNotRestartTheInterval() {
        link.setDiscovery(done -> done.accept(lan(MOVED, PIN)));
        link.setLan(lan(LAN, PIN));
        link.start();
        int drops = publicDrops(2 * 3600_000);
        assertTrue("public links dropped in 2 hours: " + drops, drops >= 2 && drops <= 7);
        assertTrue(saved.isEmpty());                     // the hub's list never changed
    }

    @Test public void learnsTheLanFromTheWelcomeAndFailsBackWhenItAnswers() {
        link.start();                                   // nothing known yet: public only
        assertEquals(PUBLIC, last().ep.url);
        Sock pub = last();
        pub.welcome(lanField(LAN, PIN) .replace("]", ",{\"url\":\"ws://192.168.20.20:8080\"}]")); // the ws:// entry is dropped
        assertEquals(1, saved.size());
        assertEquals(lan(LAN, PIN), saved.get(0));
        assertEquals(lan(LAN, PIN), link.lan());

        lanUp = false;
        timer.advance(HubLink.FAILBACK_MS);
        assertEquals(1, probed.size());
        assertEquals(LAN + " " + PIN + " 40", probed.get(0));
        assertNull(pub.closed);                         // LAN still down: stay

        lanUp = true;
        timer.advance(HubLink.FAILBACK_MS);              // backed off after the failed round: not yet
        assertNull(pub.closed);
        timer.advance(HubLink.FAILBACK_MS);              // 2 × FAILBACK_MS after the failed round
        assertEquals(1000, (int) pub.closed);
        assertEquals(LAN, last().ep.url);
        last().welcome(lanField(LAN, PIN));
        assertTrue(link.status().lan);
    }

    @Test public void failbackBacksOffWhileTheLanStaysUnreachable() throws Exception {
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(0);
        Sock pub = last();
        pub.welcome(lanField(LAN, PIN));
        lanUp = false;
        long wait = HubLink.FAILBACK_MS;
        for (int round = 1; round <= 6; round++) {
            timer.advance(wait);
            assertEquals("round " + round, round, probed.size());
            wait = Math.min(wait * 2, HubLink.FAILBACK_MAX_MS);
        }
        // capped: two more rounds at the maximum, never faster
        timer.advance(HubLink.FAILBACK_MAX_MS - 1);
        assertEquals(6, probed.size());
        timer.advance(1);
        assertEquals(7, probed.size());
        assertNull(pub.closed);
    }

    @Test public void noFailbackWhileAJobRuns() throws Exception {
        java.util.concurrent.ExecutorService pool = java.util.concurrent.Executors.newSingleThreadExecutor();
        try {
            link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, backend, timer, pool, 4,
                    new Backoff(1_000, 60_000, () -> 0.0), now::get, "phone", "0.3", new JSONObject());
            link.setLan(lan(LAN, PIN));
            link.start();
            last().fail(0);
            Sock pub = last();
            pub.welcome(lanField(LAN, PIN));
            gate = new java.util.concurrent.CountDownLatch(1);
            pub.ev.text(pub, new JSONObject().put("type", "run").put("id", "r1").put("model", "clip").put("bodyB64", "aGk=").toString());
            lanUp = true;
            timer.advance(HubLink.FAILBACK_MS);
            assertNull(pub.closed);                     // busy: check again later
            assertTrue(probed.isEmpty());
            gate.countDown();
            for (int i = 0; i < 200 && link.status().inFlight > 0; i++) Thread.sleep(5);
            timer.advance(HubLink.FAILBACK_MS);
            assertEquals(1000, (int) pub.closed);
            assertEquals(LAN, last().ep.url);
        } finally {
            pool.shutdownNow();
        }
    }

    @Test public void aWelcomeWithoutLanForgetsIt() {
        link.setLan(lan(LAN, PIN));
        link.start();
        last().welcome("");
        assertEquals(1, saved.size());
        assertTrue(saved.get(0).isEmpty());
        assertTrue(link.lan().isEmpty());
    }

    @Test public void lanEntriesAreCleaned() throws Exception {
        JSONArray a = new JSONArray()
                .put(new JSONObject().put("url", "wss://192.168.20.20:8443").put("certSha256", PIN.toUpperCase()))
                .put(new JSONObject().put("url", "ws://192.168.20.20:8080"))
                .put(new JSONObject().put("url", "https://192.168.20.20:8443"))
                .put(new JSONObject().put("url", "wss://hub.lan").put("certSha256", "abc"))
                .put(new JSONObject().put("url", "wss://u:p@hub.lan"))
                .put(new JSONObject().put("url", LAN))
                .put("junk")
                .put(new JSONObject().put("url", "wss://hub.lan:8443/v1/nodes/connect"));
        List<NodeProtocol.LanEndpoint> got = NodeProtocol.lan(a);
        assertEquals(2, got.size());
        assertEquals(new NodeProtocol.LanEndpoint(LAN, PIN), got.get(0));
        assertEquals(new NodeProtocol.LanEndpoint("wss://hub.lan:8443/v1/nodes/connect", null), got.get(1));
        assertEquals(got, NodeProtocol.lan(NodeProtocol.lanJson(got)));
        assertTrue(NodeProtocol.lan(null).isEmpty());
    }

    static final String MOVED = "wss://192.168.20.21:8444/v1/nodes/connect";

    @Test public void aStaleLanListAsksDiscoveryAndDialsOnlyKnownPins() {
        List<Integer> asked = new ArrayList<>();
        link.setDiscovery(done -> {
            asked.add(1);
            done.accept(List.of(new NodeProtocol.LanEndpoint("wss://10.9.9.9:8443/v1/nodes/connect", "00".repeat(32)), // spoofed: other pin
                    new NodeProtocol.LanEndpoint("ws://10.9.9.8:8443", PIN),                                         // clear text
                    new NodeProtocol.LanEndpoint(MOVED, PIN)));                                                      // the hub, moved
        });
        link.setLan(lan(LAN, PIN));
        link.start();
        assertEquals(LAN, last().ep.url);
        last().fail(0);                                  // remembered endpoint gone
        assertEquals(1, asked.size());
        assertEquals(MOVED, last().ep.url);              // not the spoofed one, not the public URL
        assertEquals(PIN, last().ep.certSha256);
        last().welcome(lanField(MOVED, PIN));
        assertTrue(link.status().lan);
        assertEquals(lan(MOVED, PIN), link.lan());
    }

    @Test public void discoveryNothingUsefulFallsBackToPublicAndIsRateLimited() {
        List<Integer> asked = new ArrayList<>();
        link.setDiscovery(done -> { asked.add(1); done.accept(List.of(new NodeProtocol.LanEndpoint(MOVED, "cd".repeat(32)))); });
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(0);
        assertEquals(PUBLIC, last().ep.url);
        last().fail(0);                                   // public down too: backoff, start over
        timer.advance(1_000);
        assertEquals(LAN, last().ep.url);
        last().fail(0);
        assertEquals(PUBLIC, last().ep.url);              // within DISCOVER_EVERY_MS: no second browse
        assertEquals(1, asked.size());
    }

    @Test public void aDiscoveryThatNeverAnswersTimesOut() {
        link.setDiscovery(done -> {});                    // never calls back
        link.setLan(lan(LAN, PIN));
        link.start();
        last().fail(0);
        assertEquals(1, sockets.size());
        timer.advance(HubLink.DISCOVER_TIMEOUT_MS);
        assertEquals(PUBLIC, last().ep.url);
    }

    @Test public void noKnownPinNoDiscoveredEndpoint() {
        List<NodeProtocol.LanEndpoint> found = List.of(new NodeProtocol.LanEndpoint(MOVED, PIN));
        assertTrue(HubLink.discovered(found, List.of()).isEmpty());
        assertTrue(HubLink.discovered(found, List.of(new NodeProtocol.LanEndpoint(LAN, null))).isEmpty());
        assertEquals(found, HubLink.discovered(found, lan(LAN, PIN)));
        assertTrue(HubLink.discovered(found, lan(MOVED, PIN)).isEmpty()); // already known
    }
}
