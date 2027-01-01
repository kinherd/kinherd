// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import android.os.Build;
import android.os.ParcelFileDescriptor;

import dev.kinherd.app.model.CpuMask;

import java.io.Closeable;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Arrays;

/**
 * llama.cpp chat engine in this process (litert2 flavor, arm64-v8a, CPU backend): one pinned GGUF, one context, one
 * request at a time. No network listener and no separate binary: {@link #complete} takes the OpenAI chat completion
 * body the hub relays ({@link ChatRequest#engineBody}) and returns the {@code chat.completion} JSON, optionally
 * streaming {@code chat.completion.chunk} objects to a {@link ChunkSink} while it generates.
 *
 * <p>{@link #open} refuses a file whose SHA-256 is not the pin before llama.cpp reads it, and loads it through the same
 * open descriptor it hashed ({@code /proc/self/fd/N}), so a file swapped at the path after the check is never loaded.
 * An optional LoRA {@link Adapter} and an optional MTP {@link Drafter} are pinned and loaded the same way.
 */
public final class LlamaEngine implements Closeable {
    /** Receives one {@code chat.completion.chunk} (JSON text); returning false cancels the request. */
    public interface ChunkSink { boolean onChunk(String chunkJson); }

    /**
     * The engine's settings: the only knobs a recipe may set (the Android counterpart of the Linux node's args
     * allowlist, docs/LLM.md "Extra arguments"). Defaults: 4096 context, 4 threads (the big cores), q8_0 KV cache.
     */
    public static final class Config {
        public final int contextSize, threads, batch, maxTokens;
        public final String kvType;
        /** CPUs the engine's threads run on ({@code "4-7"}, {@code "6,7"}), or null: the scheduler decides. */
        public final String cpuMask;
        /** Layers offloaded to the GPU (0: CPU only); more than 0 needs an engine built with a GPU backend. */
        public final int gpuLayers;

        public Config(int contextSize, int threads, int batch, String kvType, int maxTokens) { this(contextSize, threads, batch, kvType, maxTokens, null); }

        public Config(int contextSize, int threads, int batch, String kvType, int maxTokens, String cpuMask) {
            this(contextSize, threads, batch, kvType, maxTokens, cpuMask, 0);
        }

        public Config(int contextSize, int threads, int batch, String kvType, int maxTokens, String cpuMask, int gpuLayers) {
            this.contextSize = contextSize; this.threads = threads; this.batch = batch; this.kvType = kvType; this.maxTokens = maxTokens;
            this.cpuMask = cpuMask; this.gpuLayers = gpuLayers;
        }

        public static Config defaults() { return new Config(4096, dev.kinherd.app.model.ModelManifest.Llm.DEFAULT_THREADS, 512, "q8_0", 4096); }

        void validate() throws LlamaException {
            String err = contextSize < 256 || contextSize > 32768 ? "contextSize must be 256..32768"
                    : threads < 1 || threads > 8 ? "threads must be 1..8"
                    : batch < 32 || batch > 2048 ? "batch must be 32..2048"
                    : !"q8_0".equals(kvType) && !"f16".equals(kvType) ? "kvType must be q8_0 or f16"
                    : maxTokens < 1 || maxTokens > contextSize ? "maxTokens must be 1..contextSize"
                    : cpuMask != null && CpuMask.cpus(cpuMask) == null ? "cpuMask must look like \"4-7\" or \"6,7\" (CPUs 0..63, ascending)"
                    : cpuMask != null && CpuMask.cpus(cpuMask).size() < threads ? "cpuMask has fewer CPUs than threads"
                    : gpuLayers < 0 || gpuLayers > 999 ? "gpuLayers must be 0..999" : null;
            if (err != null) throw new LlamaException(500, "unavailable", "chat engine config: " + err);
        }
    }

    /** A LoRA adapter GGUF for the model: pinned by {@code sha256} like the model, applied with {@code scale}. */
    public static final class Adapter {
        public final File file;
        public final String sha256;
        public final float scale;

        public Adapter(File file, String sha256, float scale) { this.file = file; this.sha256 = sha256; this.scale = scale; }

        void validate() throws LlamaException {
            if (!(scale >= MIN_SCALE && scale <= MAX_SCALE)) /* also NaN */ throw new LlamaException(500, "unavailable", "chat engine config: loraScale must be " + MIN_SCALE + ".." + MAX_SCALE);
            try { GgufPin.checkFormat(sha256); }
            catch (LlamaException e) { throw new LlamaException(e.status, e.code, "LoRA adapter pin: sha256 must be 64 lowercase hex characters"); }
        }
    }

    /**
     * An MTP drafter GGUF for the model (multi-token prediction head): pinned by {@code sha256} like the model; it
     * proposes {@code draft} tokens per step, which the model checks in one batch (speculative decoding; answers do
     * not change). When it cannot be used the engine runs without it and {@link #info} says why ({@code mtp}).
     */
    public static final class Drafter {
        public final File file;
        public final String sha256;
        public final int draft;

        public Drafter(File file, String sha256, int draft) { this.file = file; this.sha256 = sha256; this.draft = draft; }

        void validate() throws LlamaException {
            if (draft < MIN_DRAFT || draft > MAX_DRAFT) throw new LlamaException(500, "unavailable", "chat engine config: mtpDraft must be " + MIN_DRAFT + ".." + MAX_DRAFT);
            try { GgufPin.checkFormat(sha256); }
            catch (LlamaException e) { throw new LlamaException(e.status, e.code, "MTP drafter pin: sha256 must be 64 lowercase hex characters"); }
        }
    }

    /** Bounds of a drafter's tokens per step; {@link #DEFAULT_DRAFT} when a package does not say. */
    public static final int MIN_DRAFT = 1, MAX_DRAFT = 8, DEFAULT_DRAFT = 3;

    /** Bounds of an adapter's scale (the Linux node's loraScale bounds). */
    static final float MIN_SCALE = 0.01f, MAX_SCALE = 2f;

    /** The JNI entry points (a seam so the Java side is testable on the JVM). */
    interface Native {
        /** {@code loraPath} null: no adapter ({@code loraScale} is then ignored). */
        long load(String path, String loraPath, float loraScale, int nCtx, int threads, int batch, String kvType, int maxTokens, String cpuMask, int gpuLayers,
                  String mtpPath, int mtpDraft) throws LlamaException;
        String complete(long h, String request, ChunkSink sink, long ticket, String scope) throws LlamaException;
        String info(long h) throws LlamaException;
        /** Cancels the requests with a ticket up to {@code upto}, also one that has not reached the engine yet. */
        void cancel(long h, long upto);
        void free(long h);
    }

    /** An opened model file: hashed through {@link #stream}, loaded through {@link #loadPath}. */
    interface Opened extends Closeable {
        InputStream stream() throws IOException;
        String loadPath();
    }

    interface Opener { Opened open(File f) throws IOException; }

    private final Native nat;
    private final Adapter lora; // null: none
    private final Drafter mtp;  // null: none
    private long handle;
    private int running; // native calls in flight; close() waits for them before it frees the engine
    private long issued; // tickets handed to complete(); cancel() covers every ticket issued so far

    private LlamaEngine(Native nat, long handle, Adapter lora, Drafter mtp) { this.nat = nat; this.handle = handle; this.lora = lora; this.mtp = mtp; }

    /**
     * Checks {@code gguf} against {@code sha256}, then loads it. Throws {@link LlamaException} (status 500
     * {@code unavailable}) for a wrong or unreadable file, an unsupported device or a bad config, before any model
     * byte reaches llama.cpp. An interrupt of the calling thread stops the load, which then fails as well.
     */
    public static LlamaEngine open(File gguf, String sha256, Config cfg) throws LlamaException { return open(gguf, sha256, null, cfg); }

    /**
     * {@link #open(File, String, Config)} with a LoRA adapter ({@code lora} null: none): the adapter is checked against
     * its pin too, before llama.cpp reads either file, and loaded through the descriptor it hashed.
     */
    public static LlamaEngine open(File gguf, String sha256, Adapter lora, Config cfg) throws LlamaException { return open(gguf, sha256, lora, null, cfg); }

    /** {@link #open(File, String, Adapter, Config)} with an MTP drafter ({@code mtp} null: none), pinned the same way. */
    public static LlamaEngine open(File gguf, String sha256, Adapter lora, Drafter mtp, Config cfg) throws LlamaException {
        if (!deviceSupported()) throw new LlamaException(500, "unavailable", "this device cannot run the llama.cpp engine (needs arm64 with dotprod and fp16)");
        loadLibrary();
        return open(gguf, sha256, lora, mtp, cfg, JNI, LlamaEngine::openFd);
    }

    static LlamaEngine open(File gguf, String sha256, Config cfg, Native nat, Opener opener) throws LlamaException {
        return open(gguf, sha256, null, cfg, nat, opener);
    }

    static LlamaEngine open(File gguf, String sha256, Adapter lora, Config cfg, Native nat, Opener opener) throws LlamaException {
        return open(gguf, sha256, lora, null, cfg, nat, opener);
    }

    static LlamaEngine open(File gguf, String sha256, Adapter lora, Drafter mtp, Config cfg, Native nat, Opener opener) throws LlamaException {
        cfg.validate();
        GgufPin.checkFormat(sha256);
        if (lora != null) lora.validate();
        if (mtp != null) mtp.validate();
        if (!gguf.isFile()) throw new LlamaException(500, "unavailable", "model file missing: " + gguf.getName());
        if (lora != null && !lora.file.isFile()) throw new LlamaException(500, "unavailable", "LoRA adapter file missing: " + lora.file.getName());
        if (mtp != null && !mtp.file.isFile()) throw new LlamaException(500, "unavailable", "MTP drafter file missing: " + mtp.file.getName());
        String loraWhat = lora == null ? null : "LoRA adapter " + lora.file.getName();
        String mtpWhat = mtp == null ? null : "MTP drafter " + mtp.file.getName();
        try (Opened o = open(opener, gguf, "the model file " + gguf.getName());
             Opened a = lora == null ? null : open(opener, lora.file, loraWhat);
             Opened d = mtp == null ? null : open(opener, mtp.file, mtpWhat)) {
            GgufPin.verify(o.stream(), sha256);
            if (a != null) verifyExtra(a, lora.sha256, loraWhat);
            if (d != null) verifyExtra(d, mtp.sha256, mtpWhat);
            long h = nat.load(o.loadPath(), a == null ? null : a.loadPath(), lora == null ? 0f : lora.scale,
                    cfg.contextSize, cfg.threads, cfg.batch, cfg.kvType, cfg.maxTokens, cfg.cpuMask, cfg.gpuLayers,
                    d == null ? null : d.loadPath(), mtp == null ? 0 : mtp.draft);
            if (h == 0) throw new LlamaException(500, "unavailable", "llama.cpp did not load the model");
            return new LlamaEngine(nat, h, lora, mtp);
        } catch (IOException e) { // closing a descriptor; no path in the message (it names app-private storage)
            throw new LlamaException(500, "unavailable", "cannot read the model files");
        }
    }

    /** Checks a package file besides the model against its pin; the message names it, not its path. */
    private static void verifyExtra(Opened f, String sha256, String what) throws LlamaException, IOException {
        try { GgufPin.verify(f.stream(), sha256); }
        catch (LlamaException e) { throw new LlamaException(e.status, e.code, what + ": " + e.getMessage().replaceFirst("^model ", "").replaceFirst("^cannot read the model file: .*", "cannot read it")); }
    }

    /** Opens {@code f}; a failure names the file only (the exception's message carries its full app-private path). */
    private static Opened open(Opener opener, File f, String what) throws LlamaException {
        try { return opener.open(f); }
        catch (IOException e) { throw new LlamaException(500, "unavailable", "cannot open " + what); }
    }

    /**
     * Runs one chat completion ({@link ChatRequest#engineBody}). Blocking; one request at a time (a second caller
     * waits). With a sink the answer also streams as chunks. Throws {@link LlamaException}: 400 for a request the
     * engine refuses, 499 when cancelled, 500 when generation failed. An unscoped request (as here, an anonymous hub
     * job) reuses and leaves in the KV cache only the public part of its prompt (the template header and the system
     * messages).
     */
    public String complete(String requestJson, ChunkSink sink) throws LlamaException { return complete(requestJson, sink, SCOPE_NONE); }

    /** No scope: an anonymous hub job (public prefix only). */
    public static final String SCOPE_NONE = "";
    /** The owner's own requests (the on-device endpoint). */
    public static final String SCOPE_OWNER = "owner";
    /** A caller's scope from its cache ticket (a sealed hub job). */
    public static String scopeOfTicket(String ticket) { return "t:" + ticket; }

    /**
     * {@link #complete(String, ChunkSink)} in a KV cache scope: {@link #SCOPE_NONE}, {@link #SCOPE_OWNER} or
     * {@link #scopeOfTicket}. A scoped request reuses the whole common prefix of the previous request when that one
     * had the same scope, otherwise only public tokens a hub job left (native ChatEngine::complete).
     */
    public String complete(String requestJson, ChunkSink sink, String scope) throws LlamaException {
        long h, ticket;
        synchronized (this) {
            h = enter();
            ticket = ++issued;
        }
        try {
            return nat.complete(h, requestJson, sink, ticket, scope);
        } finally {
            leave();
        }
    }

    /** Stops the running request from another thread; it then ends with status 499. */
    public synchronized void cancel() { if (handle != 0 && running > 0) nat.cancel(handle, issued); }

    /**
     * Engine and model facts (JSON): llama.cpp version, model description, nCtx, kvType, threads, backend, and with an
     * adapter {@code lora} ({@code file}, {@code sha256} abbreviated) and {@code loraScale}; with a drafter {@code mtp}
     * ("on" or why it is off), {@code mtpDraft} and {@code mtpFile}.
     */
    public String info() throws LlamaException {
        long h;
        synchronized (this) { h = enter(); }
        String s;
        try { s = nat.info(h); } finally { leave(); }
        if (lora == null && mtp == null) return s;
        try {
            org.json.JSONObject o = new org.json.JSONObject(s);
            if (lora != null) o.put("lora", new org.json.JSONObject().put("file", lora.file.getName()).put("sha256", lora.sha256.substring(0, 12)));
            if (mtp != null) o.put("mtpFile", new org.json.JSONObject().put("file", mtp.file.getName()).put("sha256", mtp.sha256.substring(0, 12)));
            return o.toString();
        } catch (org.json.JSONException e) { return s; }
    }

    /** Cancels a running request, waits for it to return, then frees the model and context. */
    @Override public synchronized void close() {
        if (handle == 0) return;
        nat.cancel(handle, issued);
        boolean interrupted = false;
        while (running > 0) {
            try { wait(); } catch (InterruptedException e) { interrupted = true; }
        }
        nat.free(handle);
        handle = 0;
        if (interrupted) Thread.currentThread().interrupt();
    }

    /** Holds the lock: the handle for a native call, counted in {@link #running} until {@link #leave}. */
    private long enter() throws LlamaException {
        if (handle == 0) throw new LlamaException(503, "unavailable", "chat engine closed");
        running++;
        return handle;
    }

    private synchronized void leave() { running--; notifyAll(); }

    // ---- device and library ----

    /** arm64 with the CPU features the library is built for (armv8.2-a dotprod + fp16). */
    public static boolean deviceSupported() {
        if (!Arrays.asList(Build.SUPPORTED_64_BIT_ABIS == null ? new String[0] : Build.SUPPORTED_64_BIT_ABIS).contains("arm64-v8a")) return false;
        try {
            return cpuHasFeatures(new String(Files.readAllBytes(new File("/proc/cpuinfo").toPath()), StandardCharsets.US_ASCII));
        } catch (IOException | SecurityException e) {
            return false;
        }
    }

    /** True when every {@code Features} line of /proc/cpuinfo lists asimddp and asimdhp. */
    static boolean cpuHasFeatures(String cpuinfo) {
        boolean any = false;
        for (String line : cpuinfo.split("\n")) {
            if (!line.startsWith("Features")) continue;
            any = true;
            java.util.List<String> f = Arrays.asList(line.substring(line.indexOf(':') + 1).trim().split("\\s+"));
            if (!f.contains("asimddp") || !f.contains("asimdhp")) return false;
        }
        return any;
    }

    private static boolean loaded;

    private static synchronized void loadLibrary() throws LlamaException {
        if (loaded) return;
        try { System.loadLibrary("kinherd_llama"); }
        catch (UnsatisfiedLinkError e) { throw new LlamaException(500, "unavailable", "llama.cpp library not in this build: " + e.getMessage()); }
        loaded = true;
    }

    /** llama.cpp version and the pinned source tarball's SHA-256 the library was built from. */
    public static String version() throws LlamaException { loadLibrary(); return nativeVersion(); }

    private static Opened openFd(File f) throws IOException {
        ParcelFileDescriptor pfd = ParcelFileDescriptor.open(f, ParcelFileDescriptor.MODE_READ_ONLY);
        return new Opened() {
            private final FileInputStream in = new FileInputStream(pfd.getFileDescriptor());
            @Override public InputStream stream() { return in; }
            @Override public String loadPath() { return "/proc/self/fd/" + pfd.getFd(); }
            @Override public void close() throws IOException { pfd.close(); }
        };
    }

    private static final Native JNI = new Native() {
        @Override public long load(String path, String loraPath, float loraScale, int nCtx, int threads, int batch, String kvType, int maxTokens, String cpuMask,
                                   int gpuLayers, String mtpPath, int mtpDraft) throws LlamaException {
            return nativeLoad(path, loraPath, loraScale, nCtx, threads, batch, kvType, maxTokens, cpuMask, gpuLayers, mtpPath, mtpDraft);
        }
        @Override public String complete(long h, String request, ChunkSink sink, long ticket, String scope) throws LlamaException {
            return nativeComplete(h, request, sink, ticket, scope);
        }
        @Override public String info(long h) throws LlamaException { return nativeInfo(h); }
        @Override public void cancel(long h, long upto) { nativeCancel(h, upto); }
        @Override public void free(long h) { nativeFree(h); }
    };

    private static native String nativeVersion();
    private static native long nativeLoad(String path, String loraPath, float loraScale, int nCtx, int threads, int batch, String kvType, int maxTokens, String cpuMask, int gpuLayers,
                                          String mtpPath, int mtpDraft) throws LlamaException;
    private static native String nativeComplete(long h, String request, ChunkSink sink, long ticket, String scope) throws LlamaException;
    private static native String nativeInfo(long h) throws LlamaException;
    private static native void nativeCancel(long h, long upto);
    private static native void nativeFree(long h);
}
