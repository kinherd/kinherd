// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import java.net.Inet6Address;
import java.net.InetAddress;

/** Which client addresses may talk to the gateway: private LAN (RFC 1918, IPv6 ULA), link-local and loopback only. */
public final class NetworkPolicy {
    private NetworkPolicy() {}

    /** True for a literal private/link-local/loopback IP. Host names are refused (no DNS lookups). */
    public static boolean isPrivateAddress(String ip) {
        if (ip == null || ip.isEmpty() || !(ip.indexOf(':') >= 0 || ip.matches("[0-9.]+"))) return false;
        try {
            InetAddress a = InetAddress.getByName(ip);
            if (a.isSiteLocalAddress() || a.isLinkLocalAddress() || a.isLoopbackAddress()) return true;
            return a instanceof Inet6Address && (a.getAddress()[0] & 0xfe) == 0xfc; // fc00::/7 unique local
        } catch (Exception e) {
            return false;
        }
    }
}
