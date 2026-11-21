// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

/**
 * A paired node's direct-connection state: the ticket verifier (keys from the hub's welcome), the usage batcher, the
 * listener port, and what the node currently advertises to the hub in hello / heartbeat:
 * {@code "direct": {"endpoints": ["https://<ip>:<port>"], "certSha256": "<64 hex>", "subnets": ["<net>/<prefix>"]}}
 * (null while the listener is not running, e.g. on mobile data). See docs/DIRECT.md.
 */
public final class DirectNode {
    public final int port;
    public final TicketVerifier tickets;
    public final DirectUsage usage;
    private volatile JSONObject advert;
    private volatile String error;

    public DirectNode(int port, TicketVerifier tickets, DirectUsage usage) {
        this.port = port; this.tickets = tickets; this.usage = usage;
    }

    /** The listener now serves on {@code ip} (prefix length {@code prefix}) with the certificate {@code certSha256}. */
    public void serving(String ip, int prefix, String certSha256) {
        try {
            advert = new JSONObject().put("endpoints", new JSONArray().put("https://" + ip + ":" + port)).put("certSha256", certSha256)
                    .put("subnets", new JSONArray().put(subnet(ip, Math.max(16, prefix)))); // the hub takes IPv4 /16 or longer
            error = null;
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** The listener stopped (no LAN, service stopping) or failed ({@code why} non-null). */
    public void stopped(String why) { advert = null; error = why; }

    /**
     * The {@code "direct"} object for hello / heartbeat; {@code {}} while not serving, which withdraws an earlier
     * advertisement (a heartbeat without {@code direct} would keep it on the hub).
     */
    public JSONObject advert() {
        JSONObject a = advert;
        return a == null ? new JSONObject() : a;
    }

    /** True while the listener runs and is advertised. */
    public boolean serving() { return advert != null; }

    public String error() { return error; }

    /** {@code 192.168.10.7}, 24 → {@code 192.168.10.0/24}. */
    public static String subnet(String ipv4, int prefix) {
        String[] p = ipv4.split("\\.");
        if (p.length != 4 || prefix < 0 || prefix > 32) throw new IllegalArgumentException("bad IPv4 / prefix: " + ipv4 + "/" + prefix);
        long a = 0;
        for (String s : p) a = (a << 8) | (Integer.parseInt(s) & 0xff);
        long mask = prefix == 0 ? 0 : (0xffffffffL << (32 - prefix)) & 0xffffffffL;
        a &= mask;
        return ((a >> 24) & 0xff) + "." + ((a >> 16) & 0xff) + "." + ((a >> 8) & 0xff) + "." + (a & 0xff) + "/" + prefix;
    }

    /** One status-screen line. */
    public String describe() {
        JSONObject a = advert;
        String keys = tickets.keyCount() == 0 ? "no ticket key from the hub yet" : tickets.keyCount() + " ticket key(s)";
        if (a == null) return "Direct connections: off" + (error == null ? " (no Wi-Fi or Ethernet)" : " (" + error + ")") + " · " + keys;
        return "Direct connections: " + a.optJSONArray("endpoints").optString(0) + " · " + keys
                + (usage.pending() > 0 ? " · " + usage.pending() + " usage item(s) to report" : "");
    }
}
