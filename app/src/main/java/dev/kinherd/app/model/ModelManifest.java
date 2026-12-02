// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.List;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Immutable, validated model package manifest ({@code manifest.json}, schema 1). See docs/MODEL_PACKAGE.md.
 * Build one with {@link #parse(String)}; every problem is collected and reported in a single {@link ManifestException}.
 */
public final class ModelManifest {
    public static final int SCHEMA = 1;
    private static final Pattern ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,63}");
    private static final Pattern FILE = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._-]{0,127}");
    private static final Pattern NNAPI_NAME = Pattern.compile("[A-Za-z0-9._-]{1,64}");
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    /** What the model does; decides the output shape of the API response. */
    public enum Task {
        IMAGE_EMBEDDING("image-embedding"), IMAGE_CLASSIFICATION("image-classification"),
        /** A GGUF chat model on the llama.cpp runtime (phone build only): no input / output, an optional {@code llm} block. */
        CHAT("chat");
        public final String wire;
        Task(String wire) { this.wire = wire; }
    }

    /** Hardware a runner may use, in the manifest's order of preference. */
    public enum Accelerator {
        GPU("gpu"), NPU("npu"), CPU("cpu");
        public final String wire;
        Accelerator(String wire) { this.wire = wire; }
    }

    /** How a photo is turned into the square model input. */
    public enum Preprocess {
        /** Letterbox (whole photo on the mean colour) + centre crop, two runs, embeddings averaged (CLIP / Example App). */
        CLIP_TWO_VIEW("clip-two-view"),
        /** Centre square crop, scaled to size. */
        CENTER_CROP("center-crop"),
        /** Whole photo stretched to size × size (aspect ratio not kept). */
        RESIZE("resize");
        public final String wire;
        Preprocess(String wire) { this.wire = wire; }
    }

    public enum Layout { NCHW, NHWC }

    public enum DType {
        FLOAT32("float32"), UINT8("uint8");
        public final String wire;
        DType(String wire) { this.wire = wire; }
    }

    /** Input tensor description. {@code mean}/{@code std} are per RGB channel on the 0..1 scale (float only). */
    public static final class Input {
        public final int size;
        public final Preprocess preprocess;
        public final Layout layout;
        public final DType dtype;
        private final float[] mean, std;

        Input(int size, Preprocess preprocess, Layout layout, DType dtype, float[] mean, float[] std) {
            this.size = size; this.preprocess = preprocess; this.layout = layout; this.dtype = dtype;
            this.mean = mean; this.std = std;
        }

        public float[] mean() { return mean == null ? null : mean.clone(); }
        public float[] std() { return std == null ? null : std.clone(); }
    }

    /** Output description: either an embedding or a label list. */
    public static final class Output {
        public enum Kind { EMBEDDING, LABELS }
        public final Kind kind;
        /** Embedding only. */
        public final int dim;
        public final boolean normalize;
        /** Labels only. */
        public final String labels;
        public final int topK;
        public final boolean softmax;
        /** Optional dequantisation for uint8 outputs when the runtime cannot report tensor quantisation. */
        public final float quantScale;
        public final int quantZeroPoint;

        Output(Kind kind, int dim, boolean normalize, String labels, int topK, boolean softmax, float quantScale, int quantZeroPoint) {
            this.kind = kind; this.dim = dim; this.normalize = normalize; this.labels = labels; this.topK = topK;
            this.softmax = softmax; this.quantScale = quantScale; this.quantZeroPoint = quantZeroPoint;
        }
    }

    /**
     * The llama.cpp engine settings of a chat package ({@code "llm"}: contextSize, threads, batch, kvType, maxTokens,
     * lora, loraScale, cpuMask, gpuLayers, mtp, mtpDraft; docs/MODEL_PACKAGE.md). Absent keys are 0 / null: the engine's
     * defaults apply.
     */
    public static final class Llm {
        public static final Llm DEFAULTS = new Llm(0, 0, 0, null, 0, null, null, 0f, null, 0, null, null, 0);
        /** The engine's thread count when {@code threads} is unset (LlamaEngine.Config.defaults()). */
        public static final int DEFAULT_THREADS = 4;
        public final int contextSize, threads, batch, maxTokens;
        public final String kvType;
        /**
         * A LoRA adapter file of the package ({@code .gguf}, listed in the signed {@code files[]}), or null. {@link #loraSha256}
         * is its signed hash from that entry; {@link #loraScale} its scale (0 = unset: 1).
         */
        public final String lora, loraSha256;
        public final float loraScale;
        /** CPUs the engine's threads run on ({@link CpuMask}), or null: the scheduler decides. */
        public final String cpuMask;
        /**
         * Layers llama.cpp offloads to the GPU (0..999, 0 = unset: CPU only). Only an engine built with a GPU backend
         * (debug APKs built with -PllamaVulkan=true) takes more than 0; any other engine refuses the load.
         */
        public final int gpuLayers;
        /**
         * An MTP drafter file of the package ({@code .gguf}, listed in the signed {@code files[]}), or null: no
         * speculative decoding. {@link #mtpSha256} is its signed hash; {@link #mtpDraft} the tokens it proposes per step
         * (0 = unset: {@link #DEFAULT_MTP_DRAFT}).
         */
        public final String mtp, mtpSha256;
        public final int mtpDraft;
        /** Drafted tokens per step when {@code mtpDraft} is unset. */
        public static final int DEFAULT_MTP_DRAFT = 3;
        Llm(int contextSize, int threads, int batch, String kvType, int maxTokens, String lora, String loraSha256, float loraScale, String cpuMask,
            int gpuLayers, String mtp, String mtpSha256, int mtpDraft) {
            this.contextSize = contextSize; this.threads = threads; this.batch = batch; this.kvType = kvType; this.maxTokens = maxTokens;
            this.lora = lora; this.loraSha256 = loraSha256; this.loraScale = loraScale; this.cpuMask = cpuMask; this.gpuLayers = gpuLayers;
            this.mtp = mtp; this.mtpSha256 = mtpSha256; this.mtpDraft = mtpDraft;
        }

        /** The drafted tokens per step the engine uses: {@link #mtpDraft}, or {@link #DEFAULT_MTP_DRAFT} when unset. */
        public int draft() { return mtpDraft > 0 ? mtpDraft : DEFAULT_MTP_DRAFT; }

        /** The scale the engine applies: {@link #loraScale}, or 1 when unset. */
        public float scale() { return loraScale > 0 ? loraScale : 1f; }
    }

    /** Bounds of {@code llm.loraScale} (the Linux node's loraScale bounds, docs/LLM.md). */
    public static final float MIN_LORA_SCALE = 0.01f, MAX_LORA_SCALE = 2f;

    /** Runtime of a chat package. */
    public static final String RUNTIME_LLAMA_CPP = "llama.cpp";

    public final String id, version, name, file, sha256, runtime;
    /** Chat packages only (never null for them); null for image models. */
    public final Llm llm;
    public final Task task;
    public final List<Accelerator> accelerators;
    public final Input input;
    public final Output output;
    public final int memoryMB;
    /** Optional legacy signature fields (both or neither). */
    public final String publicKeyId, sig;
    /** keyId of the {@code "signature": {"keyId","sig"}} object (the recipe-style signature), or null when unsigned. */
    public final String signatureKeyId;
    /** Optional NNAPI device name for "npu" in the nnapi flavor (e.g. "mtk-mdla_shim"); null = let NNAPI choose. */
    public final String nnapiAccelerator;

    private ModelManifest(Builder b) {
        id = b.id; version = b.version; name = b.name; file = b.file; sha256 = b.sha256; runtime = b.runtime; task = b.task;
        accelerators = Collections.unmodifiableList(b.accelerators); input = b.input; output = b.output;
        memoryMB = b.memoryMB; publicKeyId = b.publicKeyId; sig = b.sig; signatureKeyId = b.signatureKeyId;
        nnapiAccelerator = b.nnapiAccelerator; llm = b.llm;
    }

    public boolean isChat() { return task == Task.CHAT; }

    /** Short human summary for /v1/models, e.g. {@code "image 336 clip-two-view NCHW float32"}. */
    public String inputSummary() {
        if (input == null) return "text";
        return "image " + input.size + " " + input.preprocess.wire + " " + input.layout + " " + input.dtype.wire;
    }

    /** Short human summary for /v1/models, e.g. {@code "embedding 768"} or {@code "labels top5"}. */
    public String outputSummary() {
        if (output == null) return "chat";
        return output.kind == Output.Kind.EMBEDDING ? "embedding " + output.dim : "labels top" + output.topK;
    }

    /** Parses and strictly validates a manifest. Unknown top-level keys are rejected to catch typos. */
    public static ModelManifest parse(String json) throws ManifestException {
        JSONObject o;
        try { o = new JSONObject(json); } catch (JSONException e) { throw new ManifestException("not valid JSON: " + e.getMessage()); }
        return new Builder(o).build();
    }

    private static final class Builder {
        private static final List<String> KEYS = List.of("schema", "id", "version", "name", "task", "file", "sha256", "runtime",
                "accelerators", "input", "output", "memoryMB", "publicKeyId", "sig", "license", "description", "nnapiAccelerator", "signature",
                "files", "compute", "llm");
        private final JSONObject o;
        private final List<String> errs = new ArrayList<>();
        String id, version, name, file, sha256, runtime, publicKeyId, sig, nnapiAccelerator, signatureKeyId;
        Task task;
        List<Accelerator> accelerators = new ArrayList<>();
        Input input;
        Output output;
        Llm llm;
        int memoryMB;
        /** files[] name -> signed sha256 (valid entries only). */
        final java.util.Map<String, String> fileSha = new java.util.HashMap<>();

        Builder(JSONObject o) { this.o = o; }

        ModelManifest build() throws ManifestException {
            for (Iterator<String> it = o.keys(); it.hasNext(); ) {
                String k = it.next();
                if (!KEYS.contains(k)) errs.add(k + ": unknown field");
            }
            if (o.optInt("schema", -1) != SCHEMA) errs.add("schema: must be " + SCHEMA);
            id = str(o, "id", true);
            if (id != null && !ID.matcher(id).matches()) errs.add("id: must match " + ID.pattern());
            version = str(o, "version", true);
            name = str(o, "name", false);
            if (name == null) name = id;
            task = enumOf(o, "task", Task.values(), t -> t.wire);
            boolean chat = task == Task.CHAT;
            file = fileName(o, "file");
            if (file != null && !chat && !file.endsWith(".tflite")) errs.add("file: must end in .tflite");
            if (file != null && chat && !file.endsWith(".gguf")) errs.add("file: a chat model must end in .gguf");
            sha256 = str(o, "sha256", true);
            if (sha256 != null && !HEX64.matcher(sha256).matches()) errs.add("sha256: must be 64 lowercase hex chars");
            runtime = str(o, "runtime", true);
            if (runtime != null && !chat && !"litert".equals(runtime)) errs.add("runtime: only \"litert\" is supported");
            if (runtime != null && chat && !RUNTIME_LLAMA_CPP.equals(runtime)) errs.add("runtime: a chat model needs \"llama.cpp\"");
            accelerators();
            if (chat) {
                if (!accelerators.equals(List.of(Accelerator.CPU))) errs.add("accelerators: a chat model runs on [\"cpu\"] only for now");
                if (o.has("input")) errs.add("input: not used by a chat model");
                if (o.has("output")) errs.add("output: not used by a chat model");
                if (o.has("nnapiAccelerator")) errs.add("nnapiAccelerator: not used by a chat model");
                llm = llm(o.opt("llm"));
            } else {
                if (o.has("llm")) errs.add("llm: only for task \"chat\"");
                input = input(o.optJSONObject("input"));
                output = output(o.optJSONObject("output"));
            }
            if (task != null && output != null) {
                Output.Kind want = task == Task.IMAGE_EMBEDDING ? Output.Kind.EMBEDDING : Output.Kind.LABELS;
                if (output.kind != want) errs.add("output.kind: task " + task.wire + " needs " + want.name().toLowerCase(Locale.ROOT));
            }
            memoryMB = o.optInt("memoryMB", 0);
            if (memoryMB < 1 || memoryMB > 64_000) errs.add("memoryMB: must be 1..64000");
            publicKeyId = str(o, "publicKeyId", false);
            sig = str(o, "sig", false);
            if ((publicKeyId == null) != (sig == null)) errs.add("publicKeyId/sig: give both or neither");
            if (o.has("signature")) {
                JSONObject so = o.optJSONObject("signature");
                if (so == null || so.optString("keyId", "").isEmpty() || so.optString("sig", "").isEmpty())
                    errs.add("signature: must be {\"keyId\", \"sig\"}");
                else { signatureKeyId = so.optString("keyId"); }
            }
            if (o.has("files")) files(o.optJSONArray("files"));
            if (llm != null && (llm.lora != null || llm.mtp != null)) {
                String ls = llm.lora == null ? null : fileSha.get(llm.lora), ms = llm.mtp == null ? null : fileSha.get(llm.mtp);
                if (llm.lora != null && ls == null) errs.add("llm.lora: " + llm.lora + " must be listed in files[] with its sha256");
                if (llm.mtp != null && ms == null) errs.add("llm.mtp: " + llm.mtp + " must be listed in files[] with its sha256");
                llm = new Llm(llm.contextSize, llm.threads, llm.batch, llm.kvType, llm.maxTokens, llm.lora, ls, llm.loraScale, llm.cpuMask, llm.gpuLayers,
                        llm.mtp, ms, llm.mtpDraft);
            }
            // compute: estimator metadata for the hub (docs/MODEL_PACKAGE.md); the gateway only checks its shape.
            if (o.has("compute") && o.optJSONObject("compute") == null) errs.add("compute: must be an object");
            nnapiAccelerator = str(o, "nnapiAccelerator", false);
            if (nnapiAccelerator != null && !NNAPI_NAME.matcher(nnapiAccelerator).matches())
                errs.add("nnapiAccelerator: must match " + NNAPI_NAME.pattern());
            if (!errs.isEmpty()) throw new ManifestException(errs);
            return new ModelManifest(this);
        }

        /** {@code files: [{name, sha256}]}: every package file covered by the signature (see docs/MODEL_PACKAGE.md). */
        private void files(org.json.JSONArray a) {
            if (a == null) { errs.add("files: must be an array of {name, sha256}"); return; }
            java.util.Set<String> seen = new java.util.HashSet<>();
            for (int i = 0; i < a.length(); i++) {
                JSONObject f = a.optJSONObject(i);
                String n = f == null ? null : f.optString("name", null), s = f == null ? null : f.optString("sha256", null);
                if (n == null || n.isEmpty() || n.contains("/") || n.contains("\\") || n.startsWith(".")) { errs.add("files[" + i + "].name: a plain file name"); continue; }
                if (s == null || !HEX64.matcher(s).matches()) { errs.add("files[" + i + "].sha256: must be 64 lowercase hex chars"); continue; }
                if (!seen.add(n)) errs.add("files[" + i + "].name: listed twice");
                else fileSha.put(n, s);
                if (n.equals(o.optString("file")) && !s.equals(o.optString("sha256"))) errs.add("files[" + i + "]: hash differs from sha256");
                JSONObject out = o.optJSONObject("output");
                if (out != null && n.equals(out.optString("labels")) && out.has("labelsSha256") && !s.equals(out.optString("labelsSha256")))
                    errs.add("files[" + i + "]: hash differs from output.labelsSha256");
            }
        }

        private void accelerators() {
            JSONArray a = o.optJSONArray("accelerators");
            if (a == null || a.length() == 0) { errs.add("accelerators: non-empty list of gpu|npu|cpu required"); return; }
            for (int i = 0; i < a.length(); i++) {
                Accelerator acc = null;
                for (Accelerator c : Accelerator.values()) if (c.wire.equals(a.optString(i))) acc = c;
                if (acc == null) errs.add("accelerators[" + i + "]: must be gpu, npu or cpu");
                else if (accelerators.contains(acc)) errs.add("accelerators[" + i + "]: duplicate " + acc.wire);
                else accelerators.add(acc);
            }
        }

        /** {@code llm}: the engine settings a chat package may set, each in the engine's own bounds (LlamaEngine.Config). */
        private Llm llm(Object v) {
            if (v == null) return Llm.DEFAULTS;
            if (!(v instanceof JSONObject)) { errs.add("llm: must be an object"); return Llm.DEFAULTS; }
            JSONObject l = (JSONObject) v;
            for (Iterator<String> it = l.keys(); it.hasNext(); ) {
                String k = it.next();
                if (!List.of("contextSize", "threads", "batch", "kvType", "maxTokens", "lora", "loraScale", "cpuMask", "gpuLayers", "mtp", "mtpDraft").contains(k))
                    errs.add("llm." + k + ": unknown field");
            }
            int ctx = intIn(l, "contextSize", 256, 32768), th = intIn(l, "threads", 1, 8), batch = intIn(l, "batch", 32, 2048);
            int max = intIn(l, "maxTokens", 1, 32768), gpu = intIn(l, "gpuLayers", 0, 999);
            String kv = null;
            if (l.has("kvType")) {
                kv = l.optString("kvType");
                if (!"q8_0".equals(kv) && !"f16".equals(kv)) { errs.add("llm.kvType: must be q8_0 or f16"); kv = null; }
            }
            if (ctx > 0 && max > ctx) errs.add("llm.maxTokens: at most contextSize");
            String lora = null;
            if (l.has("lora")) {
                lora = fileName(l, "lora", "llm.");
                if (lora != null && !lora.endsWith(".gguf")) { errs.add("llm.lora: must end in .gguf"); lora = null; }
                if (lora != null && lora.equals(o.optString("file"))) { errs.add("llm.lora: must differ from file"); lora = null; }
            }
            float scale = 0f;
            if (l.has("loraScale")) {
                Object sv = l.opt("loraScale");
                double d = sv instanceof Number ? ((Number) sv).doubleValue() : Double.NaN;
                if (!(d >= MIN_LORA_SCALE && d <= MAX_LORA_SCALE)) errs.add("llm.loraScale: must be a number " + MIN_LORA_SCALE + ".." + MAX_LORA_SCALE);
                else scale = (float) d;
                if (!l.has("lora")) errs.add("llm.loraScale: only with llm.lora");
            }
            String mask = null;
            if (l.has("cpuMask")) {
                Object mv = l.opt("cpuMask");
                java.util.List<Integer> cpus = mv instanceof String ? CpuMask.cpus((String) mv) : null;
                if (cpus == null) errs.add("llm.cpuMask: must look like \"4-7\" or \"6,7\" (CPUs 0..63, ascending)");
                else if (cpus.size() < (th > 0 ? th : Llm.DEFAULT_THREADS)) errs.add("llm.cpuMask: fewer CPUs than threads (" + (th > 0 ? th : Llm.DEFAULT_THREADS) + ")");
                else mask = (String) mv;
            }
            String mtp = null;
            if (l.has("mtp")) {
                mtp = fileName(l, "mtp", "llm.");
                if (mtp != null && !mtp.endsWith(".gguf")) { errs.add("llm.mtp: must end in .gguf"); mtp = null; }
                if (mtp != null && (mtp.equals(o.optString("file")) || mtp.equals(lora))) { errs.add("llm.mtp: must differ from file and lora"); mtp = null; }
            }
            int draft = intIn(l, "mtpDraft", 1, 8);
            if (l.has("mtpDraft") && !l.has("mtp")) errs.add("llm.mtpDraft: only with llm.mtp");
            return new Llm(ctx, th, batch, kv, max, lora, null, scale, mask, gpu, mtp, null, draft);
        }

        private int intIn(JSONObject l, String key, int lo, int hi) {
            if (!l.has(key)) return 0;
            Object v = l.opt(key);
            if (!(v instanceof Integer) || (Integer) v < lo || (Integer) v > hi) { errs.add("llm." + key + ": must be an integer " + lo + ".." + hi); return 0; }
            return (Integer) v;
        }

        private Input input(JSONObject in) {
            if (in == null) { errs.add("input: object required"); return null; }
            if (!"image".equals(in.optString("kind"))) errs.add("input.kind: must be \"image\"");
            int size = in.optInt("size", 0);
            if (size < 1 || size > 4096) errs.add("input.size: must be 1..4096");
            Preprocess pre = enumOf(in, "preprocess", Preprocess.values(), p -> p.wire, "input.");
            Layout layout = enumOf(in, "layout", Layout.values(), Enum::name, "input.");
            DType dtype = enumOf(in, "dtype", DType.values(), d -> d.wire, "input.");
            float[] mean = floats3(in, "mean"), std = floats3(in, "std");
            if (dtype == DType.FLOAT32) {
                if (mean == null) errs.add("input.mean: 3 numbers required for float32");
                if (std == null) errs.add("input.std: 3 numbers required for float32");
                else for (float s : std) if (!(s > 0)) { errs.add("input.std: values must be > 0"); break; }
            }
            return new Input(size, pre, layout, dtype, mean, std);
        }

        private Output output(JSONObject out) {
            if (out == null) { errs.add("output: object required"); return null; }
            float qs = (float) out.optDouble("quantScale", 0);
            int qz = out.optInt("quantZeroPoint", 0);
            if (out.has("quantScale") && !(qs > 0)) errs.add("output.quantScale: must be > 0");
            String kind = out.optString("kind");
            if ("embedding".equals(kind)) {
                int dim = out.optInt("dim", 0);
                if (dim < 1 || dim > 65_536) errs.add("output.dim: must be 1..65536");
                return new Output(Output.Kind.EMBEDDING, dim, out.optBoolean("normalize", true), null, 0, false, qs, qz);
            }
            if ("labels".equals(kind)) {
                String labels = fileName(out, "labels", "output.");
                int topK = out.optInt("topK", 5);
                if (topK < 1 || topK > 1000) errs.add("output.topK: must be 1..1000");
                return new Output(Output.Kind.LABELS, 0, false, labels, topK, out.optBoolean("softmax", false), qs, qz);
            }
            errs.add("output.kind: must be \"embedding\" or \"labels\"");
            return null;
        }

        private float[] floats3(JSONObject in, String key) {
            JSONArray a = in.optJSONArray(key);
            if (a == null) return null;
            if (a.length() != 3) { errs.add("input." + key + ": must have 3 values (R,G,B)"); return null; }
            float[] f = new float[3];
            for (int i = 0; i < 3; i++) {
                double d = a.optDouble(i, Double.NaN);
                if (Double.isNaN(d) || Double.isInfinite(d)) { errs.add("input." + key + "[" + i + "]: must be a number"); return null; }
                f[i] = (float) d;
            }
            return f;
        }

        private String str(JSONObject j, String key, boolean required) {
            Object v = j.opt(key);
            if (v == null || JSONObject.NULL.equals(v)) {
                if (required) errs.add(key + ": required");
                return null;
            }
            if (!(v instanceof String) || ((String) v).trim().isEmpty()) { errs.add(key + ": must be a non-empty string"); return null; }
            return (String) v;
        }

        private String fileName(JSONObject j, String key) { return fileName(j, key, ""); }

        private String fileName(JSONObject j, String key, String prefix) {
            String v = j.optString(key, null);
            if (v == null || v.isEmpty()) { errs.add(prefix + key + ": file name required"); return null; }
            if (!FILE.matcher(v).matches() || v.contains("..")) { errs.add(prefix + key + ": must be a plain file name (no paths)"); return null; }
            return v;
        }

        private <E> E enumOf(JSONObject j, String key, E[] values, java.util.function.Function<E, String> wire) {
            return enumOf(j, key, values, wire, "");
        }

        private <E> E enumOf(JSONObject j, String key, E[] values, java.util.function.Function<E, String> wire, String prefix) {
            String v = j.optString(key, "");
            List<String> allowed = new ArrayList<>();
            for (E e : values) { if (wire.apply(e).equals(v)) return e; allowed.add(wire.apply(e)); }
            errs.add(prefix + key + ": must be one of " + String.join(", ", allowed));
            return null;
        }
    }
}
