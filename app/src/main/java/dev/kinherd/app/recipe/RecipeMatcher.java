// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import java.util.Locale;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Re-checks on the node whether a recipe's {@code match} fits this device (the hub already filtered; the node does
 * not rely on that). Same rules as the hub's {@code recipe.Score}: every given field must match;
 * {@code manufacturer} and {@code model} are case-insensitive, with {@code * ? [..]} globs; each {@code soc} entry
 * matches when the device SoC contains it (case-insensitive) or glob-matches it, any entry suffices; {@code os}
 * constraints ({@code android} on the OS version, {@code sdk} on the API level, {@code linux} / {@code mac}) need
 * that OS family; {@code abi} matches when any listed ABI is among the device's supported ABIs; {@code minRamMB}
 * is a lower bound.
 */
public final class RecipeMatcher {
    private static final Pattern API = Pattern.compile("(?i)\\bAPI\\s*(\\d+)");
    private static final Pattern ANDROID = Pattern.compile("(?i)android\\s*([0-9][0-9.]*)");
    private static final Pattern VER = Pattern.compile("[0-9]+(\\.[0-9]+)*");

    private RecipeMatcher() {}

    /** Null when {@code r} matches {@code d}, otherwise why not (e.g. {@code "model: wants Pixel*, device is SM-X"}). */
    public static String mismatch(Recipe r, DeviceFacts d) {
        String fam = family(d);
        if (!fam.isEmpty() && !fam.equals(r.adapter)) return "adapter " + r.adapter + " (this node is " + fam + ")";
        Recipe.Match m = r.match;
        if (m.manufacturer != null && !glob(m.manufacturer, d.manufacturer)) return "manufacturer: wants " + m.manufacturer + ", device is " + d.manufacturer;
        if (m.model != null && !glob(m.model, d.model)) return "model: wants " + m.model + ", device is " + d.model;
        if (!m.soc.isEmpty()) {
            String soc = d.soc.toLowerCase(Locale.ROOT);
            boolean ok = false;
            for (String s : m.soc) {
                String x = s.trim().toLowerCase(Locale.ROOT);
                if (!x.isEmpty() && !soc.isEmpty() && (soc.contains(x) || glob(x, soc))) ok = true;
            }
            if (!ok) return "soc: wants one of " + m.soc + ", device is " + d.soc;
        }
        for (Map.Entry<String, String> e : m.os.entrySet()) {
            String key = e.getKey(), want = "sdk".equals(key) ? "android" : key;
            String have = "sdk".equals(key) ? String.valueOf(sdk(d)) : osVersion(d);
            if (!want.equals(fam)) return "os." + key + ": device OS is " + (fam.isEmpty() ? "unknown" : fam);
            VersionConstraint c;
            try { c = VersionConstraint.parse(e.getValue()); } catch (IllegalArgumentException x) { return "os." + key + ": " + x.getMessage(); }
            if (!c.allows(have)) return "os." + key + ": wants " + e.getValue() + ", device has " + (have.isEmpty() ? "?" : have);
        }
        if (!m.abi.isEmpty()) {
            boolean ok = false;
            for (String want : m.abi) for (String have : d.abis) if (want.trim().equalsIgnoreCase(have.trim())) ok = true;
            if (!ok) return "abi: wants one of " + m.abi + ", device supports " + d.abis;
        }
        if (m.minRamMB > 0 && d.ramMB < m.minRamMB) return "minRamMB: wants " + m.minRamMB + ", device has " + d.ramMB;
        return null;
    }

    public static boolean matches(Recipe r, DeviceFacts d) { return mismatch(r, d) == null; }

    static String family(DeviceFacts d) {
        String o = d.os.toLowerCase(Locale.ROOT);
        if (d.sdkInt > 0 || o.contains("android") || o.contains("google tv")) return "android";
        if (o.contains("mac") || o.contains("darwin")) return "mac";
        if (o.contains("linux")) return "linux";
        return "";
    }

    static String osVersion(DeviceFacts d) {
        if (!d.osVersion.isEmpty()) return d.osVersion;
        Matcher m = ANDROID.matcher(d.os);
        if (m.find()) return m.group(1);
        Matcher v = VER.matcher(API.matcher(d.os).replaceAll(""));
        return v.find() ? v.group() : "";
    }

    static int sdk(DeviceFacts d) {
        if (d.sdkInt > 0) return d.sdkInt;
        Matcher m = API.matcher(d.os);
        return m.find() ? Integer.parseInt(m.group(1)) : 0;
    }

    /** Case-insensitive glob ({@code *}, {@code ?}, {@code [..]}); without glob characters, plain equality. */
    static boolean glob(String pattern, String s) {
        String p = pattern.trim().toLowerCase(Locale.ROOT), v = s == null ? "" : s.trim().toLowerCase(Locale.ROOT);
        if (p.indexOf('*') < 0 && p.indexOf('?') < 0 && p.indexOf('[') < 0) return p.equals(v);
        StringBuilder re = new StringBuilder();
        for (int i = 0; i < p.length(); i++) {
            char c = p.charAt(i);
            if (c == '*') re.append(".*");
            else if (c == '?') re.append('.');
            else if (c == '[') {
                int j = p.indexOf(']', i + 1);
                if (j < 0) return false;
                String cls = p.substring(i + 1, j);
                boolean negate = cls.startsWith("^") || cls.startsWith("!");
                if (negate) cls = cls.substring(1);
                re.append('[').append(negate ? "^" : "");
                for (char x : cls.toCharArray()) re.append(x == '-' || Character.isLetterOrDigit(x) ? String.valueOf(x) : "\\" + x);
                re.append(']');
                i = j;
            } else re.append(Pattern.quote(String.valueOf(c)));
        }
        try { return Pattern.matches(re.toString(), v); } catch (RuntimeException e) { return false; }
    }
}
