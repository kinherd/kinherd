// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.net.nsd.NsdManager;
import android.net.nsd.NsdServiceInfo;
import android.os.Build;
import android.util.Log;

import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.pair.DiscoveredHub;

import java.net.InetAddress;
import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.function.Consumer;

/**
 * Finds hubs on the LAN with {@link NsdManager} ({@code _aigw._tcp}): for the pairing screen ("Find hub on this
 * network") and for {@link HubLink} when its remembered LAN list is stale. NSD runs in the system's mDNS daemon, so
 * no multicast lock or extra permission is needed (NEARBY_WIFI_DEVICES is not required for NSD). Answers go through
 * {@link DiscoveredHub#parse}; nothing found here is trusted by itself (see there).
 */
public final class NsdHubDiscovery implements DiscoveredHub.Browser {
    static final String TAG = "aigw-mdns";
    private static final ScheduledExecutorService TIMER = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "mdns-browse"); t.setDaemon(true); return t;
    });

    private final NsdManager nsd;
    private final GatewayLog log;

    public NsdHubDiscovery(Context ctx, GatewayLog log) {
        this.nsd = ctx.getApplicationContext().getSystemService(NsdManager.class);
        this.log = log;
    }

    /** For {@link HubLink#setDiscovery}: every discovered hub's LAN endpoints with its certificate (the link filters by pin). */
    public HubLink.Discovery forLink(long timeoutMs) {
        return done -> browse(timeoutMs, hubs -> {
            List<NodeProtocol.LanEndpoint> out = new ArrayList<>();
            for (DiscoveredHub h : hubs) for (String u : h.lanUrls()) out.add(new NodeProtocol.LanEndpoint(u, h.certSha256));
            done.accept(out);
        });
    }

    @SuppressWarnings("deprecation") // resolveService: the API available down to minSdk 30
    @Override public void browse(long timeoutMs, Consumer<List<DiscoveredHub>> done) {
        List<DiscoveredHub> found = new ArrayList<>();
        ArrayDeque<NsdServiceInfo> queue = new ArrayDeque<>();
        AtomicBoolean finished = new AtomicBoolean(), resolving = new AtomicBoolean();
        Object lock = new Object();
        NsdManager.DiscoveryListener[] holder = new NsdManager.DiscoveryListener[1];
        Runnable next = new Runnable() {
            @Override public void run() {
                NsdServiceInfo i;
                synchronized (lock) {
                    if (finished.get() || queue.isEmpty() || !resolving.compareAndSet(false, true)) return;
                    i = queue.poll();
                }
                Runnable self = this;
                try {
                    nsd.resolveService(i, new NsdManager.ResolveListener() {
                        @Override public void onResolveFailed(NsdServiceInfo s, int err) { resolving.set(false); self.run(); }
                        @Override public void onServiceResolved(NsdServiceInfo s) {
                            DiscoveredHub h = DiscoveredHub.parse(s.getServiceName(), s.getPort(), addrs(s), txt(s.getAttributes()));
                            synchronized (lock) { if (h != null && !contains(found, h)) found.add(h); }
                            resolving.set(false);
                            self.run();
                        }
                    });
                } catch (RuntimeException e) { resolving.set(false); }
            }
        };
        Runnable finish = () -> {
            if (!finished.compareAndSet(false, true)) return;
            try { if (holder[0] != null) nsd.stopServiceDiscovery(holder[0]); } catch (RuntimeException ignored) {}
            List<DiscoveredHub> out;
            synchronized (lock) { out = new ArrayList<>(found); }
            Log.i(TAG, "discovery of " + DiscoveredHub.SERVICE_TYPE + " done: " + out.size() + " hub(s) " + out);
            if (log != null) log.line("mDNS: " + out.size() + " hub(s) on this network");
            done.accept(out);
        };
        holder[0] = new NsdManager.DiscoveryListener() {
            @Override public void onDiscoveryStarted(String t) { Log.i(TAG, "discovery of " + t + " started"); }
            @Override public void onDiscoveryStopped(String t) {}
            @Override public void onStartDiscoveryFailed(String t, int err) { Log.w(TAG, "discovery failed: " + err); finish.run(); }
            @Override public void onStopDiscoveryFailed(String t, int err) {}
            @Override public void onServiceFound(NsdServiceInfo i) {
                Log.i(TAG, "found " + i.getServiceName());
                synchronized (lock) { if (queue.size() < 16) queue.add(i); }
                next.run();
            }
            @Override public void onServiceLost(NsdServiceInfo i) {}
        };
        try { nsd.discoverServices(DiscoveredHub.SERVICE_TYPE, NsdManager.PROTOCOL_DNS_SD, holder[0]); }
        catch (RuntimeException e) { Log.w(TAG, "discovery failed: " + e); holder[0] = null; finish.run(); return; }
        TIMER.schedule(finish, timeoutMs, TimeUnit.MILLISECONDS);
    }

    private static boolean contains(List<DiscoveredHub> l, DiscoveredHub h) {
        for (DiscoveredHub x : l) if (x.certSha256.equals(h.certSha256) && x.port == h.port) return true;
        return false;
    }

    private static List<String> addrs(NsdServiceInfo s) {
        List<String> out = new ArrayList<>();
        if (Build.VERSION.SDK_INT >= 34) { for (InetAddress a : s.getHostAddresses()) out.add(a.getHostAddress()); }
        else if (s.getHost() != null) out.add(s.getHost().getHostAddress());
        return out;
    }

    private static Map<String, String> txt(Map<String, byte[]> a) {
        Map<String, String> out = new HashMap<>();
        if (a != null) for (Map.Entry<String, byte[]> e : a.entrySet())
            if (e.getValue() != null) out.put(e.getKey(), new String(e.getValue(), StandardCharsets.UTF_8));
        return out;
    }
}
