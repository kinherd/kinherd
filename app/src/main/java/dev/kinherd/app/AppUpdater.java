// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.Activity;
import android.app.PendingIntent;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageInstaller;
import android.net.Uri;
import android.os.Build;
import android.os.Handler;
import android.os.HandlerThread;
import android.provider.Settings;

import androidx.lifecycle.LiveData;
import androidx.lifecycle.MutableLiveData;

import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.TimeUnit;

import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.update.AppUpdate;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;

/**
 * "Update available" (docs/UPDATES.md): checks the linked hub's signed update manifest when the app starts and then
 * at most once a day (LAN endpoints first, then the public URL, each with the link's TLS rules), downloads the APK
 * for this build from the hub, checks it against the signed manifest and hands it to the system installer. The
 * user always confirms the install on the system screen; nothing is ever installed silently.
 */
public final class AppUpdater {
    public enum Phase { IDLE, CHECKING, AVAILABLE, DOWNLOADING, NEEDS_PERMISSION, INSTALLING, ERROR }

    /** What the update card shows. */
    public static final class State {
        public final Phase phase;
        public final AppUpdate.Offer offer; // AVAILABLE and later
        public final long done;             // DOWNLOADING: bytes so far
        public final String message;        // ERROR (and the last check's problem while IDLE)
        /** The last check found that the hub publishes no app updates (404): nothing to install, nothing wrong. */
        public final boolean noReleases;

        State(Phase phase, AppUpdate.Offer offer, long done, String message) { this(phase, offer, done, message, false); }

        State(Phase phase, AppUpdate.Offer offer, long done, String message, boolean noReleases) {
            this.phase = phase; this.offer = offer; this.done = done; this.message = message; this.noReleases = noReleases;
        }
    }

    static final long DAY_MS = 24 * 60 * 60_000L;
    private static final String PREFS = "app-update", LAST_CHECK = "lastCheckMs";
    static final String ACTION_STATUS = "dev.kinherd.app.UPDATE_INSTALL_STATUS";

    private static volatile AppUpdater instance;
    private final Context app;
    private final Handler worker;
    private final MutableLiveData<State> state = new MutableLiveData<>(new State(Phase.IDLE, null, 0, null));

    private AppUpdater(Context app) {
        this.app = app.getApplicationContext();
        HandlerThread t = new HandlerThread("app-update");
        t.start();
        worker = new Handler(t.getLooper());
    }

    public static AppUpdater get(Context c) {
        AppUpdater u = instance;
        if (u == null) synchronized (AppUpdater.class) {
            if (instance == null) instance = new AppUpdater(c);
            u = instance;
        }
        return u;
    }

    public LiveData<State> state() { return state; }

    private State now() { State s = state.getValue(); return s == null ? new State(Phase.IDLE, null, 0, null) : s; }

    /** At start and on every return to the app: checks when the last check is a day old (or never ran). */
    public void maybeCheck() {
        long last = app.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getLong(LAST_CHECK, 0);
        if (System.currentTimeMillis() - last >= DAY_MS) check();
    }

    /** Checks now (the card's "Check for updates"). */
    public void check() {
        Phase p = now().phase;
        if (p == Phase.CHECKING || p == Phase.DOWNLOADING || p == Phase.INSTALLING) return;
        state.postValue(new State(Phase.CHECKING, now().offer, 0, null));
        worker.post(this::doCheck);
    }

    private static final class Source {
        final String base;
        final HubEndpoint link; // TLS rules (pin) for the client
        Source(String base, HubEndpoint link) { this.base = base; this.link = link; }
    }

    private List<Source> sources(GatewayCore c) {
        List<Source> out = new ArrayList<>();
        HubEndpoint hub = c.config.hubLink;
        if (hub == null) return out;
        for (NodeProtocol.LanEndpoint e : GatewayCore.loadLan(new File(app.getFilesDir(), GatewayCore.LAN_FILE), hub.url)) {
            try {
                HubEndpoint l = HubEndpoint.of(e.url, hub.token, e.certSha256);
                out.add(new Source(l.httpBase(), l));
            } catch (IllegalArgumentException ignored) { }
        }
        out.add(new Source(hub.httpBase(), hub));
        return out;
    }

    private static OkHttpClient client(HubEndpoint h, long readSeconds) {
        // no Authorization header: the update endpoints are public, and the node token stays on the node link
        return OkHttpConnector.httpClient(h).newBuilder().connectTimeout(10, TimeUnit.SECONDS).readTimeout(readSeconds, TimeUnit.SECONDS)
                .followRedirects(false).followSslRedirects(false).build();
    }

    private int waits;

    private void doCheck() {
        GatewayCore c = CoreHolder.current();
        GatewayLog log = CoreHolder.log(app);
        if (c == null || c.config.hubLink == null) {
            if (waits++ < 10) { worker.postDelayed(this::doCheck, 30_000); return; } // the gateway is still starting
            waits = 0;
            state.postValue(new State(Phase.IDLE, null, 0, "not linked to a hub"));
            return;
        }
        waits = 0;
        String problem = null;
        AppUpdate.Offer offer = null;
        boolean answered = false, noReleases = false;
        for (Source s : sources(c)) {
            Request req = new Request.Builder().url(s.base + "/updates/manifest.json?channel=" + AppUpdate.CHANNEL).build();
            try (Response r = client(s.link, 20).newCall(req).execute()) {
                if (AppUpdate.noReleases(r.code())) { problem = null; noReleases = true; answered = true; break; }
                if (r.code() != 200 || r.body() == null) { problem = s.base + ": HTTP " + r.code(); continue; }
                String json = dev.kinherd.app.net.HttpBodies.utf8(r.body(), AppUpdate.MAX_MANIFEST);
                answered = true;
                offer = AppUpdate.check(json, c.config.trustedPublishers, AppUpdate.CHANNEL, BuildConfig.FLAVOR, BuildConfig.BUILD_TYPE, BuildConfig.VERSION_CODE);
                problem = null;
                if (offer != null) offer = withBase(offer, s);
                break;
            } catch (AppUpdate.UpdateException e) {
                problem = e.getMessage();
                answered = true;
                break; // a refused manifest is reported, not retried elsewhere
            } catch (IOException e) {
                problem = s.base + ": " + e.getMessage();
            }
        }
        if (answered) app.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putLong(LAST_CHECK, System.currentTimeMillis()).apply();
        if (offer != null) {
            log.line("update available: " + offer + " from the hub (signed by " + offer.keyId + ")");
            state.postValue(new State(Phase.AVAILABLE, offer, 0, null));
        } else {
            if (problem != null) log.line("update check: " + problem);
            else if (noReleases) log.line("update check: this hub publishes no app updates");
            state.postValue(new State(Phase.IDLE, null, 0, problem, noReleases));
        }
    }

    /** The base URL the offer was read from, kept for the download (url is relative to the hub). */
    private final java.util.Map<AppUpdate.Offer, Source> from = new java.util.concurrent.ConcurrentHashMap<>();

    private AppUpdate.Offer withBase(AppUpdate.Offer o, Source s) { from.put(o, s); return o; }

    /** Downloads, verifies and hands the APK to the system installer (the user confirms there). */
    public void install(Activity a) {
        State s = now();
        if (s.offer == null || s.phase == Phase.DOWNLOADING || s.phase == Phase.INSTALLING) return;
        if (!app.getPackageManager().canRequestPackageInstalls()) {
            state.setValue(new State(Phase.NEEDS_PERMISSION, s.offer, 0, null));
            a.startActivity(new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:" + app.getPackageName())));
            return;
        }
        AppUpdate.Offer o = s.offer;
        state.setValue(new State(Phase.DOWNLOADING, o, 0, null));
        worker.post(() -> doInstall(o));
    }

    private void doInstall(AppUpdate.Offer o) {
        GatewayLog log = CoreHolder.log(app);
        File dir = new File(app.getCacheDir(), "updates");
        File apk = new File(dir, o.name);
        try {
            //noinspection ResultOfMethodCallIgnored
            dir.mkdirs();
            File[] old = dir.listFiles();
            if (old != null) for (File f : old) if (!f.getName().equals(o.name)) //noinspection ResultOfMethodCallIgnored
                f.delete();
            if (!AppUpdate.matches(apk, o)) {
                GatewayCore c = CoreHolder.current();
                List<Source> srcs = new ArrayList<>();
                Source first = from.get(o);
                if (first != null) srcs.add(first);
                if (c != null) for (Source x : sources(c)) if (first == null || !x.base.equals(first.base)) srcs.add(x);
                IOException last = new IOException("no hub address");
                boolean ok = false;
                for (Source src : srcs) {
                    Request req = new Request.Builder().url(src.base + o.url).build();
                    try (Response r = client(src.link, 120).newCall(req).execute()) {
                        if (r.code() != 200 || r.body() == null) { last = new IOException(src.base + ": HTTP " + r.code()); continue; }
                        try (InputStream in = r.body().byteStream()) {
                            AppUpdate.download(in, apk, o, n -> state.postValue(new State(Phase.DOWNLOADING, o, n, null)));
                        }
                        ok = true;
                        break;
                    } catch (IOException e) {
                        last = e;
                    }
                }
                if (!ok) throw last;
            }
            if (!AppUpdate.matches(apk, o)) throw new AppUpdate.UpdateException(o.name + " changed after the download; not installed");
            log.line("update: " + o.name + " verified (sha256 " + o.sha256.substring(0, 12) + "…, signed manifest by " + o.keyId + "); asking the system installer");
            state.postValue(new State(Phase.INSTALLING, o, o.size, null));
            commit(apk);
        } catch (AppUpdate.UpdateException | IOException e) {
            //noinspection ResultOfMethodCallIgnored
            apk.delete();
            log.line("update not installed: " + e.getMessage());
            state.postValue(new State(Phase.ERROR, o, 0, e.getMessage()));
        }
    }

    /** A PackageInstaller session that requires the user's confirmation; the result comes to {@link StatusReceiver}. */
    private void commit(File apk) throws IOException {
        PackageInstaller pi = app.getPackageManager().getPackageInstaller();
        PackageInstaller.SessionParams p = new PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL);
        p.setAppPackageName(app.getPackageName());
        p.setSize(apk.length());
        if (Build.VERSION.SDK_INT >= 31) p.setRequireUserAction(PackageInstaller.SessionParams.USER_ACTION_REQUIRED);
        int id = pi.createSession(p);
        try (PackageInstaller.Session s = pi.openSession(id)) {
            try (OutputStream out = s.openWrite("base.apk", 0, apk.length()); InputStream in = new FileInputStream(apk)) {
                byte[] buf = new byte[64 * 1024];
                for (int r; (r = in.read(buf)) > 0; ) out.write(buf, 0, r);
                s.fsync(out);
            }
            Intent i = new Intent(app, StatusReceiver.class).setAction(ACTION_STATUS);
            PendingIntent pend = PendingIntent.getBroadcast(app, id, i, PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_MUTABLE);
            s.commit(pend.getIntentSender());
        }
    }

    void onStatus(Intent i) {
        int st = i.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE);
        State s = now();
        if (st == PackageInstaller.STATUS_PENDING_USER_ACTION) {
            Intent confirm = i.getParcelableExtra(Intent.EXTRA_INTENT);
            if (confirm != null) app.startActivity(confirm.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)); // the system's install screen
            return;
        }
        String msg = i.getStringExtra(PackageInstaller.EXTRA_STATUS_MESSAGE);
        CoreHolder.log(app).line("update: installer status " + st + (msg == null ? "" : " (" + msg + ")"));
        if (st == PackageInstaller.STATUS_SUCCESS) return; // the app is replaced and restarted (MY_PACKAGE_REPLACED)
        state.postValue(new State(st == PackageInstaller.STATUS_FAILURE_ABORTED ? Phase.AVAILABLE : Phase.ERROR, s.offer, 0,
                st == PackageInstaller.STATUS_FAILURE_ABORTED ? null : (msg == null ? "the installer refused the update" : msg)));
    }

    /** PackageInstaller session results. */
    public static final class StatusReceiver extends BroadcastReceiver {
        @Override public void onReceive(Context c, Intent i) {
            if (ACTION_STATUS.equals(i.getAction())) get(c).onStatus(i);
        }
    }

    /** Back from the "install unknown apps" setting: install if it is now allowed. */
    public void resumed(Activity a) {
        if (now().phase == Phase.NEEDS_PERMISSION) {
            if (app.getPackageManager().canRequestPackageInstalls()) install(a);
            else state.setValue(new State(Phase.AVAILABLE, now().offer, 0, null));
        }
    }
}
