// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import dev.kinherd.app.pair.DiscoveredHub;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/** What the pairing screen knows besides its text fields; {@link #save} and {@link #restore} carry it over a rotation. */
final class PairForm {
    /** The ways to pair, one button each. */
    enum Action { SCAN, CODE, DEVICE_CODE }

    /** A pairing is under way. */
    boolean busy;
    /** The network is being searched for hubs. */
    boolean searching;
    /** A hub found on the network whose full fingerprint the person confirmed; null: none. */
    DiscoveredHub chosen;
    /** The action that waits for the answer about notifications (whatever the answer, it goes ahead). */
    Action waiting;

    boolean canFind() { return !busy && !searching; }

    /** The confirmed hub, if the address field still shows its address. */
    DiscoveredHub hubAt(String address) { return chosen != null && chosen.pairUrl().equals(address) ? chosen : null; }

    Action takeWaiting() {
        Action a = waiting;
        waiting = null;
        return a;
    }

    /** The confirmed hub and the waiting action. Busy and searching are not kept: a new screen is told or starts afresh. */
    String save() {
        try {
            JSONObject o = new JSONObject();
            if (waiting != null) o.put("waiting", waiting.name());
            if (chosen != null) o.put("port", chosen.port).put("addrs", new JSONArray(chosen.addrs)).put("txt", new JSONObject().put("v", "1")
                    .put("fp", chosen.certSha256).put("name", chosen.name).put("pub", chosen.publicUrl).put("ver", chosen.version));
            return o.toString();
        } catch (JSONException e) {
            throw new IllegalStateException(e);
        }
    }

    /** The form from {@link #save}; the hub passes the same checks as when it was found. Anything unreadable: a new form. */
    static PairForm restore(String saved) {
        PairForm f = new PairForm();
        if (saved == null) return f;
        try {
            JSONObject o = new JSONObject(saved);
            if (o.has("waiting")) f.waiting = Action.valueOf(o.getString("waiting"));
            JSONObject t = o.optJSONObject("txt");
            if (t == null) return f;
            Map<String, String> txt = new HashMap<>();
            for (java.util.Iterator<String> k = t.keys(); k.hasNext(); ) { String key = k.next(); txt.put(key, t.getString(key)); }
            List<String> addrs = new ArrayList<>();
            JSONArray a = o.getJSONArray("addrs");
            for (int i = 0; i < a.length(); i++) addrs.add(a.getString(i));
            f.chosen = DiscoveredHub.parse(txt.get("name"), o.getInt("port"), addrs, txt);
            return f;
        } catch (JSONException | IllegalArgumentException e) {
            return new PairForm();
        }
    }
}
