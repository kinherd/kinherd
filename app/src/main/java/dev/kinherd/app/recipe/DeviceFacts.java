// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/** The device fingerprint a recipe is matched against: the hello's {@code device} object (docs/NODE_PROTOCOL.md). */
public final class DeviceFacts {
    public final String manufacturer, model, soc, os, osVersion;
    public final int sdkInt, ramMB;
    /** Supported ABIs, preferred first (Build.SUPPORTED_ABIS). */
    public final List<String> abis;

    public DeviceFacts(String manufacturer, String model, String soc, String os, String osVersion, int sdkInt, List<String> abis, int ramMB) {
        this.manufacturer = n(manufacturer); this.model = n(model); this.soc = n(soc); this.os = n(os); this.osVersion = n(osVersion);
        this.sdkInt = sdkInt; this.ramMB = ramMB;
        this.abis = abis == null ? Collections.emptyList() : Collections.unmodifiableList(new ArrayList<>(abis));
    }

    private static String n(String s) { return s == null ? "" : s; }

    /** From the hello / pairing {@code device} object; {@code abi} may be a string or a list. */
    public static DeviceFacts of(JSONObject d) {
        if (d == null) d = new JSONObject();
        List<String> abis = new ArrayList<>();
        JSONArray a = d.optJSONArray("abi");
        if (a != null) for (int i = 0; i < a.length(); i++) abis.add(a.optString(i));
        else if (!d.optString("abi", "").isEmpty()) abis.add(d.optString("abi"));
        return new DeviceFacts(d.optString("manufacturer", ""), d.optString("model", ""), d.optString("soc", ""), d.optString("os", ""),
                d.optString("osVersion", ""), d.optInt("sdkInt", 0), abis, d.optInt("ramMB", 0));
    }
}
