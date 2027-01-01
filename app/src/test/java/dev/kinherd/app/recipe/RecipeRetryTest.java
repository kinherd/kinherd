// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.trust.TestKeys;

import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.io.IOException;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.ScheduledThreadPoolExecutor;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

/** When a recipe that did not get through is tried again, and when it is not. */
public class RecipeRetryTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    final RecipeApplyTest.FakeEnv env = new RecipeApplyTest.FakeEnv();
    ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
    File file;
    RecipeStore store;
    RecipeManager manager;
    String frame;
    volatile long now = 1_000_000_000;
    boolean auto = true;

    @Before public void setUp() throws Exception {
        file = new File(tmp.getRoot(), "recipes.json");
        frame = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + RecipeApplyTest.BODY + "}") + "]}";
        start();
    }

    @After public void tearDown() { worker.shutdownNow(); }

    /** A new process: what is not in the file is gone. */
    private void start() {
        worker.shutdownNow();
        worker = Executors.newSingleThreadScheduledExecutor();
        store = new RecipeStore(file);
        manager = new RecipeManager(store, () -> env, () -> auto, worker, () -> now);
    }

    /** A push {@code minutes} later; the number of downloads started so far. */
    private long pushAfter(int minutes) throws Exception {
        now += minutes * 60_000L;
        manager.message(null, "recipes", frame);
        RecipeApplyTest.drain(worker);
        return env.installs();
    }

    @Test public void aCutDownloadIsTriedAgainWithGrowingWaitsAndThenLeft() throws Exception {
        env.installError = new IOException("connection reset");
        assertEquals(1, pushAfter(0));
        int tries = 1;
        for (int wait : new int[]{1, 5, 30, 120, 360}) {
            assertEquals(tries, store.outcome("tv").tries);
            assertEquals(tries, pushAfter(wait - 1)); // too early
            start(); // the wait survives the process
            assertEquals(++tries, pushAfter(1));
        }
        assertEquals(RecipeManager.MAX_TRIES, tries);
        assertEquals(tries, pushAfter(100_000));
        assertTrue(store.outcome("tv").notes, store.outcome("tv").notes.endsWith("connection reset (after 6 tries)"));
        env.installError = null;
        assertTrue(manager.apply("tv")); // a tap always starts it
        RecipeApplyTest.drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
    }

    @Test public void waitingForFreeSpaceIsNotATry() throws Exception {
        env.installError = new dev.kinherd.app.model.PackageInstaller.NoSpaceException("model.tflite: needs 900 MB free, the device has 300 MB");
        assertEquals(1, pushAfter(0));
        for (int i = 2; i < 12; i++) {
            assertEquals(i - 1, pushAfter(119));
            assertEquals(i, pushAfter(1));
        }
        assertEquals(0, store.outcome("tv").tries);
    }

    @Test public void aRefusalIsNotTriedAgain() throws Exception {
        env.installError = new dev.kinherd.app.model.PackageInstaller.InstallException("model.tflite: hub answered HTTP 404 (package not on the hub)");
        assertEquals(1, pushAfter(0));
        assertEquals(0, store.outcome("tv").retryAtMs);
        assertFalse(manager.retries("tv"));
        assertEquals(1, pushAfter(100_000));
    }

    @Test public void outOfMemoryIsTriedAgain() throws Exception {
        env.duringBenchmark = () -> { throw new OutOfMemoryError("injected"); };
        assertEquals(1, pushAfter(0));
        assertFalse(manager.busy());
        assertEquals("not enough memory (trying again in 1 min)", store.outcome("tv").notes);
        assertEquals("not enough memory", env.sent("recipeStatus").getString("notes")); // the hub hears of it too
        env.duringBenchmark = () -> {};
        assertEquals(2, pushAfter(1));
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
    }

    /** An Error takes the worker's task away before anything is recorded, as the end of the process does. */
    @Test public void aRecipeTheAppDoesNotSurviveStopsAfterTheLimit() throws Exception {
        env.duringInstall = () -> { throw new Error("killed"); };
        for (int i = 1; i <= RecipeManager.MAX_TRIES; i++) {
            assertEquals(i, pushAfter(400));
            assertEquals("applying", new RecipeStore(file).outcome("tv").status);
            assertEquals(i, new RecipeStore(file).outcome("tv").tries); // on disk before it started
            start();
            if (i < RecipeManager.MAX_TRIES) assertEquals(i, pushAfter(0)); // not in a tight loop
        }
        assertEquals(RecipeManager.MAX_TRIES, pushAfter(0));
        assertEquals("the app stopped 6 times while applying it", store.outcome("tv").notes);
        assertEquals(RecipeApplier.FAILED, store.outcome("tv").status);
        assertEquals(RecipeManager.MAX_TRIES, pushAfter(100_000));
    }

    @Test public void nothingStartsWhenTheTryCannotBeCounted() throws Exception {
        assertTrue(new File(file.getPath() + ".tmp").mkdir()); // the store cannot be written
        assertEquals(0, pushAfter(0));
        assertEquals("cannot write recipes.json", store.outcome("tv").notes);
    }

    @Test public void aMeteredNetworkHoldsAutomaticDownloadsButNotATap() throws Exception {
        env.noDownload = "the network is metered";
        assertEquals(0, pushAfter(0));
        assertTrue(manager.describe(), manager.describe().contains("waiting: the network is metered"));
        assertEquals(RecipeApplier.METERED, manager.waitingFor("tv"));
        env.noDownload = null;
        manager.welcomed(null); // the link came back, on Wi-Fi
        assertEquals(1, pushAfter(0));
        env.noDownload = "the network is metered";
        assertTrue(manager.apply("tv"));
        RecipeApplyTest.drain(worker);
        assertEquals(2, env.installs());
        assertEquals(null, manager.waitingFor("tv")); // applied: waits for nothing
    }

    /** The network turns metered while another recipe downloads: the one behind it waits, and no try is counted. */
    @Test public void aRecipeBehindAnotherAsksAgainBeforeItStarts() throws Exception {
        String second = RecipeApplyTest.BODY.replace("\"id\":\"tv\"", "\"id\":\"second\"");
        frame = frame.replace("]}", "," + TestKeys.sign("{" + second + "}") + "]}");
        env.duringInstall = () -> env.noDownload = "the network is metered";
        assertEquals(1, pushAfter(0));
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
        assertEquals(null, store.outcome("second"));
        assertTrue(manager.describe(), manager.describe().contains("waiting: the network is metered"));
        env.noDownload = null;
        assertEquals(2, pushAfter(0));
        assertEquals(1, store.outcome("second").tries);
    }

    /** Two recipes: one waits for the network, the other for its next try. */
    @Test public void onlyWhatIsDueWaitsForSomething() throws Exception {
        env.installError = new IOException("connection reset");
        assertEquals(1, pushAfter(0));
        String second = RecipeApplyTest.BODY.replace("\"id\":\"tv\"", "\"id\":\"second\"");
        frame = frame.replace("]}", "," + TestKeys.sign("{" + second + "}") + "]}");
        env.noDownload = RecipeApplier.METERED;
        assertEquals(1, pushAfter(0));
        assertEquals(RecipeApplier.METERED, manager.waitingFor("second"));
        assertEquals(null, manager.waitingFor("tv"));
        assertTrue(manager.retries("tv"));
        now += 60_000;
        assertEquals(RecipeApplier.METERED, manager.waitingFor("tv"));
    }

    /** Offline, the node cannot know what was revoked meanwhile; that holds for a recipe without packages too. */
    @Test public void nothingStartsByItselfWithoutTheHub() throws Exception {
        frame = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{\"schema\":1,\"id\":\"tv\",\"version\":2,\"title\":\"TV\","
                + "\"match\":{\"soc\":\"MT9638\"},\"node\":{\"adapter\":\"android\",\"config\":{\"memoryBudgetMB\":800}}}") + "]}";
        env.noDownload = "the network is metered"; // nothing to download: does not matter
        env.offline = "no connection to the hub";
        pushAfter(0);
        assertTrue(env.calls.toString(), env.calls.isEmpty());
        assertTrue(manager.describe(), manager.describe().contains("waiting: no connection to the hub"));
        env.offline = null;
        pushAfter(0);
        assertEquals(java.util.List.of("config 1", "reload"), env.calls);
    }

    @Test public void servingTurnedOffDuringTheReloadIsTriedAgain() throws Exception {
        env.reloadError = new IOException("serving is turned off");
        assertEquals(1, pushAfter(0));
        env.reloadError = null;
        assertEquals(2, pushAfter(1));
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
    }

    @Test public void aTappedDownloadGoesOnWithoutAutomaticRecipes() throws Exception {
        auto = false;
        env.installError = new IOException("connection reset");
        assertEquals(0, pushAfter(0));
        assertTrue(manager.apply("tv"));
        RecipeApplyTest.drain(worker);
        assertEquals(1, env.installs());
        assertTrue(manager.retries("tv"));
        assertEquals(null, manager.waitingFor("tv")); // not due yet
        start(); // who started it survives the process
        assertEquals(2, pushAfter(1));
        assertEquals(3, pushAfter(5));
    }

    /** A failed and an interrupted try alike; switched on again, both go on. */
    @Test public void switchingAutomaticRecipesOffEndsTheTriesTheyStarted() throws Exception {
        for (boolean killed : new boolean[]{false, true}) {
            assertTrue(!file.exists() || file.delete());
            env.calls.clear();
            auto = true;
            env.installError = new IOException("connection reset");
            env.duringInstall = () -> { if (killed) throw new Error("killed"); };
            start();
            assertEquals(1, pushAfter(0));
            auto = false;
            start();
            assertEquals(1, pushAfter(100_000));
            assertFalse(manager.retries("tv"));
            auto = true;
            assertEquals(2, pushAfter(0));
        }
    }

    @Test public void aClockSetBackDoesNotStretchTheWait() throws Exception {
        env.installError = new IOException("connection reset");
        assertEquals(1, pushAfter(0));
        assertEquals(2, pushAfter(-10_000));
    }

    /** A worker whose waits are 1000 times shorter. */
    private static ScheduledExecutorService fast() {
        return new ScheduledThreadPoolExecutor(1) {
            @Override public ScheduledFuture<?> schedule(Runnable r, long delay, TimeUnit u) { return super.schedule(r, u.toMicros(delay) / 1000, TimeUnit.MICROSECONDS); }
        };
    }

    /** A hub that cannot read its recipes sends none after a welcome: the app asks, also when an earlier welcome had them. */
    @Test(timeout = 20_000) public void aWelcomeWithoutRecipesIsFollowedByAQuestion() throws Exception {
        worker.shutdownNow();
        worker = fast();
        manager = new RecipeManager(store, () -> env, () -> auto, worker, () -> now);
        AtomicInteger asked = new AtomicInteger();
        manager.setFetcher(() -> { asked.incrementAndGet(); return frame; });
        env.installError = new IOException("connection reset");
        manager.welcomed(null);
        assertEquals(1, pushAfter(0));
        Thread.sleep(100); // the question would come after 15 ms
        assertEquals(0, asked.get());
        env.installError = null;
        manager.welcomed(null);
        now += 3600_000;
        while (!RecipeApplier.APPLIED.equals(store.outcome("tv").status)) Thread.sleep(5);
        assertEquals(1, asked.get());
        assertEquals(2, env.installs());
    }

    /** The hub pushes a new version while it still answers the app's question with the old one. */
    @Test public void anAnswerOlderThanAPushIsDropped() throws Exception {
        auto = false;
        String newer = "{\"recipes\":[" + TestKeys.sign("{" + RecipeApplyTest.BODY.replace("\"version\":2", "\"version\":3") + "}") + "]}";
        manager.setFetcher(() -> { manager.message(null, "recipes", newer); return frame; });
        manager.refresh();
        RecipeApplyTest.drain(worker);
        assertEquals(3, manager.entries().get(0).recipe.version);
        assertTrue(manager.apply("tv"));
        RecipeApplyTest.drain(worker);
        assertEquals(3, store.outcome("tv").version);
    }

    /** No push comes: the timer starts the next try. Time runs 1000 times faster here. */
    @Test(timeout = 20_000) public void theTimerStartsTheNextTry() throws Exception {
        worker.shutdownNow();
        long began = System.nanoTime();
        worker = fast();
        manager = new RecipeManager(store, () -> env, () -> true, worker, () -> now + (System.nanoTime() - began) / 1000);
        env.installError = new IOException("connection reset");
        manager.message(null, "recipes", frame);
        while (env.installs() < 3) Thread.sleep(5);
        env.installError = null;
        while (!RecipeApplier.APPLIED.equals(store.outcome("tv").status)) Thread.sleep(5);
    }
}
