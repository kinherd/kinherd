// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

import dev.kinherd.app.security.NetworkPolicy;

import java.util.LinkedHashMap;
import java.util.Map;

/**
 * Tracks the device's LAN networks and picks the address to serve on: Ethernet before Wi-Fi (a wired TV is the more
 * stable link), and only private IPv4 addresses. Mobile data is never a candidate; the service only registers for
 * Wi-Fi and Ethernet, and this class ignores every other transport. Not thread-safe (the service synchronises).
 */
public final class NetworkChoice {
    /** LAN transport kinds, in order of preference. */
    public enum Transport { ETHERNET, WIFI }

    private static final class Net {
        Transport transport;
        String ipv4;
        int prefix = 24;
    }

    private final Map<Object, Net> nets = new LinkedHashMap<>();

    /** Records a network's transport (from onCapabilitiesChanged); null transport means "not a LAN transport". */
    public void transport(Object network, Transport t) {
        if (t == null) { nets.remove(network); return; }
        nets.computeIfAbsent(network, k -> new Net()).transport = t;
    }

    /** Records a network's IPv4 address (from onLinkPropertiesChanged); null when it has none. */
    public void address(Object network, String ipv4) { address(network, ipv4, 24); }

    /** As {@link #address(Object, String)}, with the address's prefix length (for the direct listener's subnet). */
    public void address(Object network, String ipv4, int prefix) {
        Net n = nets.computeIfAbsent(network, k -> new Net());
        n.ipv4 = ipv4;
        n.prefix = prefix;
    }

    /** Prefix length of {@link #best()} (24 when unknown), or -1 when there is no address. */
    public int bestPrefix() { Net n = bestNet(); return n == null ? -1 : n.prefix; }

    public void lost(Object network) { nets.remove(network); }

    /** The best address to bind to, or null when no LAN network has a private IPv4 address. */
    public String best() { Net n = bestNet(); return n == null ? null : n.ipv4; }

    /** The network object (as passed in) behind {@link #best()}, or null; node traffic is bound to it. */
    public Object bestNetwork() {
        Net b = bestNet();
        if (b == null) return null;
        for (Map.Entry<Object, Net> e : nets.entrySet()) if (e.getValue() == b) return e.getKey();
        return null;
    }

    /** Human label of the chosen transport ("Ethernet" / "Wi-Fi"), or null. */
    public String bestLabel() {
        Net n = bestNet();
        return n == null ? null : n.transport == Transport.ETHERNET ? "Ethernet" : "Wi-Fi";
    }

    private Net bestNet() {
        Net best = null;
        for (Net n : nets.values()) {
            if (n.transport == null || n.ipv4 == null || !NetworkPolicy.isPrivateAddress(n.ipv4)) continue;
            if (best == null || n.transport.ordinal() < best.transport.ordinal()) best = n;
        }
        return best;
    }
}
