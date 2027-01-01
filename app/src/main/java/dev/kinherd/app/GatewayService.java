// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.NotificationManager;
import android.app.Service;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.ServiceInfo;
import android.net.ConnectivityManager;
import android.net.LinkAddress;
import android.net.LinkProperties;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.net.NetworkRequest;
import android.os.BatteryManager;
import android.os.IBinder;
import android.os.PowerManager;

import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.lifecycle.NetworkChoice;
import dev.kinherd.app.lifecycle.OwnerProtections;
import dev.kinherd.app.lifecycle.ProtectionGate;
import dev.kinherd.app.lifecycle.PowerPolicy;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.peer.Fingerprint;
import dev.kinherd.app.ui.GatewayNotification;
import dev.kinherd.app.ui.GatewayPresenter;
import dev.kinherd.app.ui.PairingProgress;
import dev.kinherd.app.ui.UiState;

import java.io.File;
import java.io.FileInputStream;
import java.net.Inet4Address;
import java.security.KeyStore;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

import javax.net.ssl.KeyManagerFactory;

import fi.iki.elonen.NanoHTTPD;

/**
 * Foreground service hosting the gateway. Files live in the app's external files dir (pushed over adb, never in the
 * APK): {@code gateway.conf}, {@code gateway.p12} (TLS key + self-signed certificate) and {@code models/<id>/}.
 * Start-up wiring is in {@link GatewayCore}; this class only does Android glue: notification, network binding,
 * wake lock, TLS server and the idle-unload timer. It serves on the Wi-Fi or Ethernet IPv4 address (Ethernet preferred,
 * never mobile data) and holds a partial wake lock only on external power or with {@code "keepAwake": true}.
 *
 * <p>Node mode with a websocket hub link: the service starts the core's {@code HubLink}, feeds it the device's
 * default network (any transport, mobile data included: the link is outbound, so NAT does not matter) and, with
 * {@code "listen": false}, opens no inbound port at all.
 *
 * <p>The core itself is shared with {@link LocalGatewayService} through {@link CoreHolder}: stopping this service
 * stops only the LAN server while same-device apps are still bound.
 */
public class GatewayService extends Service {
    /** Read by {@link MainActivity}. */
    static volatile String status = "stopped", address;
    /** Whether an instance is alive (between onCreate and onDestroy). */
    static volatile boolean running;
    private static volatile GatewayService instance;

    /** The running service takes a new core (new gateway.conf, packages or tweaks) and stays up; false when none runs. */
    static boolean reload() {
        GatewayService s = instance;
        if (s == null) return false;
        try { s.starts.execute(s::replaceCore); return true; } catch (RejectedExecutionException e) { return false; } // being destroyed
    }

    private void replaceCore() {
        if (destroyed || !GatewayPrefs.enabled(this)) return; // paused meanwhile: onDestroy is on its way
        letGo("reloading");
        CoreHolder.swapStale(this);
        init();
    }

    /** Waits for a core and wires it, or replaces it: one after the other. */
    private final ExecutorService starts = Executors.newSingleThreadExecutor(r -> new Thread(r, "gateway-wait"));
    private volatile GatewayCore core;

    private GatewayLog log;
    private GatewayServer server, directServer;
    private String directIp;
    private int directPrefix = -1;
    private volatile String directCn;
    /** Read / keep-alive idle timeout of direct-listener connections (NanoHTTPD's default is 5 s). */
    static final int DIRECT_IDLE_MS = 30_000;
    private volatile boolean directUp;
    private ConnectivityManager cm;
    private ConnectivityManager.NetworkCallback cb, hubNet;
    private Network defaultNet;
    private String linkHeadline;
    private PowerManager.WakeLock wl;
    private String boundIp;
    private GatewayNsd nsd;
    private volatile boolean destroyed;
    private NetworkChoice nets = new NetworkChoice();
    /** Notification refresh for the job counts; status changes post at once through {@link #set}. */
    private static final long NOTE_REFRESH_S = 60;
    private final ScheduledExecutorService notes = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "notification"); t.setDaemon(true); return t; });
    private volatile String noteKey;

    private final BroadcastReceiver power = new BroadcastReceiver() {
        @Override public void onReceive(Context c, Intent i) { updateWakeLock(); }
    };

    @Override public void onCreate() {
        super.onCreate();
        running = true;
        instance = this;
        log = CoreHolder.log(this);
        GatewayNotification.ensureChannel(this);
        startForeground(GatewayNotification.ID, GatewayNotification.build(this, null), ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE);
        notes.scheduleWithFixedDelay(this::updateNote, NOTE_REFRESH_S, NOTE_REFRESH_S, TimeUnit.SECONDS); // job counts
        wl = getSystemService(PowerManager.class).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "aigateway:serving");
        IntentFilter pf = new IntentFilter(Intent.ACTION_POWER_CONNECTED);
        pf.addAction(Intent.ACTION_POWER_DISCONNECTED);
        registerReceiver(power, pf);
        CoreHolder.acquire(this);
        starts.execute(this::init);
        new Thread(() -> NodePairing.provisionHeadless(this), "provisioning").start(); // headless: pairing-request.json
        GatewayActions.reofferPublisherKeys(this); // publisher keys offered at pairing that nobody answered yet
        Context app = getApplicationContext();
        GatewayCore.approvedHook = () -> GatewayActions.linkApproved(app); // a hosted account approves after pairing
    }

    private void init() {
        set("checking models…");
        GatewayCore c;
        try {
            c = CoreHolder.await(10 * 60_000L); // first start hashes the model files
        } catch (InterruptedException e) {
            return;
        }
        if (c == null) {
            if (!destroyed) set("error: " + (CoreHolder.error() == null ? "gateway did not start" : CoreHolder.error()));
            updateWakeLock(); // a reload: the core that asked for it may be gone
            return;
        }
        synchronized (this) {
            if (destroyed) return;
            core = c;
            nsd = new GatewayNsd(this, log);
            if (c.config.role == GatewayConfig.Role.HUB) nsd.discover(c.discovered); // status screen + GET /v1/nodes; never trusted
        }
        cm = getSystemService(ConnectivityManager.class);
        if (c.hubLink != null) startProtections(c); // before the link: the hello carries the first decision
        if (c.hubLink != null) startHubLink(c);
        if (c.hubLink != null) GatewayActions.reofferPublisherKeys(this); // the core is up now: a node paired without a recorded offer asks its hub
        if (!c.config.listen) {
            log.line("not listening (\"listen\": false): jobs arrive over the hub link only"
                    + (c.direct != null ? "; direct connections on port " + c.direct.port + " while on Wi-Fi or Ethernet" : ""));
            if (c.direct == null) { updateWakeLock(); return; }
        } else {
            set("waiting for Wi-Fi or Ethernet…");
        }
        ConnectivityManager.NetworkCallback lan = new ConnectivityManager.NetworkCallback() {
            @Override public void onCapabilitiesChanged(Network n, NetworkCapabilities nc) {
                NetworkChoice.Transport t = nc.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) ? NetworkChoice.Transport.ETHERNET
                        : nc.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) && !nc.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)
                        ? NetworkChoice.Transport.WIFI : null;
                synchronized (GatewayService.this) { if (core != c) return; nets.transport(n, t); rebind(); }
            }
            @Override public void onLinkPropertiesChanged(Network n, LinkProperties lp) {
                String ip = null;
                int prefix = 24;
                for (LinkAddress la : lp.getLinkAddresses())
                    if (la.getAddress() instanceof Inet4Address) { ip = la.getAddress().getHostAddress(); prefix = la.getPrefixLength(); }
                final String fip = ip;
                final int fprefix = prefix;
                synchronized (GatewayService.this) { if (core != c) return; nets.address(n, fip, fprefix); rebind(); }
            }
            @Override public void onLost(Network n) {
                synchronized (GatewayService.this) { if (core != c) return; nets.lost(n); rebind(); }
            }
        };
        // Wi-Fi OR Ethernet (transports in a request are alternatives); mobile data never matches.
        synchronized (this) {
            if (destroyed) return;
            cb = lan;
            cm.registerNetworkCallback(new NetworkRequest.Builder().addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
                    .addTransportType(NetworkCapabilities.TRANSPORT_ETHERNET).build(), cb);
        }
        updateWakeLock();
    }

    /**
     * Owner protections: the monitor feeds {@link ProtectionGate#NODE}; every serve / pause change (or rule edit) goes
     * to the hub at once in a heartbeat (no models while paused), and to the log and the dashboard.
     */
    private synchronized void startProtections(GatewayCore c) {
        if (destroyed) return;
        ProtectionGate.NODE.setListener(g -> {
            OwnerProtections.Decision d = g.decision();
            log.line("owner protections: " + (d.serving ? "serving" : "paused (" + d.reason() + ")"));
            if (c.hubLink != null) c.hubLink.heartbeatNow();
            try { notes.execute(this::updateNote); } catch (RejectedExecutionException ignored) {}
            dev.kinherd.app.ui.GatewayMonitor.get().refresh();
        });
        protections = new ProtectionMonitor(this, ProtectionGate.NODE);
        protections.start();
    }

    private ProtectionMonitor protections;

    /**
     * Node over WebSocket: connect out to the hub on whatever the default network is; pause while there is none.
     * Under the service lock, so a concurrent {@link #onDestroy} either sees the callback to unregister or wins first.
     */
    private synchronized void startHubLink(GatewayCore c) {
        if (destroyed) return;
        Network active = cm.getActiveNetwork();
        defaultNet = active;
        c.hubLink.network(active);
        hubNet = new ConnectivityManager.NetworkCallback() {
            @Override public void onAvailable(Network n) {
                synchronized (GatewayService.this) { if (core != c) return; defaultNet = n; }
                c.hubLink.network(n);
            }
            @Override public void onLost(Network n) {
                synchronized (GatewayService.this) {
                    if (core != c || !n.equals(defaultNet)) return;
                    defaultNet = null;
                }
                c.hubLink.network(null);
            }
        };
        cm.registerDefaultNetworkCallback(hubNet);
        c.hubLink.setListener(l -> {
            HubLink.Status st = l.status();
            if (c.direct != null && st.nodeName != null && !st.nodeName.isEmpty() && !st.nodeName.equals(directCn)) {
                // the welcome named this node: remember the name (the next start binds with it at once instead of
                // re-making the certificate twice) and re-make the direct certificate with that CN (off the socket
                // thread; under the lock, so a bind in progress finishes first and the rebind is then a no-op)
                new Thread(() -> {
                    saveHubNodeName(st.nodeName);
                    synchronized (GatewayService.this) { if (core == c && directServer != null) rebindDirect(c); }
                }, "direct-cn").start();
            }
            String h = st.headline();
            synchronized (GatewayService.this) {
                if (core != c || h.equals(linkHeadline)) return;
                linkHeadline = h;
            }
            set("model node · hub " + h + (address == null ? "" : " · serving " + address));
            log.line("hub link: " + h + (st.lastError == null ? "" : " (" + st.lastError + ")"));
        });
        c.hubLink.start();
    }

    /** Binds the listeners (the main server if "listen", the direct one if enabled) to the best LAN address. */
    private synchronized void rebind() {
        GatewayCore c = core;
        if (c == null || destroyed) return;
        if (c.config.listen) rebindMain();
        rebindDirect(c);
    }

    /** Binds to the best LAN address, rebinding when it changes and pausing when none is left. */
    private synchronized void rebindMain() {
        String ip = nets.best();
        if (ip == null) { if (boundIp != null) unbind("no Wi-Fi or Ethernet"); return; }
        if (ip.equals(boundIp)) return;
        if (boundIp != null) unbind("address changed");
        GatewayCore c = core;
        if (c == null || destroyed) return;
        try {
            int port = c.config.port;
            GatewayServer s = new GatewayServer(ip, port, c.api);
            char[] pw = c.config.keystorePassword;
            KeyStore ks = KeyStore.getInstance("PKCS12");
            try (FileInputStream in = new FileInputStream(new File(getExternalFilesDir(null), "gateway.p12"))) { ks.load(in, pw); }
            KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
            kmf.init(ks, pw);
            s.makeSecure(NanoHTTPD.makeSSLSocketFactory(ks, kmf), new String[]{"TLSv1.3", "TLSv1.2"});
            s.start(NanoHTTPD.SOCKET_READ_TIMEOUT, true);
            server = s; boundIp = ip;
            String fp = ownCertSha256(ks);
            c.discovered.setSelfCert(fp);
            boolean node = c.config.role == GatewayConfig.Role.NODE;
            if (nsd != null) nsd.advertise(node ? GatewayNsd.NODE_TYPE : GatewayNsd.TYPE, c.config.name, port, versionName(), fp);
            address = "https://" + ip + ":" + port;
            // Node / hub traffic leaves through the same Wi-Fi or Ethernet network we serve on, never the default route.
            Object net = nets.bestNetwork();
            if (net instanceof Network) c.transport.bindTo(((Network) net)::openConnection);
            c.setSelf(address, fp);
            set((node ? "model node · " + (linkHeadline == null ? "" : "hub " + linkHeadline + " · ") : "hub · ") + "serving " + address + " · " + c.scheduler.ids().size() + " model(s)"
                    + (node ? "" : " · " + c.config.tokens.size() + " client(s)"));
            log.line("listening on " + ip + ":" + port + " (" + nets.bestLabel() + ") as \"" + c.config.name + "\"");
        } catch (Throwable e) {
            set("error: " + e.getMessage());
            log.line("bind failed: " + e);
        }
    }

    /**
     * Direct connections (docs/DIRECT.md): HTTPS on the best Wi-Fi / Ethernet address with the node's own certificate
     * ({@link DirectIdentity}, re-made when the address changes), accepting only ticketed runs. The hub learns the
     * endpoint, pin and subnet from the next heartbeat, sent at once.
     */
    /** Failed direct binds in a row (the retry backoff). */
    private int bindFailures;

    private synchronized void rebindDirect(GatewayCore c) {
        if (c.direct == null || core != c || destroyed) return;
        String ip = nets.best();
        int prefix = nets.bestPrefix();
        if (ip == null) {
            if (directServer != null) unbindDirect("no Wi-Fi or Ethernet");
            else c.direct.stopped(null);
            return;
        }
        String cn = directName(c);
        if (ip.equals(directIp) && prefix == directPrefix && cn.equals(directCn) && directServer != null) return;
        try {
            // The identity first (a new key and certificate take seconds on a TV), then swap the listeners: the old
            // one keeps serving meanwhile, and the hub never sees the advertisement withdrawn for a mere rebind.
            DirectIdentity id = DirectIdentity.load(new File(getFilesDir(), "direct"), cn, java.util.List.of(ip));
            if (id.created) log.line("direct: new certificate for " + ip + " (sha256 " + id.certSha256 + ")");
            if (directServer != null) unbindDirect(cn.equals(directCn) ? "address changed" : "node name changed", false);
            GatewayServer s = new GatewayServer(ip, c.direct.port, req -> ProtectionGate.NODE.serving()
                    ? c.api.handleDirect(req, c.direct.tickets, c.direct.usage)
                    : dev.kinherd.app.api.ApiResponse.json(503, GatewayCore.pausedJson(ProtectionGate.NODE)).header("Retry-After", "60"));
            KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
            kmf.init(id.keyStore, id.password);
            s.makeSecure(NanoHTTPD.makeSSLSocketFactory(id.keyStore, kmf), new String[]{"TLSv1.3", "TLSv1.2"});
            s.start(DIRECT_IDLE_MS, true); // keep-alive: clients reuse one TLS connection per node
            directServer = s; directIp = ip; directPrefix = prefix; directCn = cn; directUp = true;
            c.direct.serving(ip, prefix, id.certSha256);
            log.line("direct: listening on " + ip + ":" + c.direct.port);
            bindFailures = 0;
        } catch (Throwable e) {
            if (directServer != null) unbindDirect("rebind failed", false);
            boolean inUse = dev.kinherd.app.direct.DirectNode.portInUse(e);
            c.direct.stopped(inUse ? dev.kinherd.app.direct.DirectNode.PORT_IN_USE + c.direct.port : "listener failed: " + e.getMessage());
            long wait = dev.kinherd.app.direct.DirectNode.retryDelayMs(bindFailures++);
            log.line("direct: bind failed: " + e + "; trying again in " + wait / 1000 + " s");
            try { // another app may free the port (an old build uninstalled), so do not wait for a network change
                notes.schedule(() -> { synchronized (GatewayService.this) { if (!destroyed && core == c && directServer == null) rebindDirect(c); } },
                        wait, TimeUnit.MILLISECONDS);
            } catch (java.util.concurrent.RejectedExecutionException ignored) {}
        }
        if (c.hubLink != null) c.hubLink.heartbeatNow();
    }

    /**
     * The certificate's CN: the name the hub registered this node under (welcome {@code node}; before this start's
     * welcome, the one remembered from the last), else gateway.conf's name.
     */
    private String directName(GatewayCore c) {
        if (c.hubLink == null) return c.config.name;
        String n = c.hubLink.nodeName();
        if (n == null || n.isEmpty()) n = loadHubNodeName();
        return n != null && !n.isEmpty() ? n : c.config.name;
    }

    private File hubNodeNameFile() { return new File(new File(getFilesDir(), "direct"), "hub-node-name"); }

    private String loadHubNodeName() {
        try {
            String n = new String(java.nio.file.Files.readAllBytes(hubNodeNameFile().toPath()), java.nio.charset.StandardCharsets.UTF_8).trim();
            return n.isEmpty() || n.length() > 128 ? null : n;
        } catch (java.io.IOException | RuntimeException e) {
            return null;
        }
    }

    private void saveHubNodeName(String n) {
        if (n.equals(loadHubNodeName())) return;
        File f = hubNodeNameFile(), tmp = new File(f.getPath() + ".tmp");
        try {
            File dir = f.getParentFile();
            if (!dir.isDirectory() && !dir.mkdirs()) return;
            java.nio.file.Files.write(tmp.toPath(), n.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            if (!tmp.renameTo(f)) tmp.delete();
        } catch (java.io.IOException | RuntimeException ignored) {
        }
    }

    private synchronized void unbindDirect(String why) { unbindDirect(why, true); }

    /** {@code announce}: tell the hub at once that direct is off (false when a new listener follows right away). */
    private synchronized void unbindDirect(String why, boolean announce) {
        GatewayCore c = core;
        if (directServer != null) { directServer.stop(); directServer = null; log.line("direct: stopped: " + why); }
        directUp = false;
        directIp = null;
        directPrefix = -1;
        if (c != null && c.direct != null) {
            c.direct.stopped(null);
            if (announce && c.hubLink != null && !destroyed) c.hubLink.heartbeatNow();
        }
    }

    private synchronized void unbind(String why) {
        if (nsd != null) nsd.stopAdvertising();
        GatewayCore c = core;
        if (c != null) { c.setSelf(null, null); c.transport.bindTo(null); }
        if (server != null) { server.stop(); server = null; log.line("stopped: " + why); }
        boundIp = null;
        address = null;
        set("paused (" + why + ")");
    }

    /** Partial wake lock only while on external power (TVs always count) or with "keepAwake": true. */
    private synchronized void updateWakeLock() {
        if (wl == null || destroyed) return;
        GatewayCore c = core;
        Intent b = registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
        boolean hold = PowerPolicy.holdWakeLock(c != null && c.config.keepAwake, b != null,
                b != null && b.getBooleanExtra(BatteryManager.EXTRA_PRESENT, false), b == null ? 0 : b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0));
        if (hold && !wl.isHeld()) wl.acquire();
        else if (!hold && wl.isHeld()) wl.release();
    }

    /** SHA-256 of the server certificate (the value peers pin as certSha256 and mDNS advertises). */
    private static String ownCertSha256(KeyStore ks) {
        try {
            for (java.util.Enumeration<String> a = ks.aliases(); a.hasMoreElements(); ) {
                java.security.cert.Certificate cert = ks.getCertificate(a.nextElement());
                if (cert != null) return Fingerprint.sha256Hex(cert.getEncoded());
            }
        } catch (Exception ignored) {}
        return null;
    }

    private String versionName() {
        try { return getPackageManager().getPackageInfo(getPackageName(), 0).versionName; }
        catch (Exception e) { return "?"; }
    }

    private void set(String s) {
        status = s;
        try { notes.execute(this::updateNote); } catch (RejectedExecutionException ignored) {} // destroyed
        dev.kinherd.app.ui.GatewayMonitor.get().refresh(); // push the change to an open status screen now
    }

    /** Off the main thread: the notification shows the dashboard's banner state; re-posted only when it changed. */
    private void updateNote() {
        if (destroyed) return;
        try {
            UiState st = GatewayPresenter.present(new GatewayStatusSource(this).collect(), PairingProgress.current());
            String key = GatewayNotification.key(this, st);
            if (key.equals(noteKey)) return;
            noteKey = key;
            if (!destroyed) getSystemService(NotificationManager.class).notify(GatewayNotification.ID, GatewayNotification.build(this, st));
        } catch (RuntimeException e) {
            log.line("notification update failed: " + e);
        }
    }

    /** Undoes {@link #init}: no callback, listener, advertisement or hub link of this core is left. */
    private void letGo(String why) {
        GatewayCore c;
        ConnectivityManager.NetworkCallback lan, all;
        ProtectionMonitor pmon;
        synchronized (this) {
            c = core;
            lan = cb; cb = null;
            all = hubNet; hubNet = null;
            pmon = protections; protections = null;
        }
        if (lan != null) try { cm.unregisterNetworkCallback(lan); } catch (Exception ignored) {}
        if (all != null) try { cm.unregisterNetworkCallback(all); } catch (Exception ignored) {}
        if (c != null && c.hubLink != null) { c.hubLink.setListener(null); c.hubLink.stop(); }
        if (pmon != null) { ProtectionGate.NODE.setListener(null); pmon.stop(); }
        synchronized (this) {
            unbind(why);
            unbindDirect(why, false);
            if (nsd != null) nsd.stopDiscovery();
            nsd = null;
            core = null;
            linkHeadline = null;
            defaultNet = null;
            nets = new NetworkChoice();
        }
    }

    /** Sticky: Android restarts the service (with a null intent) if it kills it for memory. */
    @Override public int onStartCommand(Intent i, int f, int id) { return START_STICKY; }

    @Override public void onDestroy() {
        synchronized (this) { destroyed = true; }
        instance = null;
        notes.shutdownNow();
        starts.shutdownNow();
        try { unregisterReceiver(power); } catch (Exception ignored) {}
        letGo("service stopped");
        CoreHolder.release(); // the core keeps running while same-device apps are bound (LocalGatewayService)
        CoreHolder.swapStale(this); // for them, when a reload came too late for this service
        if (wl != null && wl.isHeld()) wl.release();
        status = "stopped";
        running = false;
        super.onDestroy();
    }

    @Override public IBinder onBind(Intent i) { return null; }
}
