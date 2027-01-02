// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.Notification;
import android.app.NotificationManager;
import android.content.Context;
import android.hardware.display.DisplayManager;
import android.os.Build;
import android.util.Log;

import dev.kinherd.app.config.ConfFile;
import dev.kinherd.app.config.ConfigException;
import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.pair.DeviceFlow;
import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.PairingClient;
import dev.kinherd.app.pair.PairingPayload;
import dev.kinherd.app.pair.ProvisioningFiles;
import dev.kinherd.app.pair.PublisherTrust;
import dev.kinherd.app.pair.TokenVault;
import dev.kinherd.app.ui.PairingProgress;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.concurrent.TimeUnit;

import okhttp3.OkHttpClient;

/**
 * Pairs this node with a hub. Who may start a pairing, and what it may decide:
 * <ul>
 *   <li>{@link Source#IN_APP}: QR scan or code entry on the device's own screen.</li>
 *   <li>{@link Source#INTENT}: the exported {@code pair} intent extra. Any app can send it, so it only ever opens a
 *       confirmation dialog, and automatic recipes stay off until enabled in the app.</li>
 *   <li>{@link Source#FILE}: {@code pairing-request.json} pushed over adb into the external files dir (other apps
 *       cannot write there). Confirmed on screen when the device has one; on a headless device the file itself is
 *       the authorization (API 30+ only). May carry {@code trustedPublishers} (each still needs its keyId in the
 *       payload's {@code publishers}) and {@code autoApplyRecipes} (honoured only when those keys verified).</li>
 * </ul>
 * Without a code the hub's device authorization flow is used (user code shown in the notification, the log,
 * logcat tag {@value #TAG} and {@code pairing-status.json}). Publisher keys the hub offers are trusted only when the
 * payload lists their keyId out of band; others wait for an on-screen fingerprint confirmation. Once paired the
 * node is pinned to that hub ({@link HubPin}), and no source pairs it again, until reset locally. Blocking; call off
 * the main thread.
 */
final class NodePairing {
    static final String TAG = "aigw-pair";
    private static final int NOTE_ID = 2;

    enum Source { IN_APP, INTENT, FILE }

    /** Progress / result line for the status screen (also logged). */
    static volatile String status;

    private NodePairing() {}

    /** What a finished pairing still needs from the user. */
    static final class Outcome {
        final String message;
        /** Hub-offered publisher keys not verified out of band: confirm by fingerprint on screen, or ignore. */
        final JSONArray unconfirmedPublishers;
        Outcome(String message, JSONArray unconfirmedPublishers) { this.message = message; this.unconfirmedPublishers = unconfirmedPublishers; }
    }

    static boolean isPaired(Context ctx) { return CoreHolder.vault(ctx).pin() != null || CoreHolder.vault(ctx).get() != null; }

    /** Headless: {@code "headless": true} in gateway.conf, in the provisioning payload, or no display at all. */
    static boolean headless(Context ctx, PairingPayload p) {
        if (p != null && Boolean.TRUE.equals(p.headless)) return true;
        GatewayCore c = CoreHolder.current();
        if (c != null && c.config.headless) return true;
        try {
            JSONObject o = new JSONObject(readConf(ctx));
            if (o.optBoolean("headless", false)) return true;
        } catch (Exception ignored) {}
        DisplayManager dm = ctx.getSystemService(DisplayManager.class);
        return dm == null || dm.getDisplays().length == 0;
    }

    static File confFile(Context ctx) { return new File(ctx.getApplicationContext().getExternalFilesDir(null), "gateway.conf"); }

    static String readConf(Context ctx) throws java.io.IOException { return ConfFile.read(confFile(ctx)); }

    static void say(Context ctx, String s) {
        status = s;
        Log.i(TAG, s);
        CoreHolder.log(ctx).line("pairing: " + s);
    }

    private static OkHttpClient http(PairingPayload p, String cert) {
        OkHttpClient base = new OkHttpClient.Builder().connectTimeout(15, TimeUnit.SECONDS).readTimeout(30, TimeUnit.SECONDS)
                .followRedirects(false).followSslRedirects(false).build();
        if (cert == null) return base;
        // a pinned certificate (from the payload, or the existing pin): pairing traffic goes only to that certificate
        String ws = "wss://" + p.hub.substring("https://".length()).replaceAll("/.*$", "");
        return OkHttpConnector.pinnedClient(base, HubEndpoint.of(ws, "x".repeat(32), cert));
    }

    static Outcome pair(Context ctx, PairingPayload p, Source source) throws Exception {
        Context app = ctx.getApplicationContext();
        if (!PairingProgress.current().inFlight()) PairingProgress.publish(PairingProgress.contacting(p.hub, p.deviceFlow()));
        String text = readConf(app);
        JSONObject cur;
        try { cur = text.isEmpty() ? new JSONObject() : new JSONObject(text); } catch (Exception e) { cur = new JSONObject(); }
        checkUnpaired(CoreHolder.vault(app), cur); // first: what the checks below advise does not help a device that has a hub
        String oldPin = CoreHolder.vault(app).pin();
        HubPin.checkRepoint(oldPin, p.hub, p.hubCertSha256); // refuses while the stored pin cannot be read
        String cert = HubPin.certFor(oldPin, p.hubCertSha256);
        try { ConfigEdits.checkPairable(text, Build.MODEL); } // before the code is spent and the token is saved
        catch (ConfigException e) {
            throw new ConfigException("gateway.conf is broken: " + e.getMessage() + ". Correct it, or reset the pairing to start with a new one");
        }
        String name = cur.optString("name", "").trim();
        if (name.isEmpty()) name = Build.MODEL;
        PairingClient.Result r;
        if (p.deviceFlow()) r = deviceFlow(app, p, name, cert);
        else {
            say(app, "pairing with " + p.hub + "…");
            r = new PairingClient(http(p, cert)).pair(p, name, NodeDevice.json(app));
        }
        // The answer cannot send the node (and its token) to another host, and a pinned certificate is never dropped.
        String newPin = HubPin.pinAfter(oldPin, p.hub, p.hubCertSha256, p.discovered, r.wsUrl);
        String linkCert = HubPin.fromJson(newPin).certSha256;

        // Keys from the hub's answer, and from a provisioning file, count only when the payload lists their keyId.
        JSONArray offered = new JSONArray();
        for (int i = 0; i < r.trustedPublishers.length(); i++) offered.put(r.trustedPublishers.get(i));
        if (source == Source.FILE && p.trustedPublishers != null) for (int i = 0; i < p.trustedPublishers.length(); i++) offered.put(p.trustedPublishers.get(i));
        PublisherTrust pt = PublisherTrust.select(offered, p.publishers);
        JSONArray trust = new JSONArray();
        for (int i = 0; i < pt.accepted.length(); i++) trust.put(pt.accepted.get(i));
        final boolean[] autoOut = new boolean[1];
        final String linkCertF = linkCert, nodeToken = r.nodeToken, wsUrl = r.wsUrl, hubName = r.hubName;
        save(CoreHolder.vault(app), confFile(app), now -> { // the file as it is now: a Trust or recipe edit since the start is kept
            JSONObject o;
            try { o = now.isEmpty() ? new JSONObject() : new JSONObject(now); } catch (Exception x) { o = new JSONObject(); }
            boolean configured = o.optJSONArray("trustedPublishers") != null && o.optJSONArray("trustedPublishers").length() > 0;
            boolean keysVerified = pt.verifiedOutOfBand() || (configured && p.publishers.isEmpty());
            // never switched on by a (re-)pairing: the owner's earlier choice is kept, a first pairing starts off
            autoOut[0] = ConfigEdits.autoApplyAfterPairing(now, keysVerified, source == Source.FILE, p.autoApplyRecipes);
            return ConfigEdits.paired(now, wsUrl, linkCertF, hubName, trust, autoOut[0], nodeToken, Build.MODEL).text;
        }, nodeToken, newPin);
        boolean auto = autoOut[0];
        GatewayPrefs.setEnabled(app, true);
        GatewayPrefs.setOfferModel(app, !auto); // automatic recipes need no question
        CoreHolder.reload(app); // swaps the core of the running service, or swaps a core held by same-device apps, or starts the service
        if (!GatewayService.running) app.startForegroundService(new android.content.Intent(app, GatewayService.class));
        cancelNote(app);

        StringBuilder m = new StringBuilder("Paired with " + r.hubName + " (" + r.wsUrl + ")");
        if (r.pending) m.append("; waiting for approval on the hub");
        if (pt.accepted.length() > 0) m.append("; trusting publisher key(s) ").append(join(pt.accepted));
        if (!pt.missing.isEmpty()) m.append("; the hub did not offer key(s) ").append(String.join(", ", pt.missing));
        m.append(auto ? "; automatic recipes on (kept from before)" : "; automatic recipes off (turn them on in the app's Settings)");
        say(app, m.toString());
        PairingProgress.publish(PairingProgress.current().paired(r.hubName, r.pending));
        ProvisioningFiles.writeStatus(app.getExternalFilesDir(null), new JSONObject().put("state", r.pending ? "pending" : "paired")
                .put("hub", r.wsUrl).put("hubName", r.hubName).put("autoApplyRecipes", auto).toString());
        boolean headless = headless(app, p);
        // offers wait for the person across restarts (a headless device has nobody to ask: nothing is kept)
        PublisherOffers.store(app).offered(HubPin.origin(p.hub), headless ? new JSONArray() : pt.unconfirmed, pt.accepted, System.currentTimeMillis());
        return new Outcome(m.toString(), headless || pt.unconfirmed.length() == 0 ? new JSONArray() : pt.unconfirmed);
    }

    /**
     * Refuses while this device has a hub: a pairing, or a hub block in gateway.conf with a key written by hand, which
     * the new pairing would replace. A block that no key belongs to is not in use; a pairing completes it.
     * A pin that cannot be read names no hub: {@link HubPin#checkRepoint} refuses it in words of its own.
     */
    static void checkUnpaired(TokenVault vault, JSONObject conf) throws HubPin.RepointException {
        HubPin pin = HubPin.fromJson(vault.pin());
        JSONObject block = conf.optJSONObject("hub");
        if (pin != null ? pin.unreadable : block == null || block.optString("token", "").isEmpty() && vault.get() == null) return;
        String hub = pin != null ? pin.pairOrigin : HubPin.origin(block.optString("url", ""));
        throw new HubPin.RepointException("this device is paired with " + (hub == null ? "a hub" : hub) + " already"
                + (pin != null ? "; reset the pairing first" : ", by the hub block in gateway.conf; reset the pairing first, which removes that block")
                + " (Reset pairing in the app, or a pairing-reset file next to the new request and an app restart)");
    }

    /**
     * Saves a new pairing: first the hub link in gateway.conf ({@code link}), then key and pin together. A device that
     * stops in between has a hub block that no key belongs to, so it is not paired and can pair again. When the vault
     * fails, the file is put back as it was.
     */
    static void save(TokenVault vault, File conf, ConfFile.Editor link, String token, String pin) throws Exception {
        if (Thread.interrupted()) throw new InterruptedException("cancelled"); // the vault would lose a cancel on the screen
        vault.clear(); // a key without a pin, left by an earlier version, must not go to the new link
        String[] before = new String[1];
        String linked = ConfFile.edit(conf, now -> { before[0] = now; return link.edit(now); });
        try { vault.put(token, pin); }
        catch (RuntimeException e) {
            ConfFile.edit(conf, now -> {
                if (!now.equals(linked)) return null; // edited since
                if (!before[0].isEmpty()) return before[0];
                Files.delete(conf.toPath());
                return null;
            });
            throw e;
        }
    }

    private static String join(JSONArray keys) {
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < keys.length(); i++) b.append(i == 0 ? "" : ", ").append(keys.optJSONObject(i).optString("keyId"));
        return b.toString();
    }

    private static PairingClient.Result deviceFlow(Context app, PairingPayload p, String name, String cert) throws Exception {
        DeviceFlow f = new DeviceFlow(http(p, cert), Thread::sleep, System::currentTimeMillis);
        say(app, "asking " + p.hub + " for device authorization…");
        DeviceFlow.Authorization a = f.start(p, name, NodeDevice.json(app));
        String line = "Approve this device on the hub: code " + a.userCode + " at " + a.verificationUrl;
        say(app, line);
        note(app, "Pairing code " + a.userCode, "Approve it at " + a.verificationUrl);
        long expires = System.currentTimeMillis() + a.expiresIn * 1000L;
        PairingProgress.publish(PairingProgress.current().showingCode(a.userCode, a.verificationUrl, a.verificationUrlComplete, expires, a.interval));
        ProvisioningFiles.writeStatus(app.getExternalFilesDir(null), new JSONObject().put("state", "authorization_pending")
                .put("userCode", a.userCode).put("verificationUrl", a.verificationUrl).put("expiresAtMs", expires).toString());
        try {
            return f.poll(p, a, new DeviceFlow.Listener() {
                @Override public void started(DeviceFlow.Authorization x) {}
                @Override public void polling(DeviceFlow.Authorization x, int interval) {
                    status = line + " (checking every " + interval + " s)";
                    PairingProgress.publish(PairingProgress.current().polling(interval));
                }
            });
        } catch (Exception e) {
            ProvisioningFiles.writeStatus(app.getExternalFilesDir(null), new JSONObject().put("state", "failed").put("error", String.valueOf(e.getMessage())).toString());
            cancelNote(app);
            throw e;
        }
    }

    /**
     * Trusts publisher keys the user confirmed by fingerprint, then reloads. Returns whether gateway.conf now lists
     * every one of them (read back after the write), so the caller can tell the person it stuck.
     */
    static boolean trustConfirmed(Context ctx, JSONArray keys) throws Exception {
        Context app = ctx.getApplicationContext();
        String vault = CoreHolder.vault(app).get();
        String now = ConfFile.edit(confFile(app), cur -> ConfigEdits.trustPublishers(cur, keys, vault, Build.MODEL).text);
        CoreHolder.reload(app);
        return ConfigEdits.trusts(now, keys);
    }

    /** The owner switched automatic recipe application on or off in the app. */
    static void setAutoApply(Context ctx, boolean on) throws Exception {
        Context app = ctx.getApplicationContext();
        String vault = CoreHolder.vault(app).get();
        ConfFile.edit(confFile(app), cur -> ConfigEdits.set(cur, "autoApplyRecipes", on, vault, Build.MODEL).text);
        CoreHolder.reload(app);
    }

    /**
     * Local reset ("Reset pairing" or a pairing-reset file): forgets token, pin and hub link, keeps the owner's
     * automatic-recipes choice; {@code forgetPublishers} also drops the trusted publisher keys. A broken gateway.conf
     * is moved aside, and the person is told on the screen and in the log. Does not reload. Returns the old pairing for
     * {@link #unpair}, null when there was no key.
     */
    static HubUnpair reset(Context ctx, String why) { return reset(ctx, why, false); }

    static HubUnpair reset(Context ctx, String why, boolean forgetPublishers) {
        Context app = ctx.getApplicationContext();
        String conf = "";
        try { conf = readConf(app); } catch (java.io.IOException ignored) {} // the edit below says so
        HubUnpair old = HubUnpair.forget(CoreHolder.vault(app), new File(app.getFilesDir(), GatewayCore.LAN_FILE), conf);
        GatewayPrefs.setOfferModel(app, false);
        PublisherOffers.store(app).clear(); // offered publisher keys belong to the old pairing
        GatewayActions.pairingReset(); // the next hub is asked for its publisher keys afresh
        String moved = null;
        try {
            File f = confFile(app);
            if (f.isFile()) moved = ConfigEdits.resetPairing(f, forgetPublishers, Build.MODEL);
        } catch (Exception e) {
            CoreHolder.log(app).line("pairing reset: cannot rewrite gateway.conf: " + e.getMessage());
        }
        ProvisioningFiles.writeStatus(app.getExternalFilesDir(null), "{\"state\":\"unpaired\"}");
        say(app, "pairing reset (" + why + (forgetPublishers ? "; trusted publisher keys forgotten" : "") + ")" + (moved == null ? "" : ". " + moved));
        if (moved != null) GatewayActions.notice(moved);
        PairingProgress.publish(PairingProgress.IDLE);
        return old;
    }

    /**
     * After a {@link #reset}: has the hub remove the key of the old pairing. Returns what is left to do for the person,
     * null when nothing is; the log has it too, for a device without a screen. Blocking; call off the main thread.
     */
    static String unpair(Context app, HubUnpair old) {
        if (old == null) return null;
        HubUnpair.Answer a = old.ask(HubUnpair.TIMEOUT_MS);
        if (a.result == HubUnpair.Result.REMOVED) {
            CoreHolder.log(app).line("pairing reset: the hub removed this device's old key");
            return null;
        }
        String left = app.getString(a.result == HubUnpair.Result.REFUSED ? R.string.unpair_refused : R.string.unpair_unconfirmed);
        CoreHolder.log(app).line("pairing reset: " + left + (a.why == null ? "" : " (" + a.why + ")"));
        return left;
    }

    /** Records a failed or declined pairing in the status line, the log and pairing-status.json. */
    static void failed(Context ctx, String why) {
        say(ctx, why);
        PairingProgress.publish(PairingProgress.current().failed(why));
        try { ProvisioningFiles.writeStatus(ctx.getApplicationContext().getExternalFilesDir(null),
                new JSONObject().put("state", "failed").put("error", why).toString()); } catch (Exception ignored) {}
    }

    /**
     * Headless provisioning (service start, or the app opened over adb on a device without a screen): a
     * pairing-request.json pairs directly; a pairing-reset file is honoured only together with a valid request
     * (reset, then pair with it). Both files are deleted once consumed, whatever the outcome. Devices with a screen
     * leave both to MainActivity, which asks first. One caller at a time: the service start and the opened app both come
     * here, and the request stays in its file until the hub has answered about the old key, for the next start if this one
     * is killed meanwhile.
     */
    static synchronized void provisionHeadless(Context ctx) {
        Context app = ctx.getApplicationContext();
        File dir = app.getExternalFilesDir(null);
        boolean req = ProvisioningFiles.hasRequest(dir), reset = ProvisioningFiles.hasReset(dir);
        if (!req && !reset) return;
        if (!ProvisioningFiles.supported(Build.VERSION.SDK_INT)) {
            try { ProvisioningFiles.takeRequest(dir); } catch (Exception ignored) {}
            ProvisioningFiles.takeReset(dir);
            failed(app, "provisioning files refused: Android " + Build.VERSION.RELEASE + " lets other apps write them (needs API "
                    + ProvisioningFiles.MIN_SDK + "+)");
            return;
        }
        PairingPayload p = null;
        String bad = null;
        try { p = ProvisioningFiles.peekRequest(dir); } catch (Exception e) { bad = e.getMessage(); } // a bad request is deleted
        if (!headless(app, p)) return; // a screen: MainActivity confirms
        switch (ProvisioningFiles.resetAction(true, reset, p != null)) {
            case IGNORE:
                ProvisioningFiles.takeReset(dir);
                failed(app, "pairing-reset ignored: on a headless device it needs a valid pairing-request.json next to it"
                        + (bad == null ? "" : " (" + bad + ")"));
                return;
            case RESET_THEN_PAIR:
                ProvisioningFiles.takeReset(dir);
                unpair(app, reset(app, "pairing-reset file with a new pairing request")); // first, so the hub can give the name again
                break;
            default:
                break;
        }
        if (p == null) { if (bad != null) failed(app, "pairing-request.json refused: " + bad); return; }
        try { ProvisioningFiles.takeRequest(dir); } catch (Exception ignored) {} // consumed before pairing: acts once
        try { pair(app, p, Source.FILE); }
        catch (Exception e) { failed(app, "pairing from pairing-request.json failed: " + e.getMessage()); }
    }

    private static void note(Context app, String title, String text) {
        NotificationManager nm = app.getSystemService(NotificationManager.class);
        if (nm == null) return;
        nm.notify(NOTE_ID, new Notification.Builder(app, "gateway").setContentTitle(title).setContentText(text)
                .setStyle(new Notification.BigTextStyle().bigText(text)).setSmallIcon(android.R.drawable.ic_menu_share).build());
    }

    private static void cancelNote(Context app) {
        NotificationManager nm = app.getSystemService(NotificationManager.class);
        if (nm != null) nm.cancel(NOTE_ID);
    }
}
