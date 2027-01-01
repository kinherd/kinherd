// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TrustedPublishers;

import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.AtomicMoveNotSupportedException;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.function.LongSupplier;
import java.util.function.Supplier;
import java.util.regex.Pattern;

import okhttp3.HttpUrl;
import okhttp3.Response;
import okhttp3.ResponseBody;

/**
 * Installs a model package from the hub ({@code GET {hub}/v1/packages/<id>/<version>/<file>} with the node token):
 * manifest.json first, whose publisher signature must verify against the trusted keys, then the model file
 * (checked against the signed {@code sha256}) and, for classifiers, the label list (checked against the signed
 * signed {@code output.labelsSha256} or its signed {@code files[]} entry; a label list covered by neither is refused).
 * Files come into {@code root/.part} first, named by their signed hash: a download that was cut goes on there where it
 * stopped, until the hub's version changes or nobody asked for a week. Once all are complete they move to a hidden
 * staging directory under {@code root}, are validated as a package there and then
 * move into {@code root/<id>/} in one rename (the previous version, if any, is moved aside first and deleted
 * after), so the registry never sees a half-written package. {@code root} is app-internal storage
 * ({@code files/models}): the NNAPI vendor driver cannot read FUSE-backed external storage, and the runners still
 * map the file instead of copying it.
 */
public final class PackageInstaller {
    public static final long MAX_MANIFEST = 64 * 1024, MAX_LABELS = 8L * 1024 * 1024, MAX_MODEL = 4L * 1024 * 1024 * 1024;
    /** Chat (GGUF) model files may be larger: an E4B-class model at Q4_0 is about 4.6 GB. Every other package keeps 4 GiB. */
    public static final long MAX_CHAT_MODEL = 8L * 1024 * 1024 * 1024;
    /** A chat package's LoRA adapter ({@code llm.lora}): a rank-16 adapter of a 4B model in f32 is well under 1 GiB. */
    public static final long MAX_LORA = 1L * 1024 * 1024 * 1024;
    /** A chat package's MTP drafter ({@code llm.mtp}): one head over the model's own hidden states, ~60 MB for E2B Q4_0. */
    public static final long MAX_MTP = 1L * 1024 * 1024 * 1024;

    /** The download cap of the model file of {@code m}. */
    public static long maxModelBytes(ModelManifest m) { return m.isChat() ? MAX_CHAT_MODEL : MAX_MODEL; }
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    /** Left free on the disk after a download: the system and the other apps need some. */
    static final long RESERVE = 256L * 1024 * 1024;
    private static final String PARTS = ".part";
    private static final long PART_MAX_AGE_MS = 7 * 24 * 3600_000L;

    /** The hub's HTTPS side. */
    public interface Hub {
        /** GET of an (encoded) path with the node token; with {@code from} &gt; 0 only the bytes from there on, if its ETag still is {@code etag}. */
        Response open(String path, long from, String etag) throws IOException;
    }

    private final Hub hub;
    private final File root;
    private final Supplier<TrustedPublishers> trusted;
    LongSupplier freeBytes; // tests set their own

    /** @param trusted the publisher keys now: asked before the download and again before the package goes live */
    public PackageInstaller(Hub hub, File root, Supplier<TrustedPublishers> trusted) {
        this.hub = hub; this.root = root; this.trusted = trusted; this.freeBytes = root::getUsableSpace;
    }

    /** The package is refused, or the hub does not have it: another try gives the same answer. */
    public static final class InstallException extends Exception {
        public InstallException(String msg) { super(msg); }
    }

    /** Not enough free space for the download now. */
    public static final class NoSpaceException extends IOException {
        public NoSpaceException(String msg) { super(msg); }
    }

    /** One file of a package, with its signed SHA-256. */
    private static final class Wanted {
        final String file, sha;
        final long max;
        Wanted(String file, String sha, long max) { this.file = file; this.sha = sha; this.max = max; }
    }

    /** What an install did. */
    public static final class Result {
        public final boolean changed;
        public final String note;
        Result(boolean changed, String note) { this.changed = changed; this.note = note; }
    }

    /** @throws IOException the hub could not be reached, failed (5xx) or the download was cut: worth another try, which goes on where this one stopped */
    public Result install(String id, String version) throws InstallException, IOException {
        recover(root); // before this install has anything a later clean-up could take for a leftover
        byte[] mfBytes = fetchSmall(id, version, ModelRegistry.MANIFEST, MAX_MANIFEST);
        String mfText = new String(mfBytes, StandardCharsets.UTF_8);
        Map<String, Object> doc;
        try { doc = CanonicalJson.parseObject(mfText); }
        catch (CanonicalJson.JsonException e) { throw new InstallException("manifest.json is not valid JSON: " + e.getMessage()); }
        verify(doc);
        ModelManifest m;
        try { m = ModelManifest.parse(mfText); } catch (ManifestException e) { throw new InstallException("manifest.json: " + e.getMessage()); }
        if (!m.id.equals(id) || !m.version.equals(version))
            throw new InstallException("manifest.json is " + m.id + " v" + m.version + ", expected " + id + " v" + version);

        File target = new File(root, id);
        if (sameInstalled(target, doc)) return new Result(false, id + " v" + version + " already installed");

        List<Wanted> files = new ArrayList<>();
        files.add(new Wanted(m.file, m.sha256, maxModelBytes(m)));
        if (m.output != null && m.output.labels != null) {
            String want = labelsSha(doc, m.output.labels);
            // The label list must be covered by the publisher signature, exactly as the hub requires on upload.
            if (want == null) throw new InstallException(m.output.labels + ": not covered by the signed manifest (needs output.labelsSha256 or a files[] entry)");
            files.add(new Wanted(m.output.labels, want, MAX_LABELS));
        }
        if (m.isChat() && m.llm.lora != null) files.add(new Wanted(m.llm.lora, m.llm.loraSha256, MAX_LORA)); // signed: its files[] entry
        if (m.isChat() && m.llm.mtp != null) files.add(new Wanted(m.llm.mtp, m.llm.mtpSha256, MAX_MTP)); // the same

        File staging = new File(root, ".staging-" + id + "-" + System.nanoTime());
        File dir = new File(staging, id);
        try {
            dropParts(id, files);
            for (Wanted w : files) download(id, version, w);
            if (!dir.mkdirs()) throw new IOException("cannot create " + dir);
            Files.write(new File(dir, ModelRegistry.MANIFEST).toPath(), mfBytes);
            for (Wanted w : files) move(part(id, w), new File(dir, w.file));
            writeStamp(dir, new File(dir, m.file), m.sha256);
            try { new ModelRegistry(new Sha256Verifier()).load(dir); } // the same checks the registry will run
            catch (ManifestException | PackageVerifier.VerificationException e) { throw new InstallException("package invalid: " + e.getMessage()); }
            verify(doc); // the key may have been revoked while the files came in
            swap(dir, target);
            return new Result(true, "installed " + id + " v" + version);
        } catch (InstallException e) {
            dropParts(id, List.of());
            throw e;
        } finally {
            deleteTree(staging);
            //noinspection ResultOfMethodCallIgnored
            new File(root, PARTS).delete(); // when empty
        }
    }

    private void verify(Map<String, Object> doc) throws InstallException {
        try { trusted.get().verify(doc); }
        catch (TrustedPublishers.SignatureException e) { throw new InstallException("manifest.json " + e.getMessage()); }
    }

    /** Roots already cleaned up in this process; guarded by the class. */
    private static final Set<String> RECOVERED = new HashSet<>();

    /**
     * Cleans up after an install that was interrupted (process killed): staging directories are deleted, and a
     * package moved aside ({@code .old-<id>-*}) is put back if the new one never arrived. Call before scanning. Only
     * the first call for {@code root} in a process does that: what is there later belongs to an install that runs.
     * Downloads nobody went on with for a week are deleted at every call.
     */
    public static synchronized void recover(File root) {
        if (root == null) return;
        File[] parts = new File(root, PARTS).listFiles();
        if (parts != null) for (File p : parts) if (p.lastModified() < System.currentTimeMillis() - PART_MAX_AGE_MS) //noinspection ResultOfMethodCallIgnored
            p.delete();
        if (!RECOVERED.add(root.getAbsolutePath())) return;
        File[] kids = root.listFiles(File::isDirectory);
        if (kids == null) return;
        for (File k : kids) {
            String n = k.getName();
            if (n.startsWith(".staging-")) deleteTree(k);
            else if (n.startsWith(".old-")) {
                String id = n.substring(5, Math.max(5, n.lastIndexOf('-')));
                File target = new File(root, id);
                if (!id.isEmpty() && !target.exists()) { try { move(k, target); } catch (IOException e) { deleteTree(k); } }
                else deleteTree(k);
            }
        }
    }

    /** True when {@code target} already holds exactly this signed manifest and its model file checks out. */
    private static boolean sameInstalled(File target, Map<String, Object> doc) {
        File mf = new File(target, ModelRegistry.MANIFEST);
        if (!mf.isFile()) return false;
        try {
            Map<String, Object> cur = CanonicalJson.parseObject(new String(Files.readAllBytes(mf.toPath()), StandardCharsets.UTF_8));
            if (!CanonicalJson.write(cur).equals(CanonicalJson.write(doc))) return false;
            new ModelRegistry(new Sha256Verifier()).load(target);
            return true;
        } catch (Exception e) {
            return false;
        }
    }

    /** Signed SHA-256 of the label file: {@code output.labelsSha256}, else the matching {@code files[]} entry; null if neither. */
    static String labelsSha(Map<String, Object> doc, String labelsName) {
        Object out = doc.get("output");
        if (out instanceof Map) {
            Object s = ((Map<?, ?>) out).get("labelsSha256");
            if (s instanceof String && HEX64.matcher((String) s).matches()) return (String) s;
        }
        Object files = doc.get("files");
        if (files instanceof List && labelsName != null) {
            for (Object f : (List<?>) files) {
                if (!(f instanceof Map)) continue;
                Map<?, ?> e = (Map<?, ?>) f;
                if (labelsName.equals(e.get("name")) && e.get("sha256") instanceof String && HEX64.matcher((String) e.get("sha256")).matches())
                    return (String) e.get("sha256");
            }
        }
        return null;
    }

    private static String path(String id, String version, String file) {
        return new HttpUrl.Builder().scheme("https").host("hub").addPathSegments("v1/packages").addPathSegment(id).addPathSegment(version)
                .addPathSegment(file).build().encodedPath();
    }

    /** The answer with a body to read: 200, or for {@code from} &gt; 0 also 206 and 416 (nothing from there on). */
    private Response get(String id, String version, String file, long from, String etag) throws InstallException, IOException {
        Response r;
        try { r = hub.open(path(id, version, file), from, etag); }
        catch (IOException e) { throw new IOException(file + ": download failed: " + e.getMessage(), e); }
        int code = r.code();
        if (code == 200 || from > 0 && (code == 206 || code == 416)) return r;
        r.close();
        if (code >= 500) throw new IOException(file + ": hub answered HTTP " + code);
        throw new InstallException(file + ": hub answered HTTP " + code + (code == 404 ? " (package not on the hub)" : code == 401 || code == 403 ? " (node token refused)" : ""));
    }

    private byte[] fetchSmall(String id, String version, String file, long max) throws InstallException, IOException {
        try (Response r = get(id, version, file, 0, null); ResponseBody body = r.body()) {
            if (body.contentLength() > max) throw new InstallException(file + ": larger than " + max + " bytes");
            byte[] buf = new byte[(int) Math.min(max + 1, 1 << 16)];
            java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
            try (InputStream in = body.byteStream()) {
                for (int n; (n = in.read(buf)) > 0; ) {
                    out.write(buf, 0, n);
                    if (out.size() > max) throw new InstallException(file + ": larger than " + max + " bytes");
                }
            }
            return out.toByteArray();
        }
    }

    private File part(String id, Wanted w) { return new File(new File(root, PARTS), id + "@" + w.sha); }

    /** Deletes the downloads of {@code id} other than {@code keep} (those of another version). */
    private void dropParts(String id, List<Wanted> keep) {
        File[] parts = new File(root, PARTS).listFiles((d, n) -> n.startsWith(id + "@"));
        if (parts == null) return;
        Set<File> kept = new HashSet<>();
        for (Wanted w : keep) kept.add(part(id, w));
        for (File p : parts) if (!kept.contains(p)) //noinspection ResultOfMethodCallIgnored
            p.delete();
    }

    /**
     * Completes {@code w} in its part file and checks it against the signed hash. What an earlier try left there is
     * kept and only the rest is asked for; the hub's ETag (when it is a SHA-256) tells a wrong file before its bytes do.
     */
    private void download(String id, String version, Wanted w) throws InstallException, IOException {
        File part = part(id, w), dir = part.getParentFile();
        if (!dir.isDirectory() && !dir.mkdirs()) throw new IOException("cannot create " + dir);
        //noinspection ResultOfMethodCallIgnored
        part.setLastModified(System.currentTimeMillis()); // in use: not a week old
        MessageDigest md = sha256();
        long have = 0;
        byte[] buf = new byte[1 << 16];
        if (part.isFile()) try (InputStream in = new FileInputStream(part)) {
            for (int n; (n = in.read(buf)) > 0; have += n) md.update(buf, 0, n);
        }
        if (have > 0 && digestSoFar(md).equals(w.sha)) return;
        boolean resumed = have > 0;
        try (Response r = get(id, version, w.file, have, w.sha); ResponseBody body = r.body()) {
            if (r.code() == 416 || r.code() == 206 && !r.header("Content-Range", "").startsWith("bytes " + have + "-")) {
                Files.delete(part.toPath()); // not the beginning of the hub's file: the next try starts over
                throw new IOException(w.file + ": the hub cannot go on at byte " + have);
            }
            String etag = etag(r.header("ETag"));
            if (etag != null && !etag.equals(w.sha))
                throw new InstallException(w.file + ": sha256 mismatch (signed " + abbrev(w.sha) + ", the hub's ETag " + abbrev(etag) + ")");
            if (r.code() == 200) { resumed = false; have = 0; md.reset(); }
            long rest = Math.max(0, body.contentLength());
            if (have + rest > w.max) throw new InstallException(w.file + ": larger than " + w.max + " bytes");
            if (freeBytes.getAsLong() < rest + RESERVE)
                throw new NoSpaceException(w.file + ": needs " + (rest + RESERVE) / 1_000_000 + " MB free, the device has " + freeBytes.getAsLong() / 1_000_000 + " MB");
            try (InputStream in = body.byteStream(); FileOutputStream out = new FileOutputStream(part, resumed)) {
                for (int n; (n = in.read(buf)) > 0; ) {
                    have += n;
                    if (have > w.max) throw new InstallException(w.file + ": larger than " + w.max + " bytes");
                    md.update(buf, 0, n);
                    out.write(buf, 0, n);
                }
                out.getFD().sync();
            }
        }
        String got = digestSoFar(md);
        if (got.equals(w.sha)) return;
        Files.delete(part.toPath());
        String why = w.file + ": sha256 mismatch (signed " + abbrev(w.sha) + ", downloaded " + abbrev(got) + ")";
        if (resumed) throw new IOException(why); // perhaps only what the earlier try left: the next one starts over
        throw new InstallException(why);
    }

    private static String digestSoFar(MessageDigest md) {
        try { return Hashing.hex(((MessageDigest) md.clone()).digest()); }
        catch (CloneNotSupportedException e) { throw new IllegalStateException(e); }
    }

    /** The SHA-256 inside an ETag ({@code "<hex>"}, {@code W/"<hex>"}, {@code sha256:<hex>}), or null. */
    static String etag(String h) {
        if (h == null) return null;
        String v = h.trim();
        if (v.startsWith("W/")) v = v.substring(2);
        v = v.replace("\"", "").toLowerCase(Locale.ROOT);
        if (v.startsWith("sha256:")) v = v.substring(7);
        return HEX64.matcher(v).matches() ? v : null;
    }

    private static void writeStamp(File dir, File model, String sha) {
        try { Files.write(new File(dir, Sha256Verifier.STAMP).toPath(), (sha + " " + model.length() + " " + model.lastModified()).getBytes(StandardCharsets.UTF_8)); }
        catch (IOException ignored) {} // the registry re-hashes once without it
    }

    /** Moves {@code dir} to {@code target}, replacing an existing package with one rename each way. */
    private static void swap(File dir, File target) throws IOException {
        File old = null;
        if (target.exists()) {
            old = new File(target.getParentFile(), ".old-" + target.getName() + "-" + System.nanoTime());
            move(target, old);
        }
        try {
            move(dir, target);
        } catch (IOException e) {
            if (old != null) try { move(old, target); } catch (IOException ignored) {}
            throw e;
        }
        if (old != null) deleteTree(old);
    }

    private static void move(File from, File to) throws IOException {
        try { Files.move(from.toPath(), to.toPath(), StandardCopyOption.ATOMIC_MOVE); }
        catch (AtomicMoveNotSupportedException e) { Files.move(from.toPath(), to.toPath()); }
    }

    static void deleteTree(File f) {
        if (f == null || !f.exists()) return;
        File[] kids = f.listFiles();
        if (kids != null) for (File k : kids) deleteTree(k);
        //noinspection ResultOfMethodCallIgnored
        f.delete();
    }

    private static MessageDigest sha256() {
        try { return MessageDigest.getInstance("SHA-256"); } catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
    }

    private static String abbrev(String h) { return h.length() > 12 ? h.substring(0, 12) + "…" : h; }
}
