// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.graphics.Bitmap;
import android.os.Build;

import dev.kinherd.app.api.BitmapImageDecoder;
import dev.kinherd.app.api.BitmapJpegEncoder;
import dev.kinherd.app.recipe.RecipeManager;
import dev.kinherd.app.recipe.RecipeStore;
import dev.kinherd.app.runtime.LiteRtRunnerFactory;

import java.io.File;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;

/**
 * The one {@link GatewayCore} of the process, shared by {@link GatewayService} (HTTPS on the LAN) and
 * {@link LocalGatewayService} (same-device Binder IPC), so each model is loaded at most once. Reference counted:
 * the first {@link #acquire} starts the core on a background thread, the last {@link #release} shuts it down.
 * The core never depends on Wi-Fi; only the HTTPS server does.
 *
 * <p>Also holds what outlives a core: the pairing vault, the {@link RecipeManager} and its store. After pairing or
 * a recipe, {@link #reload} replaces the core so new config, packages and tweaks take effect.
 */
final class CoreHolder {
    private static final Object LOCK = new Object();
    private static GatewayCore core;   // guarded by LOCK
    private static String error;       // last start-up failure, guarded by LOCK
    private static int users, generation, initGeneration = -1;
    private static boolean stale;      // guarded by LOCK: the next acquire replaces the running core
    private static Thread shuttingDown; // guarded by LOCK: a core still unloading; the next init waits for it
    private static final ScheduledExecutorService starts = thread("gateway-init"); // one start at a time
    private static GatewayLog log;
    private static RecipeManager recipes;
    private static KeystoreTokenVault vault;
    // the last core's: what the lists thread and the recipe worker go by while the core is being replaced
    private static volatile dev.kinherd.app.model.Revocations revocations;
    private static volatile boolean autoApplyRecipes;

    private CoreHolder() {}

    /** Registers a user and starts the core if needed (non-blocking). */
    static void acquire(Context ctx) {
        Context app = ctx.getApplicationContext();
        synchronized (LOCK) {
            users++;
            log(app);
            startIfNeeded(app);
        }
    }

    /** Starts a core when there is none or the running one is stale; under LOCK. */
    private static void startIfNeeded(Context app) {
        synchronized (LOCK) {
            if (stale && core != null) { // reload requested: swap the running core for a new one
                GatewayCore old = core;
                core = null;
                generation++;
                shutdownAsync(old);
            } else if (stale && initGeneration == generation) {
                generation++; // a start that may have read the old files is under way: discard it, start again
            }
            stale = false;
            if (core != null) return;
            if (error != null) { error = null; generation++; } // retry a failed start
            if (initGeneration == generation) return;          // already starting
            initGeneration = generation;
            int gen = generation;
            starts.execute(() -> init(app, gen));
        }
    }

    /** On {@link #starts}: a start that came too late has handed its core to {@link #shuttingDown} before the next begins. */
    private static void init(Context app, int gen) {
        Thread prev;
        synchronized (LOCK) { prev = shuttingDown; }
        if (prev != null) try { prev.join(60_000); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
        synchronized (LOCK) { if (gen != generation) return; } // replaced or released while it waited
        GatewayCore c = null;
        String err = null;
        try {
            RecipeManager rm = recipes(app);
            dev.kinherd.app.probe.DeviceProbe.prepare(app, appVersion(app)); // cached bench + fresh facts, for hello
            NsdHubDiscovery nsd = new NsdHubDiscovery(app, log);
            GatewayCore.lanDiscovery = nsd.forLink(3_000);
            nsd.browse(3_000, hubs -> {}); // once per start, logged only: shows in logcat (aigw-mdns) whether the LAN has a hub
            c = GatewayCore.create(app.getFilesDir(), app.getExternalFilesDir(null), app.getExternalFilesDir("models"), installedModels(app), Build.MODEL, appVersion(app),
                    new LiteRtRunnerFactory(app, 4), new BitmapImageDecoder(), new BitmapJpegEncoder(),
                    Bitmap::recycle, log, () -> NodeDevice.json(app), vault(app).get(), vault(app).pin(), rm.store().tweaks(), rm);
            for (dev.kinherd.app.model.KeyQuarantine.Entry q : c.quarantinedNow) rm.store().putTweaks(q.id, null); // a quarantined model's recipe tweaks go too
            c.start();
            startProbe(app);
        } catch (Throwable t) {
            err = t.getMessage() == null ? t.toString() : t.getMessage();
            log.line("init failed: " + t);
        }
        synchronized (LOCK) {
            if (gen != generation) { // every user left (or a reload began) while hashing / scanning
                if (c != null) shutdownAsync(c);
                LOCK.notifyAll();
                return;
            }
            core = c;
            error = err;
            if (c != null) { revocations = c.revocations; autoApplyRecipes = c.config.autoApplyRecipes; }
            LOCK.notifyAll();
        }
    }

    /** Benchmarks for the device probe when due (low priority, background); a new probe is sent with a fresh hello, when no job runs. */
    private static void startProbe(Context app) {
        Thread t = new Thread(() -> {
            try {
                Thread.sleep(15_000); // let models load first
                if (!dev.kinherd.app.probe.DeviceProbe.benchIfDue(app, appVersion(app), log::line)) return;
                GatewayCore c = await(60_000); // not always the core that started this: a pairing or a recipe replaces it
                if (c != null && c.hubLink != null) c.hubLink.rehelloWhenIdle();
            } catch (InterruptedException ignored) {}
        }, "device-probe");
        t.setDaemon(true);
        t.start();
    }

    /** Unregisters a user; the last one shuts the core down (on a background thread). */
    static void release() {
        GatewayCore c;
        synchronized (LOCK) {
            if (users == 0) return;
            if (--users > 0) return;
            c = core;
            core = null;
            error = null;
            stale = false;
            generation++;
            LOCK.notifyAll();
            if (c != null) shutdownAsync(c);
        }
    }

    /**
     * Replaces the running core (after pairing or applying a recipe). A running gateway service stays up and lets go of
     * the old core first; a core kept alive by same-device apps is swapped directly. Without either the service is
     * started, when the owner left it on. False when nothing starts. Non-blocking; see {@link #awaitReplaced}.
     */
    static boolean reload(Context ctx) {
        Context app = ctx.getApplicationContext();
        synchronized (LOCK) {
            stale = true;
            if (users > 0 && core == null && error == null) { startIfNeeded(app); return true; } // still starting: again, with the new files
        }
        if (GatewayService.reload() || swapStale(app)) return true;
        if (!GatewayPrefs.enabled(app)) return false;
        app.startForegroundService(new android.content.Intent(app, GatewayService.class));
        return true;
    }

    /** Replaces a core that {@link #reload} marked, if anyone uses it; false when nobody does. */
    static boolean swapStale(Context ctx) {
        synchronized (LOCK) {
            if (users == 0) return false;
            if (stale) startIfNeeded(ctx.getApplicationContext());
            return true;
        }
    }

    /** Waits until a core other than {@code old} is up; throws with the start-up error, when serving was turned off, or on timeout. */
    static GatewayCore awaitReplaced(GatewayCore old, long ms) throws Exception {
        long deadline = System.currentTimeMillis() + ms, off = System.currentTimeMillis() + Math.min(ms, 10_000); // a service being started has no user yet
        synchronized (LOCK) {
            while (true) {
                if (core != null && core != old && !stale) return core;
                if (core == null && error != null && initGeneration == generation && !stale) throw new Exception("gateway did not restart: " + error);
                if (users == 0 && System.currentTimeMillis() > off) throw new java.io.IOException("serving is turned off");
                long left = deadline - System.currentTimeMillis();
                if (left <= 0) throw new Exception("gateway did not restart within " + ms / 1000 + " s");
                LOCK.wait(Math.min(left, 1000));
            }
        }
    }

    /** Waits up to {@code ms} for the core to finish starting. Null if it failed, is stopped or is still starting. */
    static GatewayCore await(long ms) throws InterruptedException {
        long deadline = System.currentTimeMillis() + ms;
        synchronized (LOCK) {
            while (core == null && error == null && users > 0 && initGeneration == generation) {
                long left = deadline - System.currentTimeMillis();
                if (left <= 0) break;
                LOCK.wait(left);
            }
            return core;
        }
    }

    static GatewayCore current() { synchronized (LOCK) { return core; } }

    /** Start-up failure message, or null. */
    static String error() { synchronized (LOCK) { return error; } }

    /** The process-wide event log (gateway.log). */
    static GatewayLog log(Context ctx) {
        synchronized (LOCK) {
            if (log == null) log = new GatewayLog(ctx.getApplicationContext().getExternalFilesDir(null));
            return log;
        }
    }

    static KeystoreTokenVault vault(Context ctx) {
        synchronized (LOCK) {
            if (vault == null) vault = new KeystoreTokenVault(ctx);
            return vault;
        }
    }

    /** Packages installed from the hub: app-internal storage, which the NNAPI vendor driver can read (FUSE it cannot). */
    static File installedModels(Context ctx) { return new File(ctx.getApplicationContext().getFilesDir(), "models"); }

    /** The process-wide recipe manager (survives core reloads). */
    static RecipeManager recipes(Context ctx) {
        Context app = ctx.getApplicationContext();
        synchronized (LOCK) {
            if (recipes == null) {
                ScheduledExecutorService lists = thread("lists"), worker = thread("recipes");
                RecipeStore store = new RecipeStore(new File(app.getFilesDir(), "recipes.json"));
                AndroidRecipeEnv[] env = new AndroidRecipeEnv[1];
                recipes = new RecipeManager(store, () -> env[0], () -> autoApplyRecipes, lists, worker, System::currentTimeMillis);
                env[0] = new AndroidRecipeEnv(app, recipes);
                recipes.setFetcher(env[0]::fetchRecipes);
                recipes.setTrustHandler(text -> AndroidTrust.apply(app, text));
                recipes.setRevocationHandler(new AndroidRevocations(app, lists)); // docs/REVOCATION.md
                GatewayCore.revocationsReload = () -> { // HTTP registration mode: a newer list changed what is revoked
                    GatewayCore c = current();
                    if (c != null && c.revocations != null) recipes(app).store().dropRevoked(c.revocations.list(), System.currentTimeMillis());
                    reload(app);
                };
                recipes.setRevokedCheck(r -> {
                    dev.kinherd.app.model.Revocations rs = revocations;
                    dev.kinherd.app.trust.RevocationList l = rs == null ? null : rs.list();
                    return l != null && l.recipeRevoked(r.id, r.version) ? dev.kinherd.app.recipe.RecipeStore.REVOKED_BY_LIST + l.serial : null;
                });
            }
            return recipes;
        }
    }

    private static ScheduledExecutorService thread(String name) {
        return Executors.newSingleThreadScheduledExecutor(r -> { Thread t = new Thread(r, name); t.setDaemon(true); return t; });
    }

    private static void shutdownAsync(GatewayCore c) {
        Thread t = new Thread(c::shutdown, "gateway-shutdown");
        synchronized (LOCK) { shuttingDown = t; }
        t.start();
    }

    static String appVersion(Context c) {
        try { return c.getPackageManager().getPackageInfo(c.getPackageName(), 0).versionName; }
        catch (Exception e) { return "?"; }
    }
}
