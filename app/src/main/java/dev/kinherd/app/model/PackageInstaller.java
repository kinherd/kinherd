// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TrustedPublishers;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.AtomicMoveNotSupportedException;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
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
 * Everything lands in a hidden staging directory under {@code root}, is validated as a package there and is then
 * moved into {@code root/<id>/} in one rename (the previous version, if any, is moved aside first and deleted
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

    /** The hub's HTTPS side: GET of an (encoded) path with the node token. */
    public interface Hub { Response open(String path) throws IOException; }

    private final Hub hub;
    private final File root;
    private final Supplier<TrustedPublishers> trusted;

    /** @param trusted the publisher keys now: asked before the download and again before the package goes live */
    public PackageInstaller(Hub hub, File root, Supplier<TrustedPublishers> trusted) { this.hub = hub; this.root = root; this.trusted = trusted; }

    public static final class InstallException extends Exception {
        public InstallException(String msg) { super(msg); }
    }

    /** What an install did. */
    public static final class Result {
        public final boolean changed;
        public final String note;
        Result(boolean changed, String note) { this.changed = changed; this.note = note; }
    }

    public Result install(String id, String version) throws InstallException {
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

        if (!root.isDirectory() && !root.mkdirs()) throw new InstallException("cannot create " + root);
        File staging = new File(root, ".staging-" + id + "-" + System.nanoTime());
        File dir = new File(staging, id);
        try {
            if (!dir.mkdirs()) throw new InstallException("cannot create " + dir);
            Files.write(new File(dir, ModelRegistry.MANIFEST).toPath(), mfBytes);
            String got = download(id, version, m.file, new File(dir, m.file), maxModelBytes(m), m.sha256);
            if (!got.equals(m.sha256)) throw new InstallException(m.file + ": sha256 mismatch (manifest " + abbrev(m.sha256) + ", downloaded " + abbrev(got) + ")");
            if (m.output != null && m.output.labels != null) {
                String want = labelsSha(doc, m.output.labels);
                // The label list must be covered by the publisher signature, exactly as the hub requires on upload.
                if (want == null) throw new InstallException(m.output.labels + ": not covered by the signed manifest (needs output.labelsSha256 or a files[] entry)");
                String gotLabels = download(id, version, m.output.labels, new File(dir, m.output.labels), MAX_LABELS, want);
                if (!gotLabels.equals(want)) throw new InstallException(m.output.labels + ": sha256 mismatch (manifest " + abbrev(want) + ", downloaded " + abbrev(gotLabels) + ")");
            }
            if (m.isChat() && m.llm.lora != null) { // its signed hash is the files[] entry (ModelManifest checks it is there)
                String gotLora = download(id, version, m.llm.lora, new File(dir, m.llm.lora), MAX_LORA, m.llm.loraSha256);
                if (!gotLora.equals(m.llm.loraSha256)) throw new InstallException(m.llm.lora + ": sha256 mismatch (manifest " + abbrev(m.llm.loraSha256) + ", downloaded " + abbrev(gotLora) + ")");
            }
            if (m.isChat() && m.llm.mtp != null) { // signed the same way: its files[] entry
                String gotMtp = download(id, version, m.llm.mtp, new File(dir, m.llm.mtp), MAX_MTP, m.llm.mtpSha256);
                if (!gotMtp.equals(m.llm.mtpSha256)) throw new InstallException(m.llm.mtp + ": sha256 mismatch (manifest " + abbrev(m.llm.mtpSha256) + ", downloaded " + abbrev(gotMtp) + ")");
            }
            File model = new File(dir, m.file);
            writeStamp(dir, model, got);
            try { new ModelRegistry(new Sha256Verifier()).load(dir); } // the same checks the registry will run
            catch (ManifestException | PackageVerifier.VerificationException | IOException e) { throw new InstallException("package invalid: " + e.getMessage()); }
            verify(doc); // the key may have been revoked while the files came in
            swap(dir, target);
            return new Result(true, "installed " + id + " v" + version);
        } catch (IOException e) {
            throw new InstallException(id + " v" + version + ": " + e.getMessage());
        } finally {
            deleteTree(staging);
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
     * the first call for {@code root} in a process does anything: what is there later belongs to an install that runs.
     */
    public static synchronized void recover(File root) {
        if (root == null || !RECOVERED.add(root.getAbsolutePath())) return;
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

    private Response get(String id, String version, String file) throws InstallException {
        Response r;
        try { r = hub.open(path(id, version, file)); }
        catch (IOException e) { throw new InstallException(file + ": download failed: " + e.getMessage()); }
        if (r.code() != 200) {
            int code = r.code();
            r.close();
            throw new InstallException(file + ": hub answered HTTP " + code + (code == 404 ? " (package not on the hub)" : code == 401 || code == 403 ? " (node token refused)" : ""));
        }
        return r;
    }

    private byte[] fetchSmall(String id, String version, String file, long max) throws InstallException {
        try (Response r = get(id, version, file); ResponseBody body = r.body()) {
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
        } catch (IOException e) {
            throw new InstallException(file + ": download failed: " + e.getMessage());
        }
    }

    /**
     * Streams {@code file} to {@code dest}, hashing on the way. Checks the hub's ETag (when it is a SHA-256) and
     * {@code wantSha} (when given); for a file without a signed hash the ETag is required. Returns the SHA-256.
     */
    private String download(String id, String version, String file, File dest, long max, String wantSha) throws InstallException, IOException {
        MessageDigest md = sha256();
        String etag;
        try (Response r = get(id, version, file); ResponseBody body = r.body(); InputStream in = body.byteStream();
             OutputStream out = new FileOutputStream(dest)) {
            etag = etag(r.header("ETag"));
            if (body.contentLength() > max) throw new InstallException(file + ": larger than " + max + " bytes");
            byte[] buf = new byte[1 << 16];
            long total = 0;
            for (int n; (n = in.read(buf)) > 0; ) {
                total += n;
                if (total > max) throw new InstallException(file + ": larger than " + max + " bytes");
                md.update(buf, 0, n);
                out.write(buf, 0, n);
            }
            out.flush();
            ((FileOutputStream) out).getFD().sync();
        }
        String got = Hashing.hex(md.digest());
        if (etag != null && !etag.equals(got)) throw new InstallException(file + ": does not match the hub's ETag (" + abbrev(etag) + " vs " + abbrev(got) + ")");
        if (wantSha != null && !wantSha.equals(got)) throw new InstallException(file + ": sha256 mismatch (signed " + abbrev(wantSha) + ", downloaded " + abbrev(got) + ")");
        if (wantSha == null && etag == null) throw new InstallException(file + ": no checksum (neither a signed hash nor an ETag from the hub)");
        return got;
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
