// SPDX-License-Identifier: Apache-2.0
#include "chat_engine.h"
#include "cpu_tune.h"

#include "chat.h"
#include "common.h"
#include "ggml-cpu.h"
#include "llama.h"
#include "sampling.h"
#include "speculative.h"

#include <nlohmann/json.hpp>

#include <algorithm>
#include <chrono>
#include <climits>
#include <cmath>
#include <cstdio>
#include <fstream>
#include <random>
#include <sched.h>
#include <unistd.h>

using json = nlohmann::ordered_json;

namespace kinherd {

/** Parses "4-7" / "6,7" / "0-1,4-7" (CPUs 0..63, ascending, no repeats) into its CPUs; throws EngineError. */
std::vector<int> parse_cpu_mask(const std::string & s) {
    std::vector<int> out;
    auto bad = [&]() { return EngineError(500, "unavailable", "cpuMask must look like \"4-7\" or \"6,7\" (CPUs 0..63, ascending)"); };
    if (s.empty() || s.size() > 64) throw bad();
    size_t i = 0;
    auto num = [&]() {
        if (i >= s.size() || s[i] < '0' || s[i] > '9') throw bad();
        int v = 0;
        for (int d = 0; i < s.size() && s[i] >= '0' && s[i] <= '9'; i++, d++) { if (d >= 2) throw bad(); v = v * 10 + (s[i] - '0'); }
        if (v > 63) throw bad();
        return v;
    };
    while (true) {
        int a = num(), b = a;
        if (i < s.size() && s[i] == '-') { i++; b = num(); if (b <= a) throw bad(); }
        if (!out.empty() && a <= out.back()) throw bad();
        for (int c = a; c <= b; c++) out.push_back(c);
        if (i == s.size()) break;
        if (s[i] != ',') throw bad();
        i++;
    }
    return out;
}

namespace {

/**
 * Runs the calling thread on {@code cpus} for its lifetime and gives it back its own affinity after: ggml's thread 0
 * is the caller's thread (a Java thread of the app), which must not stay pinned.
 */
struct PinCaller {
#if defined(__linux__)
    cpu_set_t old;
    bool restore = false;
    explicit PinCaller(const std::vector<int> & cpus) {
        if (cpus.empty() || sched_getaffinity(0, sizeof(old), &old) != 0) return;
        cpu_set_t set;
        CPU_ZERO(&set);
        for (int c : cpus) CPU_SET(c, &set);
        restore = sched_setaffinity(0, sizeof(set), &set) == 0;
    }
    ~PinCaller() { if (restore) sched_setaffinity(0, sizeof(old), &old); }
#else // host test builds (macOS): no thread affinity
    explicit PinCaller(const std::vector<int> &) {}
#endif
    PinCaller(const PinCaller &) = delete;
    PinCaller & operator=(const PinCaller &) = delete;
};

std::string random_id(size_t n) {
    static const char chars[] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
    thread_local std::mt19937_64 rng{std::random_device{}()};
    std::uniform_int_distribution<size_t> pick(0, sizeof(chars) - 2);
    std::string s(n, 'x');
    for (auto & c : s) c = chars[pick(rng)];
    return s;
}

/**
 * The CPUs the calling thread may run on (its affinity, which follows the app's cpuset: on a Pixel 7 Pro 0-7 for the
 * app on screen, 0-5 for a foreground service) with each one's highest clock from sysfs (0 when unreadable).
 */
/** The CPUs the calling thread may run on, without clocks (cheap: one system call); empty on hosts without affinity. */
std::vector<int> allowed_cpu_ids() {
    std::vector<int> out;
#if defined(__linux__)
    cpu_set_t set;
    if (sched_getaffinity(0, sizeof(set), &set) != 0) return out;
    for (int c = 0; c < 64; c++) if (CPU_ISSET(c, &set)) out.push_back(c);
#endif
    return out;
}

std::vector<CpuFreq> allowed_cpus() {
    std::vector<CpuFreq> out;
#if defined(__linux__)
    cpu_set_t set;
    if (sched_getaffinity(0, sizeof(set), &set) != 0) return out;
    for (int c = 0; c < 64; c++) {
        if (!CPU_ISSET(c, &set)) continue;
        long khz = 0;
        std::ifstream f("/sys/devices/system/cpu/cpu" + std::to_string(c) + "/cpufreq/cpuinfo_max_freq");
        if (!(f >> khz) || khz < 0) khz = 0;
        out.push_back({c, khz});
    }
#else // host test builds: every online CPU, clocks unknown (ggml ignores the CPU set there)
    long n = sysconf(_SC_NPROCESSORS_ONLN);
    for (int c = 0; c < n && c < 64; c++) out.push_back({c, 0});
#endif
    return out;
}

/** Length of a trailing incomplete UTF-8 sequence in s (0 when s ends on a character boundary). */
size_t utf8_incomplete_tail(const std::string & s) {
    size_t n = s.size();
    for (size_t back = 1; back <= 4 && back <= n; back++) {
        unsigned char c = (unsigned char) s[n - back];
        if ((c & 0xC0) == 0x80) continue; // continuation byte
        size_t need = (c & 0x80) == 0 ? 1 : (c & 0xE0) == 0xC0 ? 2 : (c & 0xF0) == 0xE0 ? 3 : (c & 0xF8) == 0xF0 ? 4 : 1;
        return need > back ? back : 0;
    }
    return 0;
}

/** Longest suffix of text that is a proper prefix of one of the stop strings (held back while streaming). */
size_t stop_prefix_tail(const std::string & text, const std::vector<std::string> & stops) {
    size_t best = 0;
    for (const auto & st : stops) {
        for (size_t k = std::min(st.size() - 1, text.size()); k > best; k--) {
            if (text.compare(text.size() - k, k, st, 0, k) == 0) { best = k; break; }
        }
    }
    return best;
}

template <typename T> T opt(const json & o, const char * key, T def) {
    auto it = o.find(key);
    if (it == o.end() || it->is_null()) return def;
    try { return it->get<T>(); } catch (const std::exception &) {
        throw EngineError(400, "bad_request", std::string(key) + ": wrong type");
    }
}

json diff_to_delta(const common_chat_msg_diff & diff) {
    json delta = json::object();
    if (!diff.reasoning_content_delta.empty()) delta["reasoning_content"] = diff.reasoning_content_delta;
    if (!diff.content_delta.empty()) delta["content"] = diff.content_delta;
    if (diff.tool_call_index != std::string::npos) {
        json tc;
        tc["index"] = diff.tool_call_index;
        if (!diff.tool_call_delta.id.empty()) { tc["id"] = diff.tool_call_delta.id; tc["type"] = "function"; }
        if (!diff.tool_call_delta.name.empty() || !diff.tool_call_delta.arguments.empty()) {
            json fn = json::object();
            if (!diff.tool_call_delta.name.empty()) fn["name"] = diff.tool_call_delta.name;
            if (!diff.tool_call_delta.arguments.empty()) fn["arguments"] = diff.tool_call_delta.arguments;
            tc["function"] = fn;
        }
        delta["tool_calls"] = json::array({tc});
    }
    return delta;
}

constexpr int kMaxDepth = 32;

/** A ggml thread pool of n threads on these CPUs (null when it cannot start). */
ggml_threadpool * pinned_pool(int n, const std::vector<int> & cpus) {
    ggml_threadpool_params tp = ggml_threadpool_params_default(n);
    for (int c : cpus) tp.cpumask[c] = true;
    // every thread may use any CPU of the mask; the scheduler places them within it. Workers apply it once, when they
    // start: on kernels before 6.2 a later cpuset move of the app (foreground <-> background) can widen them again.
    tp.strict_cpu = false;
#if defined(__linux__)
    cpu_set_t old; // ggml_threadpool_new pins the creating thread (the app's loader thread): give it back its affinity
    bool saved = sched_getaffinity(0, sizeof(old), &old) == 0;
    ggml_threadpool * p = ggml_threadpool_new(&tp);
    if (saved) sched_setaffinity(0, sizeof(old), &old);
    return p;
#else
    return ggml_threadpool_new(&tp);
#endif
}

bool abort_cb(void * data) { return static_cast<const ChatEngine *>(data)->cancelled(); }

/**
 * How many leading tokens of prompt are public: the chat template's header and the leading system messages (the
 * instruction a service sends with every job), up to where the first other message starts. The template is rendered
 * twice with two different stand-in user messages; the tokens both share with the prompt cannot come from anything
 * after the system messages. 0 when the template cannot be rendered that way.
 */
size_t public_prefix(const common_chat_templates * tmpls, const llama_vocab * vocab, const common_chat_templates_inputs & in,
                     const std::vector<int32_t> & prompt) {
    try {
        common_chat_templates_inputs base = in;
        base.messages.clear();
        for (const auto & m : in.messages) {
            if (m.role != "system") break;
            base.messages.push_back(m);
        }
        auto render = [&](const char * text) {
            common_chat_templates_inputs x = base;
            common_chat_msg u;
            u.role = "user";
            u.content = text;
            x.messages.push_back(u);
            return common_tokenize(vocab, common_chat_session(tmpls, vocab, x).prompt().str(), true, true);
        };
        const std::vector<int32_t> a = render("A"), b = render("B");
        size_t n = 0;
        while (n < a.size() && n < b.size() && n < prompt.size() && a[n] == b[n] && a[n] == prompt[n]) n++;
        return n;
    } catch (const std::exception &) {
        return 0;
    }
}

} // namespace

std::unique_ptr<ChatEngine> ChatEngine::load(const std::string & path, const EngineConfig & cfg) {
    if (cfg.n_ctx < 256 || cfg.n_ctx > 131072) throw EngineError(500, "unavailable", "n_ctx out of range");
    if (cfg.n_threads < 1 || cfg.n_threads > 16) throw EngineError(500, "unavailable", "threads out of range");
    if (!cfg.lora_path.empty() && !(cfg.lora_scale >= 0.01f && cfg.lora_scale <= 2.0f)) throw EngineError(500, "unavailable", "LoRA scale out of range");
    std::vector<int> mask;
    if (!cfg.cpu_mask.empty()) {
        mask = parse_cpu_mask(cfg.cpu_mask);
        // the device's CPUs, not this thread's current affinity: that follows the app's cpuset (smaller in the background)
        long n_cpus = sysconf(_SC_NPROCESSORS_CONF);
        for (int c : mask)
            if (n_cpus > 0 && c >= n_cpus) throw EngineError(500, "unavailable", "cpuMask " + cfg.cpu_mask + ": CPU " + std::to_string(c) + " does not exist on this device (" + std::to_string(n_cpus) + " CPUs)");
        if ((int) mask.size() < std::max(cfg.n_threads, cfg.n_threads_batch))
            throw EngineError(500, "unavailable", "cpuMask " + cfg.cpu_mask + " has fewer CPUs than threads");
    }
    if (cfg.n_gpu_layers < 0 || cfg.n_gpu_layers > 999) throw EngineError(500, "unavailable", "gpuLayers must be 0..999");
    if (cfg.n_gpu_layers > 0 && !llama_supports_gpu_offload())
        throw EngineError(500, "unavailable", "gpuLayers " + std::to_string(cfg.n_gpu_layers) + ": no GPU backend or no GPU device (a CPU-only build, or a Vulkan build on a device without one)");
    auto stopped = [&]() { return cfg.stop && cfg.stop(); };
    std::unique_ptr<ChatEngine> e(new ChatEngine());
    e->cfg_ = cfg;
    e->threads_ = cfg.n_threads;

    llama_model_params mp = llama_model_default_params();
    mp.n_gpu_layers = cfg.n_gpu_layers; // 0: CPU backend only
    // 0 in a GPU build: no GPU host (pinned) buffers either, so the weights get the CPU's own repacked buffers and mmap
    // as in a CPU-only build (where there is no GPU host buffer anyway)
    if (cfg.n_gpu_layers == 0) mp.no_host = true;
    mp.progress_callback = [](float, void * f) { return !(*static_cast<decltype(stopped) *>(f))(); };
    mp.progress_callback_user_data = &stopped;
    e->model_ = llama_model_load_from_file(path.c_str(), mp);
    if (stopped()) throw EngineError(499, "cancelled", "the load was stopped");
    if (!e->model_) throw EngineError(500, "unavailable", "cannot load the model file");
    if (!cfg.lora_path.empty()) {
        // llama.cpp checks the adapter's type, architecture and every tensor's shape against the model; null on any mismatch
        e->lora_ = llama_adapter_lora_init(e->model_, cfg.lora_path.c_str());
        if (!e->lora_) throw EngineError(500, "unavailable", "the LoRA adapter does not fit this model (type, architecture or tensor shapes)");
        if (llama_adapter_get_alora_n_invocation_tokens(e->lora_) > 0) throw EngineError(500, "unavailable", "aLoRA adapters are not supported");
    }

    auto make_ctx = [&](const std::string & kv) {
        llama_context_params cp = llama_context_default_params();
        cp.n_ctx = (uint32_t) cfg.n_ctx;
        cp.n_batch = (uint32_t) cfg.n_batch;
        cp.n_ubatch = (uint32_t) std::min(cfg.n_batch, 512);
        cp.n_seq_max = 1;
        cp.n_threads = cfg.n_threads;
        cp.n_threads_batch = cfg.n_threads_batch;
        cp.no_perf = false;
        // gpuLayers 0 in a GPU build: nothing on the GPU (no KV cache, no host-op offload of big prompt batches), so a
        // CPU run of a Vulkan build measures the CPU
        if (cfg.n_gpu_layers == 0) { cp.offload_kqv = false; cp.op_offload = false; }
        if (kv == "q8_0") {
            cp.type_k = GGML_TYPE_Q8_0;
            cp.type_v = GGML_TYPE_Q8_0;
            cp.flash_attn_type = LLAMA_FLASH_ATTN_TYPE_ENABLED; // a quantised V cache needs flash attention
        } else {
            cp.type_k = GGML_TYPE_F16;
            cp.type_v = GGML_TYPE_F16;
            cp.flash_attn_type = LLAMA_FLASH_ATTN_TYPE_AUTO;
        }
        return llama_init_from_model(e->model_, cp);
    };
    if (cfg.kv_type != "q8_0" && cfg.kv_type != "f16") throw EngineError(500, "unavailable", "kv type must be q8_0 or f16");
    e->ctx_ = make_ctx(cfg.kv_type);
    e->kv_type_used_ = cfg.kv_type;
    if (!e->ctx_ && cfg.kv_type == "q8_0") { // not supported for this model: plain f16, reported in info()
        e->ctx_ = make_ctx("f16");
        e->kv_type_used_ = "f16";
    }
    if (!e->ctx_) throw EngineError(500, "unavailable", "cannot create the llama.cpp context");
    if (!mask.empty()) {
        e->pool_ = pinned_pool(std::max(cfg.n_threads, cfg.n_threads_batch), mask);
        if (!e->pool_) throw EngineError(500, "unavailable", "cannot start the pinned threads");
        llama_attach_threadpool(e->ctx_, e->pool_, e->pool_);
        e->mask_ = mask;
    }
    if (e->lora_) {
        float scale = cfg.lora_scale;
        if (llama_set_adapters_lora(e->ctx_, &e->lora_, 1, &scale) != 0) throw EngineError(500, "unavailable", "cannot apply the LoRA adapter");
    }
    llama_set_abort_callback(e->ctx_, abort_cb, e.get());

    try {
        e->tmpls_ = common_chat_templates_init(e->model_, "").release();
    } catch (const std::exception & ex) {
        throw EngineError(500, "unavailable", std::string("chat template: ") + ex.what());
    }
    if (!e->tmpls_) throw EngineError(500, "unavailable", "the model has no usable chat template");
    e->threads_batch_ = cfg.n_threads_batch;
    if (!cfg.mtp_path.empty()) e->init_mtp();
    if (cfg.tune && mask.empty() && cfg.n_gpu_layers == 0) { e->tuning_ = true; e->tune(cfg.stop); }
    e->cfg_.stop = nullptr; // the caller's, for this load only
    if (stopped()) throw EngineError(499, "cancelled", "the load was stopped");
    return e;
}

/**
 * The MTP drafter (multi-token prediction head, e.g. ggml-org's mtp-gemma-4-E2B-it-Q4_0.gguf): a second, small
 * context paired with ctx_ that reads the target's hidden states and proposes the next cfg_.mtp_n_max tokens; the
 * target checks them in one batch and keeps those its own sampler would have picked, so answers do not change. Any
 * failure leaves the engine as without a drafter, with the reason in info().mtp.
 */
void ChatEngine::init_mtp() {
    // the checks below decode a few tokens: not cancelled meanwhile (no request has a ticket yet)
    struct Uncancelled {
        std::atomic<int64_t> & t; int64_t saved;
        explicit Uncancelled(std::atomic<int64_t> & t) : t(t), saved(t.exchange(INT64_MAX)) {}
        ~Uncancelled() { t.store(saved); }
    } uncancelled(ticket_);
    auto off = [&](const std::string & why) {
        if (spec_) { common_speculative_free(spec_); spec_ = nullptr; }
        if (ctx_dft_) { llama_free(ctx_dft_); ctx_dft_ = nullptr; }
        if (model_dft_) { llama_model_free(model_dft_); model_dft_ = nullptr; }
        mtp_ = "off: " + why;
    };
    if (cfg_.mtp_n_max < 1 || cfg_.mtp_n_max > 8) return off("draft size must be 1..8");
    if (cfg_.n_gpu_layers > 0) return off("not with gpuLayers");
    // drafts that are not taken are cut off the KV cache again: that needs partial removal
    if (common_context_can_seq_rm(ctx_) != COMMON_CONTEXT_SEQ_RM_TYPE_PART) return off("the model's KV cache cannot cut drafts");
    llama_model_params mp = llama_model_default_params();
    mp.n_gpu_layers = 0;
    mp.no_host = true;
    model_dft_ = llama_model_load_from_file(cfg_.mtp_path.c_str(), mp);
    if (!model_dft_) return off("cannot load the drafter file");
    if (llama_model_n_embd_out(model_dft_) != llama_model_n_embd_out(model_) || !common_speculative_are_compatible(model_, model_dft_))
        return off("the drafter does not fit this model");
    llama_context_params cp = llama_context_default_params();
    cp.ctx_type = LLAMA_CONTEXT_TYPE_MTP;
    cp.ctx_other = ctx_;
    cp.n_ctx = llama_n_ctx(ctx_);
    cp.n_batch = (uint32_t) cfg_.n_batch;
    cp.n_ubatch = (uint32_t) std::min(cfg_.n_batch, 512);
    cp.n_seq_max = 1;
    cp.n_rs_seq = 0;
    cp.n_threads = cfg_.n_threads;
    cp.n_threads_batch = cfg_.n_threads_batch;
    cp.offload_kqv = false;
    cp.op_offload = false;
    const bool q8 = kv_type_used_ == "q8_0";
    cp.type_k = q8 ? GGML_TYPE_Q8_0 : GGML_TYPE_F16;
    cp.type_v = q8 ? GGML_TYPE_Q8_0 : GGML_TYPE_F16;
    cp.flash_attn_type = q8 ? LLAMA_FLASH_ATTN_TYPE_ENABLED : LLAMA_FLASH_ATTN_TYPE_AUTO;
    ctx_dft_ = llama_init_from_model(model_dft_, cp);
    if (!ctx_dft_) return off("cannot create the drafter context");
    if (common_context_can_seq_rm(ctx_dft_) != COMMON_CONTEXT_SEQ_RM_TYPE_PART) return off("the drafter's KV cache cannot cut drafts");
    llama_set_abort_callback(ctx_dft_, abort_cb, this);
    common_params_speculative ps;
    ps.types = {COMMON_SPECULATIVE_TYPE_DRAFT_MTP};
    ps.draft.n_max = cfg_.mtp_n_max;
    ps.draft.n_min = 0;
    ps.draft.p_min = 0.0f;
    ps.draft.backend_sampling = false; // the CPU backend: the drafter samples on the host
    ps.draft.ctx_tgt = ctx_;
    ps.draft.ctx_dft = ctx_dft_;
    spec_ = common_speculative_init(ps, 1);
    if (!spec_) return off("llama.cpp refused the drafter");
    mem_clear(); // the checks left tokens in both caches
    mtp_ = "on";
}

void ChatEngine::mem_clear() {
    llama_memory_clear(llama_get_memory(ctx_), true);
    if (ctx_dft_) llama_memory_clear(llama_get_memory(ctx_dft_), true);
}

bool ChatEngine::mem_rm(size_t n) {
    bool ok = n > 0 && llama_memory_seq_rm(llama_get_memory(ctx_), 0, (llama_pos) n, -1);
    if (ok && ctx_dft_) ok = llama_memory_seq_rm(llama_get_memory(ctx_dft_), 0, (llama_pos) n, -1);
    if (!ok) mem_clear();
    return ok;
}

ChatEngine::~ChatEngine() {
    if (tmpls_) common_chat_templates_free(tmpls_);
    if (spec_) common_speculative_free(spec_);
    if (ctx_dft_) llama_free(ctx_dft_);
    if (model_dft_) llama_model_free(model_dft_);
    if (ctx_) llama_free(ctx_);
    if (pool_) ggml_threadpool_free(pool_);
    for (auto * p : tune_pools_) if (p) ggml_threadpool_free(p);
    if (model_) llama_model_free(model_);
}

std::string ChatEngine::info() const {
    char desc[256] = {0};
    llama_model_desc(model_, desc, sizeof(desc));
    json o;
    o["llamaCpp"] = llama_version();
    o["model"] = desc;
    o["params"] = llama_model_n_params(model_);
    o["sizeBytes"] = llama_model_size(model_);
    o["nCtx"] = llama_n_ctx(ctx_);
    o["nCtxTrain"] = llama_model_n_ctx_train(model_);
    o["kvType"] = kv_type_used_;
    o["threads"] = threads_;
    if (threads_batch_ != threads_) o["promptThreads"] = threads_batch_;
    if (lora_) o["loraScale"] = cfg_.lora_scale;
    if (!mask_.empty()) o["cpuMask"] = cpu_list(mask_);
    if (!tune_.empty()) o["tune"] = json::parse(tune_);
    o["backend"] = cfg_.n_gpu_layers > 0 ? "llama.cpp-vulkan" : "llama.cpp-cpu";
    if (cfg_.n_gpu_layers > 0) o["gpuLayers"] = cfg_.n_gpu_layers;
    if (!mtp_.empty()) {
        o["mtp"] = mtp_;
        if (spec_) o["mtpDraft"] = cfg_.mtp_n_max;
    }
    return o.dump();
}

/**
 * The thread tuner: times each of tune_variants() on a short fixed workload (one 32-token prompt batch, then one
 * warm-up and six timed single-token steps) in two rounds after one untimed pass, the second round in reverse order,
 * and keeps the fastest for each phase on its own: decode (single tokens) and the prompt (batches), each 3% better
 * than the configured threads or those (tune_pick). It runs at load and again before a request when the CPUs this
 * thread may use have changed. Only thread counts and CPUs change, never the arithmetic, so answers stay the same.
 * At most ~20 s; the KV cache is cleared after. stop is asked before each timed step.
 */
void ChatEngine::tune(const std::function<bool()> & stop) {
    const auto t_begin = std::chrono::steady_clock::now();
    tuned_for_ = allowed_cpu_ids();
    const std::vector<CpuFreq> cpus = allowed_cpus();
    const std::vector<TuneVariant> vs = tune_variants(cpus, cfg_.n_threads);
    std::vector<int> allowed;
    for (const auto & c : cpus) allowed.push_back(c.cpu);
    json rep;
    rep["allowedCpus"] = cpu_list(allowed);

    // a pool per variant; the configured one unpinned (its threads go where the scheduler puts them, as before)
    std::vector<ggml_threadpool *> pools(vs.size(), nullptr);
    for (size_t i = 0; i < vs.size(); i++) pools[i] = pinned_pool(vs[i].threads, vs[i].cpus);
    auto * mem = llama_get_memory(ctx_);
    auto apply = [&](size_t d, size_t p) {
        if (pools[d] && pools[p]) llama_attach_threadpool(ctx_, pools[d], pools[p]);
        else llama_detach_threadpool(ctx_);
        llama_set_n_threads(ctx_, vs[d].threads, vs[p].threads);
        if (ctx_dft_) llama_set_n_threads(ctx_dft_, vs[d].threads, vs[p].threads);
        mask_ = vs[d].cpus; // thread 0 (the caller) runs decode steps with the decode threads
        threads_ = vs[d].threads;
        threads_batch_ = vs[p].threads;
    };
    std::vector<std::vector<TuneSample>> samples(vs.size());
    const llama_vocab * vocab = llama_model_get_vocab(model_);
    std::vector<int32_t> toks = common_tokenize(vocab,
        "The quick brown fox jumps over the lazy dog while the five boxing wizards jump quickly; "
        "a journey of a thousand miles begins with a single step, and every step counts.", true, false);
    while (!toks.empty() && toks.size() < 40) toks.push_back(toks[toks.size() % 8]);
    using ms = std::chrono::duration<double, std::milli>;
    const int64_t saved_ticket = ticket_.exchange(INT64_MAX); // llama.cpp is not aborted while tuning: stop ends it between two steps
    bool stopped = false;
    if (vs.size() >= 2 && toks.size() >= 40) {
        auto round = [&](size_t i, TuneSample & out) {
            apply(i, i);
            PinCaller pin(mask_);
            llama_memory_clear(mem, true);
            auto t0 = std::chrono::steady_clock::now();
            if (llama_decode(ctx_, llama_batch_get_one(toks.data(), 32)) != 0) return false;
            out.prefill_ms = ms(std::chrono::steady_clock::now() - t0).count() / 32;
            std::vector<double> steps;
            for (int k = 0; k < 7; k++) {
                if (stop && stop()) { stopped = true; return false; }
                t0 = std::chrono::steady_clock::now();
                if (llama_decode(ctx_, llama_batch_get_one(toks.data() + 32 + k, 1)) != 0) return false;
                if (k > 0) steps.push_back(ms(std::chrono::steady_clock::now() - t0).count());
            }
            std::sort(steps.begin(), steps.end());
            out.decode_ms = (steps[2] + steps[3]) / 2;
            return true;
        };
        bool over = false;
        { TuneSample warm; over = !round(0, warm); } // untimed: pages the mapped weights in for every variant
        for (int r = 0; r < 2 && !over; r++) {
            for (size_t k = 0; k < vs.size() && !over; k++) {
                size_t i = r == 0 ? k : vs.size() - 1 - k;
                if (!pools[i]) continue;
                TuneSample s;
                if (round(i, s)) samples[i].push_back(s);
                over = stopped || ms(std::chrono::steady_clock::now() - t_begin).count() > 20000;
            }
        }
    }
    if (stopped) { // half a comparison is none
        for (auto & s : samples) s.clear();
        tuned_for_.clear();
    }
    const size_t d = tune_pick(samples, &TuneSample::decode_ms), p = tune_pick(samples, &TuneSample::prefill_ms);
    apply(d, p);
    // ggml's CPU backend keeps the last pool it computed with and pauses it when it switches to another, so a pool
    // may be freed only after the backend has moved off it: one single-token step on the chosen decode pool first
    if (!toks.empty()) {
        PinCaller pin(mask_);
        llama_memory_clear(mem, true);
        llama_decode(ctx_, llama_batch_get_one(toks.data(), 1));
    }
    ticket_.store(saved_ticket);
    for (auto * old : tune_pools_) if (old) ggml_threadpool_free(old); // the previous choice (a re-tune)
    tune_pools_.clear();
    for (size_t i = 0; i < pools.size(); i++) {
        if (i == d || i == p) tune_pools_.push_back(pools[i]);
        else if (pools[i]) ggml_threadpool_free(pools[i]);
    }
    mem_clear();
    cached_.clear(); // and nothing of it is public or anyone's any more
    public_cached_ = 0;
    cache_scope_.clear();

    json list = json::array();
    for (size_t i = 0; i < vs.size(); i++) {
        json v;
        v["variant"] = variant_name(vs[i]);
        if (!samples[i].empty()) {
            json pm = json::array(), dm = json::array();
            for (const auto & sm : samples[i]) { pm.push_back(std::round(sm.prefill_ms * 100) / 100); dm.push_back(std::round(sm.decode_ms * 100) / 100); }
            v["prefillMsPerToken"] = pm;
            v["decodeMsPerToken"] = dm;
        }
        list.push_back(v);
    }
    rep["variants"] = list;
    rep["chosen"] = variant_name(vs[d]);
    rep["chosenPrompt"] = variant_name(vs[p]);
    rep["ms"] = (int64_t) ms(std::chrono::steady_clock::now() - t_begin).count();
    if (!tune_.empty()) rep["retunes"] = json::parse(tune_).value("retunes", 0) + 1;
    tune_ = rep.dump();
}

size_t ChatEngine::prefill(const std::vector<int32_t> & tokens, size_t max_keep) {
    // reuse the cached prefix; the last prompt token is always decoded again (its logits start the answer)
    size_t keep = 0;
    while (keep < max_keep && keep < cached_.size() && keep < tokens.size() && cached_[keep] == tokens[keep]) keep++;
    if (keep >= tokens.size()) keep = tokens.size() - 1;
    if (!mem_rm(keep)) keep = 0;
    cached_.assign(tokens.begin(), tokens.begin() + (long) keep);
    common_batch cb;
    if (spec_) cb = common_batch(ctx_);
    for (size_t i = keep; i < tokens.size(); i += (size_t) cfg_.n_batch) {
        size_t n = std::min((size_t) cfg_.n_batch, tokens.size() - i);
        int rc;
        if (spec_) { // the drafter follows every batch the target decodes (it reads the target's hidden states)
            cb.clear();
            for (size_t k = 0; k < n; k++) cb.add(tokens[i + k], (llama_pos) (i + k), 0, false);
            rc = llama_process(ctx_, LLAMA_PROCESS_TYPE_DECODE, cb.get());
            if (rc == 0 && !common_speculative_process(spec_, cb)) rc = -100;
        } else {
            llama_batch b = llama_batch_get_one(const_cast<int32_t *>(tokens.data() + i), (int32_t) n);
            rc = llama_decode(ctx_, b);
        }
        if (rc != 0) {
            mem_clear();
            cached_.clear();
            if (cancelled()) throw EngineError(499, "cancelled", "cancelled");
            throw EngineError(500, "internal", "llama_decode failed on the prompt (" + std::to_string(rc) + ")");
        }
        cached_.insert(cached_.end(), tokens.begin() + (long) i, tokens.begin() + (long) (i + n));
    }
    return keep;
}

void ChatEngine::keep_only(size_t n) {
    n = std::min(n, cached_.size());
    if (n == cached_.size()) return;
    if (!mem_rm(n)) cached_.clear();
    else cached_.resize(n);
}

std::string ChatEngine::complete(const std::string & request_json, const ChunkSink * sink, int64_t ticket, const std::string & scope) {
    std::lock_guard<std::mutex> lock(run_mu_);
    // the app moved between CPU sets (Android: foreground service 0-5 <-> on screen 0-7): time the choices again first
    if (tuning_ && allowed_cpu_ids() != tuned_for_) tune([&]() { return ticket <= cancel_upto_.load(); });
    PinCaller pin(mask_); // ggml's thread 0 is this thread: on the mask while it computes, unpinned again after
    ticket_.store(ticket);
    if (cancelled()) throw EngineError(499, "cancelled", "cancelled"); // cancelled before it got here
    const auto t_start = std::chrono::steady_clock::now();

    // Strict JSON only, and at most kMaxDepth levels: deeper documents are refused while parsing, before anything
    // recursive (dump, the chat template) sees them. The Java side checks the same bound first.
    json body;
    try {
        json::parser_callback_t depth_cap = [](int depth, json::parse_event_t, json &) {
            if (depth > kMaxDepth) throw EngineError(400, "bad_request", "body: JSON nested deeper than " + std::to_string(kMaxDepth) + " levels");
            return true;
        };
        body = json::parse(request_json, depth_cap);
    } catch (const EngineError &) {
        throw;
    } catch (const std::exception &) {
        throw EngineError(400, "bad_request", "body is not valid JSON");
    }
    if (!body.is_object()) throw EngineError(400, "bad_request", "body must be a JSON object");
    if (!body.contains("messages") || !body["messages"].is_array() || body["messages"].empty())
        throw EngineError(400, "bad_request", "messages: required, a non-empty array");

    // ---- request -> template inputs (as llama-server's oaicompat_chat_params_parse) ----
    common_chat_templates_inputs inputs;
    common_chat_session session;
    try {
        auto caps = common_chat_templates_get_caps(tmpls_);
        inputs.messages = common_chat_msgs_parse_oaicompat(common_json::parse(body["messages"].dump()));
        json tools = body.contains("tools") && body["tools"].is_array() ? body["tools"] : json::array();
        inputs.tools = common_chat_tools_parse_oaicompat(common_json::parse(tools.dump()));
        std::string tool_choice = "auto";
        if (body.contains("tool_choice") && body["tool_choice"].is_string()) tool_choice = body["tool_choice"].get<std::string>();
        inputs.tool_choice = common_chat_tool_choice_parse_oaicompat(tool_choice);
        inputs.parallel_tool_calls = opt<bool>(body, "parallel_tool_calls", caps.at("supports_parallel_tool_calls").get<bool>());
        inputs.use_jinja = true;
        inputs.add_generation_prompt = true;
        inputs.reasoning_format = COMMON_REASONING_FORMAT_AUTO;
        inputs.enable_thinking = true;
        if (body.contains("response_format") && body["response_format"].is_object()) {
            const json & rf = body["response_format"];
            std::string type = opt<std::string>(rf, "type", "text");
            json schema;
            if (type == "json_object") schema = rf.contains("schema") ? rf["schema"] : json::object();
            else if (type == "json_schema") schema = rf.contains("json_schema") ? rf["json_schema"].value("schema", json::object()) : rf.value("schema", json::object());
            else if (type != "text") throw EngineError(400, "bad_request", "response_format.type must be text, json_object or json_schema");
            if (schema.is_object() && schema.empty()) schema["type"] = "object";
            if (!schema.is_null()) inputs.json_schema = schema.dump();
        }
        if (body.contains("chat_template_kwargs") && body["chat_template_kwargs"].is_object()) {
            for (const auto & it : body["chat_template_kwargs"].items()) inputs.chat_template_kwargs[it.key()] = it.value().dump();
        }
        auto et = inputs.chat_template_kwargs.find("enable_thinking");
        if (et != inputs.chat_template_kwargs.end()) {
            if (et->second == "true") inputs.enable_thinking = true;
            else if (et->second == "false") inputs.enable_thinking = false;
            else throw EngineError(400, "bad_request", "chat_template_kwargs.enable_thinking must be a boolean");
        }
        if (body.contains("reasoning_effort") && body["reasoning_effort"].is_string()) {
            std::string re = body["reasoning_effort"].get<std::string>();
            if (re == "none") { inputs.enable_thinking = false; inputs.chat_template_kwargs.erase("reasoning_effort"); }
            else if (!re.empty()) inputs.chat_template_kwargs["reasoning_effort"] = json(re).dump();
        }
        session = common_chat_session(tmpls_, llama_model_get_vocab(model_), inputs);
    } catch (const EngineError &) {
        throw;
    } catch (const std::exception & ex) {
        throw EngineError(400, "bad_request", std::string("messages: ") + ex.what());
    }

    const llama_vocab * vocab = llama_model_get_vocab(model_);
    std::vector<int32_t> prompt = common_tokenize(vocab, session.prompt().str(), true, true);
    const int n_ctx = (int) llama_n_ctx(ctx_);
    if (prompt.empty()) throw EngineError(400, "bad_request", "empty prompt");
    if ((int) prompt.size() >= n_ctx)
        throw EngineError(400, "bad_request", "the prompt is " + std::to_string(prompt.size()) + " tokens, the context " + std::to_string(n_ctx));

    int max_tokens = opt<int>(body, "max_completion_tokens", opt<int>(body, "max_tokens", cfg_.max_tokens));
    if (max_tokens < 1) throw EngineError(400, "bad_request", "max_tokens must be at least 1");
    max_tokens = std::min(max_tokens, cfg_.max_tokens);

    std::vector<std::string> stops = session.additional_stops();
    if (body.contains("stop")) {
        const json & st = body["stop"];
        if (st.is_string()) stops.push_back(st.get<std::string>());
        else if (st.is_array()) for (const auto & s : st) if (s.is_string() && !s.get<std::string>().empty()) stops.push_back(s.get<std::string>());
    }
    stops.erase(std::remove_if(stops.begin(), stops.end(), [](const std::string & s) { return s.empty(); }), stops.end());

    common_params_sampling sp;
    sp.temp = opt<float>(body, "temperature", sp.temp);
    sp.top_p = opt<float>(body, "top_p", sp.top_p);
    sp.top_k = opt<int>(body, "top_k", sp.top_k);
    sp.min_p = opt<float>(body, "min_p", sp.min_p);
    sp.penalty_present = opt<float>(body, "presence_penalty", sp.penalty_present);
    sp.penalty_freq = opt<float>(body, "frequency_penalty", sp.penalty_freq);
    sp.penalty_repeat = opt<float>(body, "repeat_penalty", sp.penalty_repeat);
    if (body.contains("seed") && body["seed"].is_number_integer()) sp.seed = (uint32_t) body["seed"].get<int64_t>();
    session.apply_sampling(sp);
    common_sampler_ptr smpl(common_sampler_init(model_, sp));
    if (!smpl) throw EngineError(400, "bad_request", "cannot build the sampler (grammar)");

    const std::string id = "chatcmpl-" + random_id(32);
    const int64_t created = (int64_t) std::time(nullptr);
    const std::string model_name = opt<std::string>(body, "model", "");
    auto chunk = [&](const json & delta, const json & finish) {
        json c;
        c["id"] = id; c["object"] = "chat.completion.chunk"; c["created"] = created; c["model"] = model_name;
        c["choices"] = json::array({json{{"index", 0}, {"delta", delta}, {"finish_reason", finish}}});
        if (!(*sink)(c.dump(-1, ' ', false, json::error_handler_t::replace))) cancel(ticket);
    };

    // ---- prompt ----
    // KV reuse between requests by scope (see complete() in the header): the same scope reuses the whole common
    // prefix; any other request only public tokens an earlier unscoped hub job left (never the owner's conversation
    // or a sealed caller's messages, system messages included), and an unscoped hub job also leaves only those.
    const bool owner = scope == "owner", hub = !owner, unscoped = scope.empty();
    const bool same = !unscoped && scope == cache_scope_;
    const size_t reusable = hub ? public_prefix(tmpls_, vocab, inputs, prompt) : prompt.size();
    size_t max_keep;
    if (same) max_keep = prompt.size();
    else if (owner) max_keep = std::min(public_cached_, cached_.size());
    else max_keep = std::min({reusable, public_cached_, cached_.size()});
    size_t reused = 0;
    struct After {
        ChatEngine * e; size_t reusable; bool unscoped; const size_t & reused; const std::string & scope;
        ~After() {
            if (unscoped) { e->keep_only(reusable); e->public_cached_ = e->cached_.size(); e->cache_scope_.clear(); return; }
            // only an unscoped hub job (whose text the hub sees anyway) publishes a prefix: the owner's and a sealed
            // caller's own system messages and tools never become public, so no later scope can time them
            e->public_cached_ = std::min({e->public_cached_, reused, e->cached_.size()});
            e->cache_scope_ = e->cached_.empty() ? std::string() : scope;
        }
    } after{this, reusable, unscoped, reused, scope};
    llama_perf_context_reset(ctx_);
    const auto t_prompt = std::chrono::steady_clock::now();
    // with the drafter the last prompt token goes into the first draft check (it starts the answer there)
    const bool mtp = spec_ && prompt.size() >= 2;
    reused = mtp ? prefill(std::vector<int32_t>(prompt.begin(), prompt.end() - 1), max_keep) : prefill(prompt, max_keep);
    const int n_prompt_decoded = (int) (prompt.size() - reused);
    const auto t_gen = std::chrono::steady_clock::now();
    auto t_first = t_gen; // when the first answer token was sampled (time to first token: t_start to here)
    if (sink) chunk(json{{"role", "assistant"}, {"content", nullptr}}, nullptr);

    // ---- generate ----
    std::string text;               // everything generated (with preserved special tokens), for stop strings
    common_chat_input pending;      // generated, not yet fed to the parser (held back: stop prefix, split UTF-8)
    size_t fed = 0;                 // bytes of text fed to the parser
    common_chat_msg prev;           // last parsed message (for stream diffs)
    prev.role = "assistant";
    std::vector<std::string> tool_ids;
    auto with_ids = [&](common_chat_msg m) { m.set_tool_call_ids(tool_ids, [] { return random_id(24); }); return m; };
    std::string finish = "length";
    int n_gen = 0;
    const int budget = std::min(max_tokens, n_ctx - (int) prompt.size());
    int n_drafted = 0, n_accepted = 0;
    // one answer token, already sampled and accepted by the sampler: false when the answer ends at it (end of
    // generation or a stop string; then it is not part of the answer)
    auto emit = [&](llama_token tok) {
        if (n_gen == 0 && t_first == t_gen) t_first = std::chrono::steady_clock::now();
        if (llama_vocab_is_eog(vocab, tok)) { finish = "stop"; return false; }
        n_gen++;
        bool special = sp.preserved_tokens.count(tok) > 0;
        std::string piece = common_token_to_piece(ctx_, tok, special);
        text += piece;
        pending.append(piece, tok);

        size_t stop_at = std::string::npos;
        for (const auto & st : stops) {
            size_t from = text.size() >= piece.size() + st.size() ? text.size() - piece.size() - st.size() + 1 : 0;
            size_t p = text.find(st, from);
            if (p != std::string::npos && p < stop_at) stop_at = p;
        }
        if (stop_at != std::string::npos) {
            size_t drop = text.size() - stop_at;          // bytes of the stop string and after
            pending.truncate(pending.size() > drop ? pending.size() - drop : 0);
            text.resize(stop_at);
            finish = "stop";
            return false;
        }
        if (sink) {
            size_t hold = std::max(stop_prefix_tail(text, stops), utf8_incomplete_tail(text));
            if (pending.size() > hold) {
                size_t n = pending.size() - hold;
                const common_chat_msg & cur = session.feed(pending.substr(0, n));
                pending = pending.substr(n);
                fed += n;
                common_chat_msg msg = with_ids(cur);
                for (const auto & d : common_chat_msg_diff::compute_diffs(prev, msg)) chunk(diff_to_delta(d), nullptr);
                prev = msg;
            }
        }
        return true;
    };
    auto failed = [&](int rc, const char * what) {
        mem_clear();
        cached_.clear();
        if (cancelled()) throw EngineError(499, "cancelled", "cancelled");
        throw EngineError(500, "internal", std::string(what) + " failed (" + std::to_string(rc) + ")");
    };
    if (mtp) {
        // speculative decoding: each step checks [last token, draft...] in one target batch; the target's sampler
        // keeps the drafts it agrees with and adds one token of its own, so the answer is the one without drafts
        llama_token id_last = prompt.back();
        common_speculative_begin(spec_, 0, cached_);
        common_batch bt(ctx_);
        std::vector<llama_token> draft;
        bool done = false;
        while (!done && n_gen < budget) {
            if (cancelled()) throw EngineError(499, "cancelled", "cancelled");
            const size_t n_past = cached_.size();
            draft.clear();
            int n_max = std::min({cfg_.mtp_n_max, budget - n_gen - 1, n_ctx - (int) n_past - 2});
            if (n_max > 0) {
                auto & dp = common_speculative_get_draft_params(spec_, 0);
                dp = common_speculative_draft_params{};
                dp.drafting = true;
                dp.n_max = n_max;
                dp.pos0 = (llama_pos) n_past;
                dp.id_last = id_last;
                dp.prompt = &cached_;
                dp.result = &draft;
                common_speculative_draft(spec_);
                if (draft.size() > (size_t) n_max) draft.resize((size_t) n_max);
                llama_memory_seq_rm(llama_get_memory(ctx_dft_), 0, (llama_pos) n_past, -1); // the drafter's own steps
            }
            bt.clear();
            bt.add(id_last, (llama_pos) n_past, 0, true);
            for (size_t k = 0; k < draft.size(); k++) bt.add(draft[k], (llama_pos) (n_past + 1 + k), 0, true);
            int rc = llama_process(ctx_, LLAMA_PROCESS_TYPE_DECODE, bt.get());
            if (rc != 0) failed(rc, "llama_decode");
            if (!common_speculative_process(spec_, bt)) failed(-100, "the drafter step");
            std::vector<llama_token> ids = common_sampler_sample_and_accept_n(smpl.get(), ctx_, draft);
            common_speculative_accept(spec_, 0, (uint16_t) (ids.size() - 1));
            n_drafted += (int) draft.size();
            n_accepted += (int) ids.size() - 1;
            cached_.push_back(id_last); // decoded at n_past
            for (size_t k = 0; k < ids.size(); k++) {
                if (!emit(ids[k])) { done = true; break; }
                if (k + 1 < ids.size()) cached_.push_back(ids[k]); // an accepted draft: already decoded
                else id_last = ids[k];                              // the target's own token: decoded next step
                if (n_gen >= budget) { done = true; break; }
            }
            if (!mem_rm(cached_.size())) cached_.clear(); // drop the drafts that were not taken
        }
    } else {
        std::vector<int32_t> one(1);
        while (n_gen < budget) {
            if (cancelled()) throw EngineError(499, "cancelled", "cancelled");
            llama_token tok = common_sampler_sample(smpl.get(), ctx_, -1);
            common_sampler_accept(smpl.get(), tok, true);
            if (!emit(tok)) break;
            one[0] = tok;
            int rc = llama_decode(ctx_, llama_batch_get_one(one.data(), 1));
            if (rc != 0) failed(rc, "llama_decode");
            cached_.push_back(tok);
        }
        // the drafter did not follow these steps: its cache no longer matches the target's
        if (spec_) { mem_clear(); cached_.clear(); }
    }
    if (cancelled()) throw EngineError(499, "cancelled", "cancelled");
    (void) fed;

    common_chat_msg msg;
    try { msg = with_ids(session.finish(pending)); } catch (const std::exception & ex) {
        throw EngineError(500, "internal", std::string("cannot parse the answer: ") + ex.what());
    }
    if (!msg.tool_calls.empty()) finish = "tool_calls";
    if (sink) {
        for (const auto & d : common_chat_msg_diff::compute_diffs(prev, msg)) chunk(diff_to_delta(d), nullptr);
        chunk(json::object(), finish);
    }
    const auto t_end = std::chrono::steady_clock::now();
    auto ms = [](auto a, auto b) { return std::chrono::duration<double, std::milli>(b - a).count(); };
    const double prompt_ms = ms(t_prompt, t_gen), gen_ms = ms(t_gen, t_end);
    const int n_prompt_eval = (int) prompt.size(); // prompt tokens of the request (llama-server's usage.prompt_tokens)

    json message = json::parse(msg.to_json_oaicompat().dump());
    json out;
    out["id"] = id;
    out["object"] = "chat.completion";
    out["created"] = created;
    out["model"] = model_name;
    out["choices"] = json::array({json{{"index", 0}, {"message", message}, {"finish_reason", finish}}});
    out["usage"] = json{{"prompt_tokens", n_prompt_eval}, {"completion_tokens", n_gen}, {"total_tokens", n_prompt_eval + n_gen}};
    out["timings"] = json{
        {"cache_n", (int) reused}, {"prompt_n", n_prompt_decoded}, {"prompt_ms", prompt_ms},
        {"prompt_per_second", prompt_ms > 0 ? n_prompt_decoded * 1000.0 / prompt_ms : 0.0},
        {"predicted_n", n_gen}, {"predicted_ms", gen_ms},
        {"predicted_per_second", gen_ms > 0 ? n_gen * 1000.0 / gen_ms : 0.0},
        {"draft_n", n_drafted}, {"draft_n_accepted", n_accepted},
        {"ttft_ms", ms(t_start, t_first == t_gen ? t_end : t_first)},
        {"total_ms", ms(t_start, t_end)}};
    return out.dump(-1, ' ', false, json::error_handler_t::replace);
}

} // namespace kinherd
