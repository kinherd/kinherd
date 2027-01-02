// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;

import androidx.lifecycle.LiveData;
import androidx.lifecycle.MutableLiveData;

import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.OfferedPublisherKeys;
import dev.kinherd.app.pair.PairingPayload;
import dev.kinherd.app.pair.ProvisioningFiles;
import dev.kinherd.app.pair.PublisherRecovery;
import dev.kinherd.app.pair.PublisherTrust;
import dev.kinherd.app.peer.DiscoveredGateways;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.ui.GatewayMonitor;
import dev.kinherd.app.ui.PairingProgress;
import dev.kinherd.app.ui.Problems;
import dev.kinherd.app.ui.Prompt;
import dev.kinherd.app.ui.ScreenCallback;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.io.RandomAccessFile;
import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;
import java.util.Objects;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.Consumer;

/**
 * Everything the UI can ask of the gateway, as one facade over the package-private core ({@link NodePairing},
 * {@link CoreHolder}, gateway.conf). All work runs on a background thread; a screen gets its result through a
 * {@link ScreenCallback}, so one that is gone by then is left alone.
 *
 * <p>Pairing security is unchanged from the original control screen: a pairing from the {@code pair} intent extra or
 * a provisioning file runs only after the user confirms a {@link Prompt.Kind#CONFIRM_PAIR} prompt; a provisioned reset
 * only after {@link Prompt.Kind#CONFIRM_RESET}; hub-offered publisher keys not listed out of band only after
 * {@link Prompt.Kind#TRUST_KEY} (fingerprint shown). Pin and repoint rules stay in {@link NodePairing#pair}.
 */
public final class GatewayActions {
    private GatewayActions() {}

    private static final ExecutorService IO = daemon("ui-actions");
    private static final HubAsk HUB = new HubAsk(daemon("ui-hub"), IO);
    private static final Handler MAIN = new Handler(Looper.getMainLooper());

    private static ExecutorService daemon(String name) {
        return Executors.newSingleThreadExecutor(r -> { Thread t = new Thread(r, name); t.setDaemon(true); return t; });
    }

    // ---- prompts (decisions for the person at the screen) ----

    private static final AtomicLong IDS = new AtomicLong();
    private static final ArrayDeque<Prompt> PROMPTS = new ArrayDeque<>(); // guarded by itself
    private static final MutableLiveData<Prompt> HEAD = new MutableLiveData<>();

    private static final class PairHandle {
        final PairingPayload payload; final NodePairing.Source source;
        PairHandle(PairingPayload p, NodePairing.Source s) { payload = p; source = s; }
    }

    /** The prompt to show now (the head of the queue), or null. */
    public static LiveData<Prompt> prompt() { return HEAD; }

    /** Looks up a queued prompt (a restored dialog asks for its own; null if it is gone, e.g. after process death). */
    public static Prompt promptById(long id) {
        synchronized (PROMPTS) { for (Prompt p : PROMPTS) if (p.id == id) return p; }
        return null;
    }

    private static void enqueue(Prompt p) {
        synchronized (PROMPTS) { PROMPTS.add(p); HEAD.postValue(PROMPTS.peek()); }
    }

    private static Prompt take(long id) {
        synchronized (PROMPTS) {
            Prompt found = null;
            for (Prompt p : PROMPTS) if (p.id == id) found = p;
            if (found != null) PROMPTS.remove(found);
            HEAD.postValue(PROMPTS.peek());
            return found;
        }
    }

    static void confirmPairing(PairingPayload p, NodePairing.Source src) {
        enqueue(new Prompt(IDS.incrementAndGet(), Prompt.Kind.CONFIRM_PAIR, src == NodePairing.Source.FILE ? Prompt.Reason.FILE : Prompt.Reason.INTENT,
                p.hub, p.hubCertSha256, p.publishers, p.deviceFlow(), null, null, new PairHandle(p, src)));
    }

    private static void confirmReset(PairingPayload then) {
        enqueue(new Prompt(IDS.incrementAndGet(), Prompt.Kind.CONFIRM_RESET, Prompt.Reason.FILE, then == null ? null : then.hub, null, null,
                false, null, null, then));
    }

    /** One TRUST_KEY prompt per key, skipping keys that already wait in the queue. */
    private static void confirmKeys(JSONArray keys) {
        for (int i = 0; i < keys.length(); i++) {
            JSONObject k = keys.optJSONObject(i);
            if (k == null) continue;
            String id = k.optString("keyId");
            synchronized (PROMPTS) {
                if (queuedKeyIds().contains(id)) continue;
                enqueue(new Prompt(IDS.incrementAndGet(), Prompt.Kind.TRUST_KEY, null, null, null, null, false, id,
                        PublisherTrust.fingerprint(k.optString("publicKey")), k));
            }
        }
    }

    private static java.util.List<String> queuedKeyIds() {
        java.util.List<String> out = new java.util.ArrayList<>();
        synchronized (PROMPTS) { for (Prompt p : PROMPTS) if (p.kind == Prompt.Kind.TRUST_KEY) out.add(p.keyId); }
        return out;
    }

    /**
     * App / service start and the UI coming to the foreground: every publisher key the paired hub offered that is
     * still pending (not trusted, not ignored, not already queued) is asked about again. Headless devices skip it.
     */
    public static void reofferPublisherKeys(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> { // same thread as answers: a key just trusted is already gone from the store
            try {
                if (NodePairing.headless(app, null)) return;
                OfferedPublisherKeys store = PublisherOffers.store(app);
                store.bindTo(PublisherOffers.pairedHub(app));
                java.util.List<String> trusted = PublisherOffers.trusted(app);
                store.prune(trusted);
                JSONArray keys = new JSONArray();
                for (OfferedPublisherKeys.Entry e : store.toReoffer(trusted, queuedKeyIds())) keys.put(e.key());
                if (keys.length() > 0) {
                    CoreHolder.log(app).line("pairing: " + keys.length() + " publisher key(s) offered by the hub still wait for confirmation");
                    confirmKeys(keys);
                }
                recoverPublisherKeys(app, false, res -> GatewayMonitor.get().refresh());
            } catch (Exception e) {
                CoreHolder.log(app).line("pairing: cannot re-offer publisher keys: " + e.getMessage());
            }
            GatewayMonitor.get().refresh();
        });
    }

    /** Set once the hub answered a recovery request in this process (offline attempts do not count). */
    private static final java.util.concurrent.atomic.AtomicBoolean RECOVERY_TRIED = new java.util.concurrent.atomic.AtomicBoolean();

    /** Whether to ask the hub for its publisher keys ({@link PublisherRecovery#shouldFetch}), as things stand now. */
    private static boolean wantsPublisherKeys(Context app, boolean linked, boolean force) {
        return PublisherRecovery.shouldFetch(NodePairing.isPaired(app), NodePairing.headless(app, null), linked, PublisherOffers.trusted(app).size(),
                PublisherOffers.store(app).entries().size(), RECOVERY_TRIED.get(), force);
    }

    /**
     * Paired before offers were persisted (node-v0.2.3): no trusted publisher and nothing on record, so the offer from
     * pairing is gone. Asks the hub again ({@code GET /v1/publishers}, node key over the pinned hub client) and queues
     * each key as a pending TRUST_KEY prompt; never trusts by itself. Called on {@link #IO}, and {@code done} runs there.
     */
    private static void recoverPublisherKeys(Context app, boolean force, Consumer<PublisherRecovery.Result> done) {
        GatewayCore c = CoreHolder.current();
        boolean linked = c != null && c.config.hubLink != null;
        if (linked && c.hubLink != null && c.hubLink.status().pending) { // asked again by linkApproved()
            CoreHolder.log(app).line("pairing: no trusted publisher; asking the hub for its keys once it approves this device");
            done.accept(PublisherRecovery.Result.PENDING_APPROVAL);
            return;
        }
        if (!wantsPublisherKeys(app, linked, force)) { done.accept(PublisherRecovery.Result.SKIPPED); return; }
        String hub = PublisherOffers.pairedHub(app);
        HUB.ask(() -> HubHttp.of(c).get(PublisherRecovery.PATH), (answer, failed) -> {
            PublisherRecovery.Result res;
            try { // reset, paired with another hub or keys on record since the request went out: its answer no longer counts
                res = Objects.equals(hub, PublisherOffers.pairedHub(app)) && wantsPublisherKeys(app, true, force)
                        ? publisherKeys(app, hub, answer, failed) : PublisherRecovery.Result.SKIPPED;
            } catch (Exception e) {
                CoreHolder.log(app).line("pairing: cannot take the hub's publisher keys: " + e.getMessage());
                res = PublisherRecovery.Result.REFUSED;
            }
            done.accept(res);
        });
    }

    /** The hub's answer: records the offered keys and queues their prompts. Runs on {@link #IO}. */
    private static PublisherRecovery.Result publisherKeys(Context app, String hub, HubHttp.Answer r, Exception failed) throws Exception {
        if (failed instanceof java.io.IOException) {
            CoreHolder.log(app).line("pairing: no trusted publisher; cannot ask the hub for its keys now: " + failed.getMessage());
            return PublisherRecovery.Result.OFFLINE; // tried again at the next start
        }
        if (failed != null) throw failed;
        if (PublisherRecovery.pendingApproval(r.code, r.body)) { // not counted: asked again by linkApproved()
            CoreHolder.log(app).line("pairing: no trusted publisher; the hub has not approved this device yet, asking again once it does");
            return PublisherRecovery.Result.PENDING_APPROVAL;
        }
        RECOVERY_TRIED.set(true);
        JSONArray keys;
        try {
            if (r.code != 200) throw new IllegalArgumentException("HTTP " + r.code);
            keys = PublisherRecovery.parse(r.body);
        } catch (IllegalArgumentException e) {
            CoreHolder.log(app).line("pairing: no trusted publisher; the hub refused " + PublisherRecovery.PATH + ": " + e.getMessage());
            return PublisherRecovery.Result.REFUSED;
        }
        if (keys.length() == 0) {
            CoreHolder.log(app).line("pairing: no trusted publisher, and the hub offers none");
            return PublisherRecovery.Result.NONE_OFFERED;
        }
        OfferedPublisherKeys store = PublisherOffers.store(app);
        store.offered(hub, keys, new JSONArray(), System.currentTimeMillis());
        JSONArray ask = new JSONArray();
        for (OfferedPublisherKeys.Entry e : store.toReoffer(PublisherOffers.trusted(app), queuedKeyIds())) ask.put(e.key());
        CoreHolder.log(app).line("pairing: no trusted publisher; the hub offers " + keys.length() + " key(s), asking for confirmation");
        confirmKeys(ask);
        return PublisherRecovery.Result.OFFERED;
    }

    /** A pairing reset: the next hub is asked for its publisher keys again, even in this process. */
    static void pairingReset() { RECOVERY_TRIED.set(false); }

    /**
     * The hub link reports this device approved (a welcome without "pending", or the approval frame): offers and the
     * publisher-key question that had to wait for the approval are taken up now.
     */
    static void linkApproved(Context ctx) {
        reofferPublisherKeys(ctx);
    }

    /**
     * Settings, with nothing trusted and no offer on record: asks the hub for its publisher keys now (even if it was
     * asked since this start) and opens the fingerprint prompt for each. {@code done} gets the outcome.
     */
    public static void askHubForPublisherKeys(Context ctx, ScreenCallback<PublisherRecovery.Result> done) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> {
            Consumer<PublisherRecovery.Result> then = res -> { done.accept(res); GatewayMonitor.get().refresh(); };
            try { recoverPublisherKeys(app, true, then); }
            catch (Exception e) { then.accept(PublisherRecovery.Result.REFUSED); }
        });
    }

    /**
     * "Publisher keys offered by the hub" (Settings) or the dashboard's reminder: opens the fingerprint prompt again for
     * each offered key ({@code includeIgnored}: also those answered with Ignore). Never trusts by itself.
     */
    public static void reviewPublisherKeys(Context ctx, boolean includeIgnored) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> {
            OfferedPublisherKeys store = PublisherOffers.store(app);
            store.prune(PublisherOffers.trusted(app));
            JSONArray keys = new JSONArray();
            for (OfferedPublisherKeys.Entry e : store.entries())
                if (includeIgnored || e.state == OfferedPublisherKeys.State.PENDING) keys.put(e.key());
            confirmKeys(keys);
            GatewayMonitor.get().refresh();
        });
    }

    /**
     * The person answered a prompt. {@code accepted}: the positive button; {@code false}: the negative one;
     * {@code null}: dismissed (back / outside), which, as before, records nothing.
     */
    public static void answer(Context ctx, long id, Boolean accepted) {
        Context app = ctx.getApplicationContext();
        Prompt p = take(id);
        if (p == null || accepted == null || preview) return;
        switch (p.kind) {
            case CONFIRM_PAIR: {
                PairHandle h = (PairHandle) p.handle;
                if (accepted) pair(app, h.payload, h.source);
                else IO.execute(() -> NodePairing.failed(app, "pairing with " + HubPin.origin(h.payload.hub) + " declined on screen"));
                break;
            }
            case CONFIRM_RESET: {
                PairingPayload then = (PairingPayload) p.handle;
                if (accepted) IO.execute(() -> {
                    HubUnpair old = NodePairing.reset(app, "pairing-reset file, confirmed on screen");
                    if (then != null) confirmPairing(then, NodePairing.Source.FILE);
                    else CoreHolder.reload(app);
                    unpair(app, old);
                });
                else IO.execute(() -> NodePairing.failed(app, "pairing-reset file declined on screen"));
                break;
            }
            case TRUST_KEY: {
                JSONObject k = (JSONObject) p.handle;
                String keyId = k.optString("keyId");
                if (accepted) IO.execute(() -> {
                    String why;
                    try { why = NodePairing.trustConfirmed(app, new JSONArray().put(k)) ? null : "gateway.conf does not list it after the write"; }
                    catch (Exception e) { why = e.getMessage() == null ? e.toString() : e.getMessage(); }
                    if (why == null) {
                        PublisherOffers.store(app).answered(keyId, true); // only once gateway.conf trusts it
                        NodePairing.say(app, "publisher key " + keyId + " trusted on screen");
                        notice(app.getString(R.string.trust_done, keyId));
                        CoreHolder.recipes(app).trustChanged(); // recipes refused for this key are checked again
                    } else {
                        NodePairing.say(app, "could not trust publisher key " + keyId + ": " + why); // stays pending: asked again
                        notice(app.getString(R.string.trust_failed, keyId, why));
                    }
                    GatewayMonitor.get().refresh();
                });
                else IO.execute(() -> {
                    PublisherOffers.store(app).answered(keyId, false);
                    CoreHolder.log(app).line("pairing: publisher key " + keyId + " ignored on screen (review it in Settings)");
                    GatewayMonitor.get().refresh();
                });
                break;
            }
        }
    }

    // ---- one-line results for the person (a Snackbar on whatever screen is open) ----

    /** A short result message; {@code id} increases, so a screen shows each one once. */
    public static final class Notice {
        public final long id;
        public final String text;
        Notice(long id, String text) { this.id = id; this.text = text; }
    }

    private static final AtomicLong NOTICE_IDS = new AtomicLong();
    private static final MutableLiveData<Notice> NOTICE = new MutableLiveData<>();

    /** The latest result message (Trust, …), or null. */
    public static LiveData<Notice> notices() { return NOTICE; }

    static void notice(String text) { NOTICE.postValue(new Notice(NOTICE_IDS.incrementAndGet(), text)); }

    // ---- debug UI preview: fake prompts, and every action a no-op ----

    private static volatile boolean preview;

    /** Debug UI preview (BuildConfig.UI_PREVIEW): actions do nothing, so tapping around a fake screen is harmless. */
    static void previewMode(boolean on) { preview = on; }

    static void clearPrompts() { synchronized (PROMPTS) { PROMPTS.clear(); HEAD.postValue(null); } }

    static void previewConfirm(String payloadJson) { confirmPairing(PairingPayload.parse(payloadJson), NodePairing.Source.INTENT); }

    static void previewTrust(String keyId, String publicKey) {
        try { confirmKeys(new JSONArray().put(new JSONObject().put("keyId", keyId).put("publicKey", publicKey))); }
        catch (org.json.JSONException e) { throw new IllegalStateException(e); }
    }

    // ---- pairing ----

    private static volatile Thread pairing;
    private static volatile boolean cancelled;

    /**
     * Manual entry: hub URL plus the code shown by the hub (or a whole JSON payload pasted into the code field). An
     * empty code starts the device authorization flow. Throws on input the payload parser refuses.
     */
    public static void pairWithCode(Context ctx, String hub, String codeOrJson) {
        if (codeOrJson == null || !codeOrJson.trim().startsWith("{")) PairingPayload.requireTypedHub(hub);
        pair(ctx.getApplicationContext(), PairingPayload.fromInput(hub, codeOrJson), NodePairing.Source.IN_APP);
    }

    /** A scanned QR code. Throws on a payload the parser refuses. */
    public static void pairWithQr(Context ctx, String contents) {
        pair(ctx.getApplicationContext(), PairingPayload.parse(contents), NodePairing.Source.IN_APP);
    }

    /**
     * A hub picked from mDNS discovery after the user compared its full fingerprint: pairs at its LAN listener, pinned
     * to that certificate; an empty code uses the device flow.
     */
    public static void pairWithDiscovered(Context ctx, dev.kinherd.app.pair.DiscoveredHub h, String code) {
        pair(ctx.getApplicationContext(), PairingPayload.discovered(h, code), NodePairing.Source.IN_APP);
    }

    /** Browses the LAN for hubs ({@code done} gets them). */
    public static void findHubs(Context ctx, long timeoutMs, ScreenCallback<java.util.List<dev.kinherd.app.pair.DiscoveredHub>> done) {
        new NsdHubDiscovery(ctx, CoreHolder.log(ctx)).browse(timeoutMs, done);
    }

    /** "Show me a code": device authorization against {@code hub}. */
    public static void pairWithDeviceCode(Context ctx, String hub) {
        PairingPayload.requireTypedHub(hub);
        pair(ctx.getApplicationContext(), PairingPayload.deviceFlow(hub), NodePairing.Source.IN_APP);
    }

    /** The {@code pair} intent extra: never pairs by itself, only queues a confirmation. */
    public static void pairingIntent(Context ctx, String json) {
        PairingPayload p;
        try { p = PairingPayload.parse(json); }
        catch (IllegalArgumentException e) {
            NodePairing.status = "Pairing refused: " + e.getMessage();
            PairingProgress.publish(PairingProgress.IDLE.failed(NodePairing.status));
            return;
        }
        confirmPairing(p, NodePairing.Source.INTENT);
    }

    private static void pair(Context app, PairingPayload p, NodePairing.Source src) {
        if (preview) return;
        if (pairing != null && pairing.isAlive()) return; // one at a time
        NodePairing.status = "Pairing with " + p.hub + "…";
        cancelled = false;
        PairingProgress.publish(PairingProgress.contacting(p.hub, p.deviceFlow()));
        Thread t = new Thread(() -> {
            try {
                NodePairing.Outcome o = NodePairing.pair(app, p, src);
                if (o.unconfirmedPublishers.length() > 0) confirmKeys(o.unconfirmedPublishers);
            } catch (Exception e) {
                if (cancelled) {
                    NodePairing.failed(app, "pairing cancelled on screen");
                    PairingProgress.publish(PairingProgress.IDLE);
                } else {
                    NodePairing.failed(app, "Pairing failed: " + e.getMessage());
                    // asked for from outside the app: no pairing screen is open to say that there is a hub already
                    if (src != NodePairing.Source.IN_APP && e instanceof HubPin.RepointException) notice(app.getString(R.string.pairing_refused, e.getMessage()));
                }
            } finally {
                pairing = null;
                GatewayMonitor.get().refresh();
            }
        }, "pairing");
        pairing = t;
        t.start();
    }

    /** Stops a pairing in flight (device flow polling, or a code being redeemed). */
    public static void cancelPairing() {
        if (preview) return;
        Thread t = pairing;
        cancelled = true;
        if (t != null) t.interrupt();
        else PairingProgress.publish(PairingProgress.IDLE);
    }

    /** Leaves a finished / failed pairing screen. */
    public static void dismissPairing() {
        if (preview) return;
        if (!PairingProgress.current().inFlight()) PairingProgress.publish(PairingProgress.IDLE);
    }

    private static volatile boolean fileAsked;

    /**
     * Provisioning files pushed over adb (pairing-request.json, pairing-reset). On a device with a screen both are
     * confirmed first; headless devices take them in {@link NodePairing#provisionHeadless}. Each file is consumed
     * once, whatever the outcome.
     */
    public static void checkProvisioningFiles(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (fileAsked) return;
        File dir = app.getExternalFilesDir(null);
        boolean req = ProvisioningFiles.hasRequest(dir), reset = ProvisioningFiles.hasReset(dir);
        if (!req && !reset) return;
        fileAsked = true;
        IO.execute(() -> {
            try {
                if (!ProvisioningFiles.supported(Build.VERSION.SDK_INT) || NodePairing.headless(app, null)) {
                    NodePairing.provisionHeadless(app); // refuses below API 30; pairs directly when headless
                    return;
                }
                PairingPayload p = null;
                if (req) {
                    try { p = ProvisioningFiles.takeRequest(dir); }
                    catch (Exception e) { NodePairing.failed(app, "pairing-request.json refused: " + e.getMessage()); }
                }
                boolean askReset = reset && ProvisioningFiles.takeReset(dir);
                if (askReset) confirmReset(p);
                else if (p != null) confirmPairing(p, NodePairing.Source.FILE);
            } finally {
                fileAsked = false;
            }
        });
    }

    /** "Reset pairing" in the app (after the destructive confirmation); {@code forgetKeys}: also the trusted publisher keys. */
    public static void resetPairing(Context ctx, Runnable done) { resetPairing(ctx, false, done); }

    public static void resetPairing(Context ctx, boolean forgetKeys, Runnable done) {
        Context app = ctx.getApplicationContext();
        if (preview) { post(done); return; }
        IO.execute(() -> {
            HubUnpair old = NodePairing.reset(app, "in the app", forgetKeys);
            CoreHolder.reload(app);
            post(done);
            unpair(app, old);
        });
    }

    /** Has the hub remove the key of a pairing that was reset here; the person hears of it only when something is left to do. */
    private static void unpair(Context app, HubUnpair old) {
        HUB.ask(() -> NodePairing.unpair(app, old), (left, failed) -> { if (left != null) notice(left); });
    }

    // ---- serving and settings ----

    /** Resume / pause serving: the service runs (and restarts after reboot) only while enabled. */
    /** The owner protections in force (saved, else this device's defaults). */
    public static dev.kinherd.app.lifecycle.OwnerProtections.Rules protections(Context ctx) {
        return ProtectionMonitor.rules(ctx.getApplicationContext());
    }

    /** Saves new owner protections and applies them at once (the hub hears about it in a heartbeat). */
    public static void setProtections(Context ctx, dev.kinherd.app.lifecycle.OwnerProtections.Rules r) {
        if (preview) return;
        ProtectionMonitor.save(ctx.getApplicationContext(), r);
        dev.kinherd.app.ui.GatewayMonitor.get().refresh();
    }

    /** Back to the defaults for this device type. */
    public static void resetProtections(Context ctx) { setProtections(ctx, ProtectionMonitor.defaults(ctx.getApplicationContext())); }

    public static void setServing(Context ctx, boolean on) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        GatewayPrefs.setEnabled(app, on);
        Intent svc = new Intent(app, GatewayService.class);
        if (on) app.startForegroundService(svc);
        else app.stopService(svc);
        GatewayMonitor.get().refresh();
    }

    /**
     * Opening the app starts the gateway service when serving is on but the service is not running: after an in-app
     * update or a reboot on firmware that skips the app's start-up broadcasts (TCL "appboot", without Safety Guard
     * Auto Launch), the service would otherwise stay stopped while the home screen says "Starting".
     */
    static void resumeServing(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (preview || GatewayService.running || !GatewayPrefs.enabled(app)) return;
        CoreHolder.log(app).line("service: not running while serving is on; started from the app");
        app.startForegroundService(new Intent(app, GatewayService.class));
    }

    /** {@code --ez start true}: enable and start, as before. */
    static void startFromIntent(Context ctx) { setServing(ctx, true); }

    /**
     * Sets one gateway.conf key (keepAwake, direct, directPort), validated like any config edit, then reloads the core.
     * {@code done} receives null on success, else the reason.
     */
    public static void setConfig(Context ctx, String key, Object value, ScreenCallback<String> done) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> {
            String err = null;
            try {
                String vault = CoreHolder.vault(app).get();
                dev.kinherd.app.config.ConfFile.edit(NodePairing.confFile(app), cur -> ConfigEdits.set(cur, key, value, vault, Build.MODEL).text);
                CoreHolder.log(app).line("settings: " + key + " = " + value + " (in the app)");
                CoreHolder.reload(app);
            } catch (Exception e) {
                err = Problems.reason(e);
            }
            done.accept(err);
            GatewayMonitor.get().refresh();
        });
    }

    /** The owner turned automatic recipes on (after the confirmation) or off. {@code done}: null on success, else why. */
    public static void setAutoApply(Context ctx, boolean on, ScreenCallback<String> done) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> {
            String err = null;
            try { NodePairing.setAutoApply(app, on); NodePairing.say(app, "automatic recipes " + (on ? "on" : "off") + " (in the app)"); }
            catch (Exception e) { err = Problems.reason(e); NodePairing.say(app, "could not turn automatic recipes " + (on ? "on" : "off") + ": " + err); }
            done.accept(err);
            GatewayMonitor.get().refresh();
        });
    }

    public static void applyRecipe(Context ctx, String recipeId) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> { apply(app, recipeId); GatewayMonitor.get().refresh(); });
    }

    private static boolean apply(Context app, String recipeId) {
        if (!CoreHolder.recipes(app).apply(recipeId)) return false;
        GatewayPrefs.setOfferModel(app, false); // a chosen recipe answers the question of ModelOffer
        return true;
    }

    /** "Get it" of a {@link dev.kinherd.app.ui.ModelOffer}: Apply, unless the network became metered since it was shown. */
    public static void getOfferedModel(Context ctx, String recipeId) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> {
            if (AndroidRecipeEnv.metered(app) && !dev.kinherd.app.lifecycle.ProtectionGate.NODE.rules().allowMetered) notice(app.getString(R.string.offer_needs_unmetered));
            else if (apply(app, recipeId)) notice(app.getString(R.string.offer_started));
            GatewayMonitor.get().refresh();
        });
    }

    /** "Not now": the question does not come back, Recipes keeps the recipe. */
    public static void declineOfferedModel(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        GatewayPrefs.setOfferModel(app, false);
        GatewayMonitor.get().refresh();
    }

    public static void refreshRecipes(Context ctx) {
        Context app = ctx.getApplicationContext();
        if (preview) return;
        IO.execute(() -> CoreHolder.recipes(app).refresh());
    }

    /** True while a pairing vault pin exists (cheap; for deciding what Settings offers). */
    public static boolean paired(Context ctx) { return NodePairing.isPaired(ctx); }

    // ---- diagnostics ----

    /** Plain-text report for "Share diagnostics": versions, status, notes, recipes, the end of gateway.log. No secrets. */
    public static void diagnostics(Context ctx, ScreenCallback<String> done) {
        Context app = ctx.getApplicationContext();
        IO.execute(() -> {
            StringBuilder b = new StringBuilder();
            b.append(app.getString(R.string.brand_name)).append(' ').append(CoreHolder.appVersion(app)).append('\n');
            b.append(Build.MANUFACTURER).append(' ').append(Build.MODEL).append(", Android ").append(Build.VERSION.RELEASE)
                    .append(" (API ").append(Build.VERSION.SDK_INT).append(")\n");
            b.append("Status: ").append(GatewayService.status).append('\n');
            if (NodePairing.status != null) b.append("Pairing: ").append(NodePairing.status).append('\n');
            GatewayCore c = CoreHolder.current();
            b.append(describe(c));
            if (c != null && c.hubLink != null) b.append("\nRecipes from the hub\n").append(CoreHolder.recipes(app).describe());
            b.append("\n--- gateway.log (last lines) ---\n").append(tail(new File(app.getExternalFilesDir(null), "gateway.log"), 48 * 1024));
            done.accept(b.toString());
        });
    }

    private static String tail(File f, int bytes) {
        if (!f.isFile()) return "(empty)\n";
        try (RandomAccessFile r = new RandomAccessFile(f, "r")) {
            long len = r.length(), from = Math.max(0, len - bytes);
            byte[] buf = new byte[(int) (len - from)];
            r.seek(from);
            r.readFully(buf);
            String s = new String(buf, StandardCharsets.UTF_8);
            int nl = from > 0 ? s.indexOf('\n') : -1;
            return nl >= 0 ? s.substring(nl + 1) : s;
        } catch (Exception e) {
            return "(cannot read: " + e.getMessage() + ")\n";
        }
    }

    /** The former status-screen text (kept for diagnostics). */
    static String describe(GatewayCore c) {
        if (c == null) return "Gateway not running\n";
        String role = c.config.role == dev.kinherd.app.config.GatewayConfig.Role.HUB ? "Hub (clients connect here)"
                : c.hubLink != null ? c.hubLink.describe() + (c.config.listen ? "" : "\nInbound port: none (\"listen\": false)")
                        + (c.direct != null ? "\n" + c.direct.describe() : "")
                : c.registrar != null ? c.registrar.status() : "Model node (called by its hub with a \"hub\": true token)";
        StringBuilder sb = new StringBuilder("\n" + role + "\nName: " + c.config.name + "\nMemory budget: " + c.scheduler.usedMB() + " / "
                + c.scheduler.budgetMB() + " MB\n\nModels\n");
        for (ModelStatus s : c.scheduler.snapshot()) {
            sb.append("• ").append(s.manifest.id).append(" v").append(s.manifest.version).append("  ").append(s.state.wire());
            if (s.backend != null) sb.append(" on ").append(s.backend);
            sb.append("\n    ").append(c.metrics.requestsFor(s.manifest.id)).append(" requests, ").append(s.runs).append(" runs, ")
                    .append(s.failures).append(" failed, queue ").append(s.queueDepth).append('\n');
            if (s.error != null) sb.append("    error: ").append(s.error).append('\n');
        }
        for (PeerDirectory.State p : c.peers.snapshot())
            sb.append("node ").append(p.peer.name).append("  ").append(p.peer.url).append(c.peers.reachable(p.peer) ? "  up" : "  down").append('\n');
        for (DiscoveredGateways.Gateway g : c.discovered.list())
            sb.append("discovered ").append(g.kind).append(' ').append(g.name).append("  https://").append(g.host).append(':').append(g.port).append('\n');
        if (!c.notes.isEmpty()) {
            sb.append("\nNotes\n");
            for (String n : c.notes) sb.append("• ").append(n).append('\n');
        }
        return sb.toString();
    }

    private static void post(Runnable r) { if (r != null) MAIN.post(r); }
}
