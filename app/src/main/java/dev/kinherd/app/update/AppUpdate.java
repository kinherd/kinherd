// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.update;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Pattern;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TrustedPublishers;

/**
 * The app's side of the hub's update channel (docs/UPDATES.md): the signed update manifest the hub serves at
 * {@code GET /updates/manifest.json} ({@code {"type":"update","schema":1,"channel","release","version",
 * "artifacts":[{"name","platform","kind","url","sha256","size","versionCode","buildType"}],"notes","signature"}}),
 * verified with the publisher keys this node already trusts (including applied trust updates), and the APK
 * download checked against it. Pure Java: the network and the system installer are the caller's.
 */
public final class AppUpdate {
    public static final String CHANNEL = "stable";

    /**
     * Whether an HTTP status from {@code GET /updates/manifest.json} means "this hub publishes no app updates" (a hub
     * or Kinherd Cloud without a release store answers 404): not an error, the app is simply updated elsewhere.
     */
    public static boolean noReleases(int httpStatus) { return httpStatus == 404; }
    /** Largest manifest read. */
    public static final int MAX_MANIFEST = 256 * 1024;
    /** Largest APK accepted. */
    public static final long MAX_APK = 512L * 1024 * 1024;
    private static final Pattern SHA = Pattern.compile("[0-9a-f]{64}");
    private static final Pattern NAME = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._-]{0,127}\\.apk");
    private static final Pattern RELEASE = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._+-]{0,63}");

    private AppUpdate() {}

    /** A refused manifest or download. */
    public static final class UpdateException extends Exception {
        public UpdateException(String msg) { super(msg); }
    }

    /** A newer APK this app may offer. */
    public static final class Offer {
        public final String release, version, notes, keyId, name, url, sha256;
        public final long size, versionCode;

        Offer(String release, String version, String notes, String keyId, String name, String url, String sha256, long size, long versionCode) {
            this.release = release; this.version = version; this.notes = notes; this.keyId = keyId; this.name = name; this.url = url;
            this.sha256 = sha256; this.size = size; this.versionCode = versionCode;
        }

        @Override public String toString() { return version + " (" + name + ", versionCode " + versionCode + ")"; }
    }

    /**
     * Verifies {@code json} and picks this build's APK: {@code platform} "android-" + {@code flavor}, kind apk, the
     * same build type (missing means release) and a versionCode above {@code currentVersionCode}.
     *
     * @return the offer, or null when the hub has nothing newer for this build
     * @throws UpdateException a manifest that is malformed, unsigned, signed by an untrusted key or tampered with
     */
    public static Offer check(String json, TrustedPublishers keys, String channel, String flavor, String buildType, long currentVersionCode)
            throws UpdateException {
        if (json == null || json.length() > MAX_MANIFEST) throw new UpdateException("update manifest missing or too large");
        Map<String, Object> doc;
        try { doc = CanonicalJson.parseObject(json); }
        catch (CanonicalJson.JsonException e) { throw new UpdateException("update manifest: " + e.getMessage()); }
        if (keys == null || keys.isEmpty()) throw new UpdateException("no trusted publisher key: updates cannot be verified");
        String keyId;
        try { keyId = keys.verify(doc); }
        catch (TrustedPublishers.SignatureException e) { throw new UpdateException("update manifest refused: " + e.getMessage()); }
        if (!"update".equals(doc.get("type")) || num(doc.get("schema")) != 1) throw new UpdateException("not an update manifest");
        String release = str(doc.get("release")), version = str(doc.get("version")), notes = str(doc.get("notes"));
        if (!RELEASE.matcher(release).matches()) throw new UpdateException("update manifest: bad release name");
        if (!channel.equals(doc.get("channel"))) throw new UpdateException("update manifest is for channel " + doc.get("channel") + ", not " + channel);
        if (!(doc.get("artifacts") instanceof List)) throw new UpdateException("update manifest: no artifacts");
        String platform = "android-" + flavor.toLowerCase(Locale.ROOT);
        String type = buildType == null || buildType.isEmpty() ? "release" : buildType;
        Offer best = null;
        for (Object o : (List<?>) doc.get("artifacts")) {
            if (!(o instanceof Map)) continue;
            Map<?, ?> a = (Map<?, ?>) o;
            if (!"apk".equals(a.get("kind")) || !platform.equals(a.get("platform"))) continue;
            String bt = a.get("buildType") instanceof String ? (String) a.get("buildType") : "release";
            if (!type.equals(bt)) continue;
            String name = str(a.get("name")), url = str(a.get("url")), sha = str(a.get("sha256"));
            long size = num(a.get("size")), code = num(a.get("versionCode"));
            if (!NAME.matcher(name).matches() || !SHA.matcher(sha).matches() || size <= 0 || size > MAX_APK || !url.equals("/downloads/" + release + "/" + name))
                throw new UpdateException("update manifest: bad apk entry " + name);
            if (code <= currentVersionCode) continue;
            if (best == null || code > best.versionCode) best = new Offer(release, version, notes, keyId, name, url, sha, size, code);
        }
        return best;
    }

    /**
     * Copies {@code in} to {@code dst} while hashing; the file is kept only when its size and sha256 are the
     * offer's (else it is deleted and an exception thrown). {@code progress} gets the bytes read so far.
     */
    public static void download(InputStream in, File dst, Offer o, java.util.function.LongConsumer progress) throws IOException, UpdateException {
        MessageDigest md;
        try { md = MessageDigest.getInstance("SHA-256"); } catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
        long n = 0;
        File part = new File(dst.getPath() + ".part");
        try (OutputStream out = new FileOutputStream(part)) {
            byte[] buf = new byte[64 * 1024];
            for (int r; (r = in.read(buf)) > 0; ) {
                n += r;
                if (n > o.size) break;
                md.update(buf, 0, r);
                out.write(buf, 0, r);
                if (progress != null) progress.accept(n);
            }
        }
        String got = hex(md.digest());
        if (n != o.size || !got.equals(o.sha256)) {
            //noinspection ResultOfMethodCallIgnored
            part.delete();
            throw new UpdateException(o.name + " does not match the signed manifest (" + n + " bytes, sha256 " + got.substring(0, 12) + "…); not installed");
        }
        if (!part.renameTo(dst)) throw new IOException("cannot move the download into place");
    }

    /** Re-hashes a downloaded APK right before it is handed to the installer. */
    public static boolean matches(File f, Offer o) {
        if (!f.isFile() || f.length() != o.size) return false;
        try (InputStream in = new java.io.FileInputStream(f)) {
            MessageDigest md = MessageDigest.getInstance("SHA-256");
            byte[] buf = new byte[64 * 1024];
            for (int r; (r = in.read(buf)) > 0; ) md.update(buf, 0, r);
            return hex(md.digest()).equals(o.sha256);
        } catch (IOException | NoSuchAlgorithmException e) {
            return false;
        }
    }

    private static String str(Object o) { return o instanceof String ? (String) o : ""; }

    private static long num(Object o) {
        if (o instanceof CanonicalJson.Num) {
            try { return Long.parseLong(o.toString()); } catch (NumberFormatException e) { return -1; }
        }
        if (o instanceof Number) return ((Number) o).longValue();
        return -1;
    }

    private static String hex(byte[] b) {
        StringBuilder s = new StringBuilder(b.length * 2);
        for (byte x : b) s.append(String.format(Locale.ROOT, "%02x", x & 0xff));
        return s.toString();
    }
}
