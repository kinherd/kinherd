// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.trust.TestKeys;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

import mockwebserver3.Dispatcher;
import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;
import okio.Buffer;
import okio.ForwardingSource;
import okio.Okio;
import okio.Source;

/** Package download from a fake hub: signature and hash checks, ETags, atomic replacement, crash recovery. */
public class PackageInstallerTest {
    static final String TOKEN = "t".repeat(40);
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    final MockWebServer hub = new MockWebServer();
    final Map<String, byte[]> files = new HashMap<>();
    final Map<String, String> etags = new HashMap<>();
    final List<String> ranges = new java.util.concurrent.CopyOnWriteArrayList<>(); // "file bytes=from-" of each answer that went on there
    File root;
    volatile java.util.function.Consumer<String> onRequest = path -> {}; // called with each path before it is answered
    volatile dev.kinherd.app.trust.TrustedPublishers trusted = TestKeys.trusted();

    static final byte[] MODEL = "not really a tflite model, but bytes".getBytes(StandardCharsets.UTF_8);
    static final byte[] LABELS = "cat\ndog\n".getBytes(StandardCharsets.UTF_8);

    static String manifest(String version, byte[] model) throws Exception {
        return new JSONObject().put("schema", 1).put("id", "effnet").put("version", version).put("task", "image-classification")
                .put("file", "model.tflite").put("sha256", Hashing.sha256Hex(model)).put("runtime", "litert")
                .put("accelerators", new org.json.JSONArray().put("npu").put("cpu"))
                .put("input", new JSONObject("{\"kind\":\"image\",\"size\":224,\"preprocess\":\"center-crop\",\"layout\":\"NHWC\",\"dtype\":\"uint8\"}"))
                .put("output", new JSONObject().put("kind", "labels").put("labels", "labels.txt").put("labelsSha256", Hashing.sha256Hex(LABELS)))
                .put("memoryMB", 40).toString();
    }

    void publish(String version, String manifestJson, byte[] model, byte[] labels) {
        String p = "/v1/packages/effnet/" + version + "/";
        files.put(p + "manifest.json", manifestJson.getBytes(StandardCharsets.UTF_8));
        files.put(p + "model.tflite", model);
        files.put(p + "labels.txt", labels);
        for (String k : new String[]{"manifest.json", "model.tflite", "labels.txt"}) etags.put(p + k, Hashing.sha256Hex(files.get(p + k)));
    }

    @Before public void setUp() throws Exception {
        root = tmp.newFolder("models");
        hub.setDispatcher(new Dispatcher() {
            @Override public MockResponse dispatch(RecordedRequest r) {
                if (!("Bearer " + TOKEN).equals(r.getHeaders().get("Authorization"))) return new MockResponse.Builder().code(401).build();
                String path = r.getUrl().encodedPath();
                onRequest.accept(path);
                byte[] b = files.get(path);
                if (b == null) return new MockResponse.Builder().code(404).build();
                String tag = "\"" + etags.get(path) + "\"", range = r.getHeaders().get("Range");
                if (range == null || !tag.equals(r.getHeaders().get("If-Range")))
                    return new MockResponse.Builder().code(200).addHeader("ETag", tag).body(new Buffer().write(b)).build();
                int from = Integer.parseInt(range.substring("bytes=".length(), range.length() - 1));
                ranges.add(path.substring(path.lastIndexOf('/') + 1) + " " + range);
                if (from >= b.length) return new MockResponse.Builder().code(416).build();
                return new MockResponse.Builder().code(206).addHeader("ETag", tag).addHeader("Content-Range", "bytes " + from + "-" + (b.length - 1) + "/" + b.length)
                        .body(new Buffer().write(b, from, b.length - from)).build();
            }
        });
        hub.start();
    }

    @After public void tearDown() throws Exception { hub.close(); }

    PackageInstaller installer(String token) {
        return new PackageInstaller((path, from, etag) -> {
            if (path.endsWith(unreachable)) throw new IOException("connection reset");
            Request.Builder b = new Request.Builder().url(hub.url(path)).header("Authorization", "Bearer " + token);
            if (from > 0) b.header("Range", "bytes=" + from + "-").header("If-Range", "\"" + etag + "\"");
            Response r = new OkHttpClient().newCall(b.build()).execute();
            return path.endsWith(".tflite") && r.isSuccessful() ? counted(r) : r;
        }, root, () -> trusted);
    }

    String unreachable = "none"; // requests for this file fail
    int cutAfter = Integer.MAX_VALUE, modelBytes; // of the model file: where the connection breaks, and how much came over it

    /** {@code r} with a body that counts what is read and breaks after {@link #cutAfter} bytes. */
    private Response counted(Response r) {
        int limit = cutAfter;
        long length = r.body().contentLength();
        Source in = new ForwardingSource(r.body().source()) {
            int read;
            @Override public long read(Buffer sink, long n) throws IOException {
                if (read >= limit) throw new IOException("connection reset");
                long got = super.read(sink, Math.min(n, limit - read));
                if (got > 0) { read += got; modelBytes += got; }
                return got;
            }
        };
        return r.newBuilder().body(ResponseBody.create(Okio.buffer(in), null, length)).build();
    }

    /** What the last install left of the model file, or null. */
    private File modelPart() {
        File[] f = new File(root, ".part").listFiles();
        return f == null || f.length == 0 ? null : f[0];
    }

    private void expectCut(String version) throws Exception {
        try { installer(TOKEN).install("effnet", version); fail("installed"); }
        catch (IOException e) { assertTrue(e.getMessage(), e.getMessage().contains("connection reset")); }
    }

    static byte[] big(int seed) {
        byte[] b = new byte[1_000_000];
        new java.util.Random(seed).nextBytes(b);
        return b;
    }

    @Test public void aDownloadCutAtNinetyPercentGoesOnThere() throws Exception {
        byte[] model = big(1);
        publish("1", TestKeys.sign(manifest("1", model)), model, LABELS);
        cutAfter = 900_000;
        expectCut("1");
        assertFalse(new File(root, "effnet").exists());
        assertEquals(900_000, modelPart().length());
        PackageInstaller.recover(root); // the core restarts meanwhile
        cutAfter = Integer.MAX_VALUE;
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
        assertArrayEquals(model, Files.readAllBytes(new File(root, "effnet/model.tflite").toPath()));
        assertEquals(List.of("model.tflite bytes=900000-"), ranges);
        assertEquals(1_000_000, modelBytes); // every byte came once
        assertEquals(1, root.list().length);
    }

    @Test public void aCompleteFileIsKeptWhenTheNextOneIsCut() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        unreachable = "labels.txt";
        try { installer(TOKEN).install("effnet", "1"); fail("installed"); } catch (IOException expected) { }
        unreachable = "none";
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
        assertEquals(MODEL.length, modelBytes);
    }

    @Test public void aPartOfAnotherVersionOrAWeekOldIsDeleted() throws Exception {
        byte[] model = big(1), v2 = big(2);
        publish("1", TestKeys.sign(manifest("1", model)), model, LABELS);
        publish("2", TestKeys.sign(manifest("2", v2)), v2, LABELS);
        cutAfter = 900_000;
        expectCut("1");
        File one = modelPart();
        expectCut("2");
        assertFalse(one.exists());
        File two = modelPart();
        assertTrue(two.setLastModified(System.currentTimeMillis() - 6 * 24 * 3600_000L));
        PackageInstaller.recover(root);
        assertTrue(two.exists());
        assertTrue(two.setLastModified(System.currentTimeMillis() - 8 * 24 * 3600_000L));
        PackageInstaller.recover(root);
        assertFalse(two.exists());
    }

    /** A part file that does not fit the hub's file (damaged by a power cut) costs one more try, not the package. */
    @Test public void aDamagedPartStartsOver() throws Exception {
        byte[] model = big(1);
        publish("1", TestKeys.sign(manifest("1", model)), model, LABELS);
        cutAfter = 900_000;
        for (int size : new int[]{900_000, 1_000_000}) { // zeros at the end; and as long as the whole file
            expectCut("1");
            Files.write(modelPart().toPath(), new byte[size]);
            int limit = cutAfter;
            cutAfter = Integer.MAX_VALUE;
            try { installer(TOKEN).install("effnet", "1"); fail("installed"); }
            catch (IOException e) { assertTrue(e.getMessage(), e.getMessage().contains(size < 1_000_000 ? "sha256 mismatch" : "cannot go on")); }
            assertEquals(null, modelPart());
            cutAfter = limit;
        }
        cutAfter = Integer.MAX_VALUE;
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
    }

    @Test public void withoutFreeSpaceNothingIsDownloaded() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        PackageInstaller i = installer(TOKEN);
        i.freeBytes = () -> PackageInstaller.RESERVE + MODEL.length - 1;
        try { i.install("effnet", "1"); fail("installed"); } catch (PackageInstaller.NoSpaceException expected) { }
        assertEquals(0, modelBytes);
        i.freeBytes = () -> PackageInstaller.RESERVE + MODEL.length;
        assertTrue(i.install("effnet", "1").changed);
    }

    @Test public void aServerErrorIsWorthAnotherTryAndA404IsNot() throws Exception {
        try { installer(TOKEN).install("effnet", "9"); fail(); } catch (PackageInstaller.InstallException expected) { }
        PackageInstaller busy = new PackageInstaller((path, from, etag) -> new Response.Builder().request(new Request.Builder().url("https://hub" + path).build())
                .protocol(okhttp3.Protocol.HTTP_1_1).code(503).message("busy").body(ResponseBody.create("", null)).build(), root, () -> trusted);
        try { busy.install("effnet", "1"); fail(); } catch (IOException e) { assertTrue(e.getMessage(), e.getMessage().contains("503")); }
    }

    @Test public void installsSignedPackageAtomically() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        PackageInstaller.Result r = installer(TOKEN).install("effnet", "1");
        assertTrue(r.changed);
        File dir = new File(root, "effnet");
        assertArrayEquals(MODEL, Files.readAllBytes(new File(dir, "model.tflite").toPath()));
        assertArrayEquals(LABELS, Files.readAllBytes(new File(dir, "labels.txt").toPath()));
        assertTrue(new File(dir, Sha256Verifier.STAMP).isFile());
        String[] left = root.list();
        assertEquals(1, left.length); // no staging or old directories left behind
        ModelPackage pkg = new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(true, TestKeys.trusted()))).load(dir);
        assertEquals("effnet", pkg.id());
        assertEquals(java.util.List.of("cat", "dog"), pkg.labels());
        // same signed manifest again: nothing downloaded beyond the manifest
        int before = hub.getRequestCount();
        assertFalse(installer(TOKEN).install("effnet", "1").changed);
        assertEquals(before + 1, hub.getRequestCount());
    }

    @Test public void replacesAnOlderVersion() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        installer(TOKEN).install("effnet", "1");
        byte[] v2 = "version two".getBytes(StandardCharsets.UTF_8);
        publish("2", TestKeys.sign(manifest("2", v2)), v2, LABELS);
        assertTrue(installer(TOKEN).install("effnet", "2").changed);
        assertArrayEquals(v2, Files.readAllBytes(new File(root, "effnet/model.tflite").toPath()));
        assertEquals(1, root.list().length);
    }

    @Test public void refusesUnsignedTamperedOrCorruptPackages() throws Exception {
        publish("1", manifest("1", MODEL), MODEL, LABELS);
        expectFailure("not signed");
        publish("1", TestKeys.sign(manifest("1", MODEL)).replace("\"memoryMB\":40", "\"memoryMB\":4"), MODEL, LABELS);
        expectFailure("does not verify");
        publish("1", TestKeys.sign(manifest("1", MODEL)), "corrupted".getBytes(StandardCharsets.UTF_8), LABELS);
        etags.put("/v1/packages/effnet/1/model.tflite", Hashing.sha256Hex("corrupted".getBytes(StandardCharsets.UTF_8)));
        expectFailure("sha256 mismatch");
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, "cat\nwolf\n".getBytes(StandardCharsets.UTF_8));
        expectFailure("labels.txt");
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        etags.put("/v1/packages/effnet/1/model.tflite", "0".repeat(64));
        expectFailure("ETag");
        assertFalse(new File(root, "effnet").exists());
        assertEquals(0, root.list().length); // staging cleaned up every time
    }

    @Test public void labelsMustBeCoveredByTheSignature() throws Exception {
        // labels hash only in files[] (no output.labelsSha256): accepted, verified against that signed entry
        JSONObject viaFiles = new JSONObject(manifest("1", MODEL));
        viaFiles.getJSONObject("output").remove("labelsSha256");
        viaFiles.put("files", new org.json.JSONArray().put(new JSONObject().put("name", "labels.txt").put("sha256", Hashing.sha256Hex(LABELS))));
        publish("1", TestKeys.sign(viaFiles.toString()), MODEL, LABELS);
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
        // no signed hash for the labels at all: refused even though the hub's ETag matches the file
        JSONObject unsigned = new JSONObject(manifest("2", MODEL));
        unsigned.getJSONObject("output").remove("labelsSha256");
        publish("2", TestKeys.sign(unsigned.toString()), MODEL, LABELS);
        try {
            installer(TOKEN).install("effnet", "2");
            fail("labels without a signed hash must be refused");
        } catch (PackageInstaller.InstallException e) {
            assertTrue(e.getMessage(), e.getMessage().contains("not covered by the signed manifest"));
        }
    }

    @Test public void hubErrorsAreReported() throws Exception {
        try { installer(TOKEN).install("effnet", "9"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("404")); }
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        try { installer("x".repeat(40)).install("effnet", "1"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("token refused")); }
        publish("1", TestKeys.sign(manifest("2", MODEL)), MODEL, LABELS);
        try { installer(TOKEN).install("effnet", "1"); fail(); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage().contains("expected effnet v1")); }
    }

    @Test public void recoverRestoresAPackageMovedAsideAndDropsStaging() throws Exception {
        File old = new File(root, ".old-effnet-123");
        assertTrue(new File(old, "x").mkdirs());
        assertTrue(new File(root, ".staging-effnet-9/effnet").mkdirs());
        PackageInstaller.recover(root);
        assertTrue(new File(root, "effnet/x").isDirectory());
        assertEquals(1, root.list().length);
        assertEquals("ab".repeat(32), PackageInstaller.etag("W/\"" + "AB".repeat(32) + "\""));
        assertEquals(null, PackageInstaller.etag("\"v1\""));
    }

    /** A core that starts while a download runs (a trust update, a setting) must not take its files for leftovers. */
    @Test public void recoverLeavesARunningInstallAlone() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        onRequest = path -> { if (!path.endsWith("manifest.json")) PackageInstaller.recover(root); };
        assertTrue(installer(TOKEN).install("effnet", "1").changed);
        assertArrayEquals(MODEL, Files.readAllBytes(new File(root, "effnet/model.tflite").toPath()));
        // between the two renames of a replacement: the package moved aside stays where the install can put it back from
        File old = new File(root, ".old-effnet-5"), staging = new File(root, ".staging-effnet-5");
        assertTrue(old.mkdir() && staging.mkdir());
        PackageInstaller.recover(root);
        assertTrue(old.isDirectory() && staging.isDirectory());
    }

    @Test public void aKeyRevokedDuringTheDownloadRefusesThePackage() throws Exception {
        publish("1", TestKeys.sign(manifest("1", MODEL)), MODEL, LABELS);
        onRequest = path -> { if (path.endsWith("labels.txt")) trusted = dev.kinherd.app.trust.TrustedPublishers.NONE; };
        expectFailure("untrusted key");
        assertFalse(new File(root, "effnet").exists());
    }

    @Test public void installsAChatPackageWithItsLoraAdapter() throws Exception {
        byte[] gguf = "GGUF base".getBytes(StandardCharsets.UTF_8), lora = "GGUF adapter".getBytes(StandardCharsets.UTF_8);
        String mf = TestKeys.sign(new JSONObject().put("schema", 1).put("id", "chatlora").put("version", "1").put("task", "chat")
                .put("file", "base.gguf").put("sha256", Hashing.sha256Hex(gguf)).put("runtime", "llama.cpp")
                .put("accelerators", new org.json.JSONArray().put("cpu")).put("memoryMB", 3500)
                .put("files", new org.json.JSONArray().put(new JSONObject().put("name", "ad.gguf").put("sha256", Hashing.sha256Hex(lora))))
                .put("llm", new JSONObject().put("lora", "ad.gguf").put("loraScale", 0.75)).toString());
        String p = "/v1/packages/chatlora/1/";
        files.put(p + "manifest.json", mf.getBytes(StandardCharsets.UTF_8));
        files.put(p + "base.gguf", gguf);
        files.put(p + "ad.gguf", lora);
        for (String k : new String[]{"manifest.json", "base.gguf", "ad.gguf"}) etags.put(p + k, Hashing.sha256Hex(files.get(p + k)));
        assertTrue(installer(TOKEN).install("chatlora", "1").changed);
        File dir = new File(root, "chatlora");
        assertArrayEquals(lora, Files.readAllBytes(new File(dir, "ad.gguf").toPath()));
        ModelPackage pkg = new ModelRegistry(new Sha256Verifier()).load(dir);
        assertEquals(Hashing.sha256Hex(lora), pkg.manifest.llm.loraSha256);
        assertEquals(0.75f, pkg.manifest.llm.scale(), 0f);
        // a damaged adapter on disk: the registry refuses it, and installing the same version again downloads it again
        Files.write(new File(dir, "ad.gguf").toPath(), "GGUF damaged, longer".getBytes(StandardCharsets.UTF_8)); // another size: the stamp cannot match on mtime alone
        try { new ModelRegistry(new Sha256Verifier()).load(dir); fail("loaded a damaged adapter"); }
        catch (PackageVerifier.VerificationException e) { assertTrue(e.getMessage(), e.getMessage().contains("LoRA adapter ad.gguf: sha256 mismatch")); }
        assertTrue(installer(TOKEN).install("chatlora", "1").changed);
        assertArrayEquals(lora, Files.readAllBytes(new File(root, "chatlora/ad.gguf").toPath()));
        dir = new File(root, "chatlora");
        // the registry refuses the package once its adapter is gone
        assertTrue(new File(dir, "ad.gguf").delete());
        try { new ModelRegistry(new Sha256Verifier()).load(dir); fail("loaded without its adapter"); }
        catch (ManifestException e) { assertTrue(e.getMessage(), e.getMessage().contains("LoRA adapter file missing: ad.gguf")); }
        // a swapped adapter on the hub is refused (version 2, so it downloads again), and nothing is left behind
        String mf2 = mf.replace("\"version\":\"1\"", "\"version\":\"2\"");
        String p2 = "/v1/packages/chatlora/2/";
        files.put(p2 + "manifest.json", TestKeys.sign(new JSONObject(mf2).toString()).getBytes(StandardCharsets.UTF_8));
        files.put(p2 + "base.gguf", gguf);
        files.put(p2 + "ad.gguf", "GGUF other".getBytes(StandardCharsets.UTF_8));
        for (String k : new String[]{"manifest.json", "base.gguf", "ad.gguf"}) etags.put(p2 + k, Hashing.sha256Hex(files.get(p2 + k)));
        try { installer(TOKEN).install("chatlora", "2"); fail("installed a swapped adapter"); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage(), e.getMessage().contains("ad.gguf")); }
        assertEquals(1, root.list().length);
    }

    private void expectFailure(String why) throws IOException {
        try { installer(TOKEN).install("effnet", "1"); fail("installed"); }
        catch (PackageInstaller.InstallException e) { assertTrue(e.getMessage(), e.getMessage().contains(why)); }
    }
}
