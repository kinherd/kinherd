// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Decides whether the app installed as {@code dev.kinherd.app} is the genuine gateway before the client binds to it
 * and hands it pixels (guards against package-name squatting). All three must hold:
 * <ol>
 *   <li>its signing certificate is the pinned one ({@code gatewaySigner} SHA-256), or, with no pin, it is signed by the
 *       same key as this app;</li>
 *   <li>the permission {@code dev.kinherd.app.permission.USE_GATEWAY} exists, is declared by that package and has base
 *       protection level {@code signature};</li>
 *   <li>this app holds that permission.</li>
 * </ol>
 * The facts come from {@link PackageFacts} (PackageManager on a device, fakes in JVM tests).
 */
final class GatewayVerifier {
    /** android.content.pm.PermissionInfo.PROTECTION_SIGNATURE */
    static final int PROTECTION_SIGNATURE = 2;
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    /** What the package manager says about the gateway package. */
    interface PackageFacts {
        boolean installed();

        /** True if the gateway package has a signing certificate with this SHA-256 (32 bytes). */
        boolean hasSigningCertificateSha256(byte[] sha256);

        /** True if the gateway package and the calling app are signed by the same certificate(s). */
        boolean sameSignerAsCaller();

        /** Package that declares the gateway permission, or null when the permission does not exist. */
        String permissionDeclaringPackage();

        /** Base protection level of the gateway permission (e.g. 2 = signature), or -1 when it does not exist. */
        int permissionBaseProtection();

        boolean permissionGranted();
    }

    private GatewayVerifier() {}

    /** Normalises a SHA-256 pin (colons and case ignored); throws for anything but 64 hex digits. */
    static String normalizePin(String sha256Hex) {
        String s = sha256Hex == null ? "" : sha256Hex.replace(":", "").trim().toLowerCase(Locale.ROOT);
        if (!HEX64.matcher(s).matches()) throw new IllegalArgumentException("gatewaySigner must be a SHA-256 (64 hex digits), got " + sha256Hex);
        return s;
    }

    /** Single-pin form of {@link #checkAny} ({@code pin} normalised hex or null). */
    static String check(PackageFacts f, String pin) {
        return checkAny(f, pin == null ? java.util.Collections.<String>emptyList() : java.util.Collections.singletonList(pin));
    }

    /**
     * Null when the gateway is genuine and usable, else the reason IPC is skipped. {@code pins} are normalised hex pins;
     * the gateway must carry ANY of them (e.g. a development key and the release key during a key change). Empty =
     * the gateway must be signed by the same key as this app.
     */
    static String checkAny(PackageFacts f, java.util.List<String> pins) {
        if (!f.installed()) return "gateway app not installed";
        if (pins != null && !pins.isEmpty()) {
            boolean ok = false;
            for (String pin : pins) if (f.hasSigningCertificateSha256(hex(pin))) { ok = true; break; }
            if (!ok)
                return "gateway app is not signed with a pinned certificate (gatewaySigner): not the genuine gateway, IPC skipped";
        } else if (!f.sameSignerAsCaller()) {
            return "gateway app is not signed with this app's key and no gatewaySigner pin is set: IPC skipped";
        }
        String decl = f.permissionDeclaringPackage();
        if (decl == null) return "permission " + IpcTransport.PERMISSION + " is not declared on this device: IPC skipped";
        if (!IpcTransport.PACKAGE.equals(decl))
            return "permission " + IpcTransport.PERMISSION + " is declared by " + decl + ", not the gateway: IPC skipped";
        if (f.permissionBaseProtection() != PROTECTION_SIGNATURE)
            return "permission " + IpcTransport.PERMISSION + " is not signature-protected: IPC skipped";
        if (!f.permissionGranted())
            return "permission " + IpcTransport.PERMISSION + " not granted (app not signed with the gateway's key, or installed before the gateway: reinstall it)";
        return null;
    }

    static byte[] hex(String h) {
        byte[] b = new byte[h.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(h.substring(2 * i, 2 * i + 2), 16);
        return b;
    }
}
