// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Files someone with adb (or root) access drops into the app's external files dir
 * ({@code /sdcard/Android/data/dev.kinherd.app/files/}, which other apps cannot write on Android 11+). Being able
 * to write there is the authorization:
 * <ul>
 *   <li>{@value #REQUEST}: a pairing payload ({@code {"v":1,"hub","code"}}; without {@code code} the node uses the
 *       hub's device authorization flow). On a device with a screen it still asks for confirmation; headless it
 *       pairs directly. Optional extras honoured only from this file: {@code trustedPublishers},
 *       {@code autoApplyRecipes}, {@code headless}.</li>
 *   <li>{@value #RESET}: forget the pairing (token, hub pin, hub link) on the next app start.</li>
 * </ul>
 * Each file is deleted when it is taken (whatever the outcome), so it acts once.
 *
 * <p>Trust boundary: from Android 11 (API 30) the platform stops other apps from writing another app's
 * {@code Android/data} directory, so only adb (the shell user), root or this app can create these files. Below
 * API 30 any app with storage permission could, so provisioning files are refused there ({@link #supported}) even
 * though minSdk is 30 today. A reset file never acts alone: on a device with a screen the user confirms it, on a
 * headless device it is honoured only together with a valid pairing request ({@link #resetAction}), so a stray
 * file cannot orphan a node.
 */
public final class ProvisioningFiles {
    /** First API level where other apps cannot write this app's external files dir. */
    public static final int MIN_SDK = 30;

    /** What to do about a {@value #RESET} file. */
    public enum ResetAction { NONE, ASK_ON_SCREEN, RESET_THEN_PAIR, IGNORE }

    /** Whether provisioning files are accepted at all on this API level. */
    public static boolean supported(int sdkInt) { return sdkInt >= MIN_SDK; }

    /**
     * @param headless       no screen to confirm on
     * @param resetPresent   a {@value #RESET} file exists
     * @param validRequest   a parseable {@value #REQUEST} exists next to it
     */
    public static ResetAction resetAction(boolean headless, boolean resetPresent, boolean validRequest) {
        if (!resetPresent) return ResetAction.NONE;
        if (!headless) return ResetAction.ASK_ON_SCREEN;
        return validRequest ? ResetAction.RESET_THEN_PAIR : ResetAction.IGNORE;
    }

    public static boolean hasReset(File dir) { return dir != null && new File(dir, RESET).exists(); }
    public static final String REQUEST = "pairing-request.json", RESET = "pairing-reset", STATUS = "pairing-status.json";
    private static final long MAX = 16 * 1024;

    private ProvisioningFiles() {}

    /** Whether a pairing request is waiting (without taking it). */
    public static boolean hasRequest(File dir) { return dir != null && new File(dir, REQUEST).isFile(); }

    /** Reads the pairing request without taking it (to decide whether to ask first); null when there is none. */
    public static PairingPayload peekRequest(File dir) throws IOException {
        File f = dir == null ? null : new File(dir, REQUEST);
        if (f == null || !f.isFile()) return null;
        if (f.length() > MAX) { //noinspection ResultOfMethodCallIgnored
            f.delete(); throw new IOException(REQUEST + " is larger than 16 KB"); }
        try { return PairingPayload.parse(new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8)); }
        catch (IllegalArgumentException e) { //noinspection ResultOfMethodCallIgnored
            f.delete(); throw new IOException(REQUEST + ": " + e.getMessage()); }
    }

    /** Reads and deletes the pairing request; null when there is none. */
    public static PairingPayload takeRequest(File dir) throws IOException {
        File f = dir == null ? null : new File(dir, REQUEST);
        if (f == null || !f.isFile()) return null;
        try {
            if (f.length() > MAX) throw new IOException(REQUEST + " is larger than 16 KB");
            return PairingPayload.parse(new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8));
        } finally {
            //noinspection ResultOfMethodCallIgnored
            f.delete();
        }
    }

    /** True (and deletes the file) when a reset was requested. */
    public static boolean takeReset(File dir) {
        File f = dir == null ? null : new File(dir, RESET);
        return f != null && f.exists() && f.delete();
    }

    /** Writes {@value #STATUS} (pairing state for headless devices; read it with adb). */
    public static void writeStatus(File dir, String json) {
        if (dir == null) return;
        try { Files.write(new File(dir, STATUS).toPath(), json.getBytes(StandardCharsets.UTF_8)); } catch (IOException ignored) {}
    }
}
