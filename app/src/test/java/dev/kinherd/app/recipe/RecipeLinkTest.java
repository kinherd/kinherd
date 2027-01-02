// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.node.Backoff;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.RunStats;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;

/** The real hub link and the recipes: what may start while a welcome is still being worked on. */
public class RecipeLinkTest {
    private static final String WELCOME = "{\"type\":\"welcome\",\"hub\":\"h\",\"heartbeatSec\":30}";

    final ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
    final RecipeApplyTest.FakeEnv env = new RecipeApplyTest.FakeEnv();
    final RecipeStore store = new RecipeStore(null);
    long now = 1_000_000_000;
    final RecipeManager manager = new RecipeManager(store, () -> env, () -> true, lists, worker, () -> now);
    HubLink link;
    HubLink.Socket socket;
    HubLink.Events hub;
    final List<String> arrived = Collections.synchronizedList(new ArrayList<>()); // the recipeStatus frames the hub got
    volatile boolean dead; // the link takes frames and loses them
    /** Runs between {@link HubLink.State#CONNECTED} and {@link HubLink.Extension#welcomed}. */
    volatile Runnable duringWelcome = () -> {};

    @Before public void setUp() { connect(); }

    @After public void tearDown() { lists.shutdownNow(); worker.shutdownNow(); }

    /** A new core: its own link on the same manager. */
    private void connect() {
        HubLink.Connector connector = (ep, events) -> {
            hub = events;
            return socket = new HubLink.Socket() {
                @Override public boolean send(String text) {
                    if (!dead && text.contains("\"recipeStatus\"")) arrived.add(text);
                    return true;
                }
                @Override public void close(int code, String reason) {}
            };
        };
        HubLink.Backend backend = new HubLink.Backend() {
            @Override public HubLink.Answer run(String hubName, String model, String contentType, byte[] body) { return null; }
            @Override public JSONArray models() { return new JSONArray(); }
            @Override public int queue() { return 0; }
            @Override public List<RunStats> stats() { return List.of(); }
            @Override public void ticketKeys(Map<String, byte[]> keys) { duringWelcome.run(); }
        };
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", "n".repeat(40), null), connector, backend, (r, ms) -> () -> {}, Runnable::run, 1,
                Backoff.standard(), Clock.SYSTEM, "tv", "1", new JSONObject());
        link.setExtension(manager);
        env.link = link;
        link.start();
    }

    private void settle() {
        try { for (int i = 0; i < 2; i++) { RecipeApplyTest.drain(lists); RecipeApplyTest.drain(worker); } }
        catch (Exception e) { throw new IllegalStateException(e); }
    }

    /** The retry timer may fire at any time, also between the two halves of a welcome: on the same link and on a new core's. */
    @Test(timeout = 20_000) public void aRetryThatFallsIntoAWelcomeWaitsForItsLists() throws Exception {
        for (boolean newCore : new boolean[]{false, true}) {
            store.dropOutcome("tv");
            env.trusting = true;
            String recipes = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + RecipeApplyTest.BODY + "}") + "]}";
            manager.setTrustHandler(t -> env.trusting = false);
            env.installError = new IOException("connection reset");
            hub.text(socket, WELCOME);
            hub.text(socket, recipes);
            settle();
            assertTrue(store.outcome("tv").notes, store.outcome("tv").retryAtMs > 0);
            env.installError = null;
            env.calls.clear();
            now += 3600_000;
            if (newCore) { link.stop(); connect(); } else link.rehello();
            boolean[] fired = {false};
            duringWelcome = () -> {
                assertEquals(HubLink.State.CONNECTED, link.status().state);
                manager.trustChanged(); // stands in for the timer: both look for due recipes on the lists thread
                settle();
                fired[0] = true;
            };
            hub.text(socket, WELCOME);
            duringWelcome = () -> {};
            assertTrue(fired[0]);
            assertEquals(List.of(), env.calls);
            hub.text(socket, "{\"type\":\"trust\"}"); // takes the key away
            hub.text(socket, recipes);
            settle();
            assertEquals(List.of(), env.calls);
        }
    }

    /** What the hub hears with a new connection, its welcome and the same list twice: "status notes request" of each report. */
    private List<String> reconnect(String recipes) throws Exception {
        arrived.clear();
        link.rehello();
        hub.text(socket, WELCOME);
        for (int i = 0; i < 2; i++) { hub.text(socket, recipes); settle(); }
        List<String> out = new ArrayList<>();
        for (String s : arrived) { JSONObject o = new JSONObject(s); out.add(o.getString("status") + " " + o.getString("notes") + " " + o.optString("request")); }
        return out;
    }

    /** A recipe ends while the link is dead and nobody has noticed: the hub hears of it with the next connection. */
    @Test(timeout = 20_000) public void howARecipeEndedIsToldAgainWithEachConnection() throws Exception {
        String recipes = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + RecipeApplyTest.BODY + "}") + "]}";
        env.onSend = () -> manager.send(env.sent.get(env.sent.size() - 1));
        env.duringInstall = () -> dead = true;
        hub.text(socket, WELCOME);
        hub.text(socket, recipes);
        settle();
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
        assertEquals(List.of(), arrived);
        dead = false;
        env.duringInstall = () -> {};
        for (int i = 0; i < 2; i++) assertEquals(List.of("applied " + store.outcome("tv").notes + " "), reconnect(recipes));
        assertEquals(1, env.installs());

        // the hub keeps one status per version: the newest, here that of an add-on
        store.record(RecipeManager.addOnKey("req-1", "tv"), 2, RecipeApplier.FAILED, "cut (trying again in 5 min)", now + 1, "", 2, now + 300_000, false);
        assertEquals(List.of("failed cut req-1"), reconnect(recipes));
        store.record("tv", 2, RecipeApplier.SKIPPED, "no", now + 2);
        assertEquals(List.of("skipped no "), reconnect(recipes));
        store.record("tv", 1, RecipeApplier.APPLIED, "", now + 3); // of another version: the new one applies and tells its own
        store.dropOutcome(RecipeManager.addOnKey("req-1", "tv"));
        List<String> told = reconnect(recipes);
        assertEquals(List.of("applied " + store.outcome("tv").notes + " "), told);
    }

    /** "No recipe for this device" may be said only about what this connection's hub has sent. */
    @Test(timeout = 20_000) public void theListOfAnEarlierConnectionDoesNotCount() {
        assertFalse(manager.listArrived());
        hub.text(socket, WELCOME);
        settle();
        assertFalse(manager.listArrived());
        hub.text(socket, "{\"type\":\"recipes\",\"recipes\":[]}");
        settle();
        assertTrue("an empty list is an answer", manager.listArrived());
        link.rehello();
        hub.text(socket, WELCOME);
        assertFalse(manager.listArrived());
    }

    /** The end of a welcome whose connection is gone says nothing about the connection after it. */
    @Test(timeout = 20_000) public void aLateWelcomeDoesNotMakeTheNextConnectionReady() throws Exception {
        CountDownLatch inside = new CountDownLatch(1), finish = new CountDownLatch(1);
        duringWelcome = () -> { inside.countDown(); RecipeApplyTest.await(finish); };
        HubLink.Events events = hub;
        HubLink.Socket old = socket;
        Thread late = new Thread(() -> events.text(old, WELCOME));
        late.start();
        RecipeApplyTest.await(inside);
        link.rehello();
        duringWelcome = () -> {
            finish.countDown();
            try { late.join(); } catch (InterruptedException e) { throw new IllegalStateException(e); }
            assertFalse(link.ready());
        };
        hub.text(socket, WELCOME);
        assertTrue(link.ready());
        link.rehello();
        assertFalse(link.ready());
    }
}
