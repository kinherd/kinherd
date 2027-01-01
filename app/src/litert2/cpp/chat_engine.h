// SPDX-License-Identifier: Apache-2.0
// In-process chat engine on llama.cpp: one model, one context, one request at a time. It answers OpenAI chat
// completion requests the way llama-server does (chat template, tool calls, reasoning_content, usage, timings), without
// a network listener: the caller hands it a request body and gets the answer (and streamed chunks) back as JSON text.
#pragma once

#include <atomic>
#include <cstdint>
#include <functional>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string>
#include <vector>

struct llama_model;
struct llama_context;
struct llama_adapter_lora;
struct ggml_threadpool;
struct common_chat_templates;
struct common_speculative;

namespace kinherd {

/** An error answer: HTTP-style status, the node protocol's error code and a message without user content. */
struct EngineError : std::runtime_error {
    int status;
    std::string code;
    EngineError(int status, std::string code, const std::string & msg)
        : std::runtime_error(msg), status(status), code(std::move(code)) {}
};

struct EngineConfig {
    int n_ctx = 4096;          // shared by the prompt and the answer
    int n_threads = 4;         // decode threads (the big cores)
    int n_threads_batch = 4;   // prompt threads
    int n_batch = 512;         // prompt tokens per llama_decode
    std::string kv_type = "q8_0"; // "q8_0" or "f16"
    int max_tokens = 4096;     // cap on max_tokens of one request (and the default when it has none)
    std::string cpu_mask;      // CPUs the engine's threads run on, e.g. "4-7" or "6,7"; empty: the scheduler decides
    int n_gpu_layers = 0;      // layers offloaded to the GPU; > 0 needs a build with a GPU backend (-PllamaVulkan=true)
    std::string lora_path;     // LoRA adapter GGUF (already checked against its pin by the caller); empty: none
    float lora_scale = 1.0f;   // its scale, 0.01..2
    bool tune = false;         // without cpu_mask: time a few thread / CPU choices at load and keep the fastest
    std::string mtp_path;      // MTP drafter GGUF for this model (already checked against its pin); empty: no drafting
    int mtp_n_max = 3;         // tokens the drafter proposes per step, 1..8
    std::function<bool()> stop; // asked on the loading thread while load() runs: true gives the load up; empty: never
};

/** Parses a CPU mask ("4-7", "6,7", "0-1,4-7": CPUs 0..63, ascending) into its CPUs. Throws EngineError. */
std::vector<int> parse_cpu_mask(const std::string & s);

/** Called with each chat.completion.chunk (JSON text). Returning false cancels the request. */
using ChunkSink = std::function<bool(const std::string &)>;

class ChatEngine {
  public:
    /**
     * Loads a GGUF and, with cfg.lora_path, a LoRA adapter for it (both already checked against their pinned SHA-256
     * by the caller). An adapter for another architecture or shape, or an aLoRA, is refused. Throws EngineError
     * (status 499 when cfg.stop ended it).
     */
    static std::unique_ptr<ChatEngine> load(const std::string & path, const EngineConfig & cfg);
    ~ChatEngine();

    /**
     * Runs one OpenAI chat completion request, {@code ticket} being the caller's increasing request number (the body the hub relays: no stream fields). With a sink the answer
     * also goes out as chunks while it is generated. Returns the chat.completion object as JSON text. Throws
     * EngineError (status 400 for a bad request, 499 when cancelled, 500 for an engine failure).
     *
     * {@code scope}: whose request this is, for the KV cache reuse between requests.
     * - "" (an unscoped hub job): the cache is reused only for the public part of the prompt (the chat template's
     *   header and the leading system messages) and only as far as an earlier hub job left it; after the answer the
     *   cache is cut back to that part.
     * - "owner" (the on-device endpoint), or a caller's own scope (a sealed hub job with a cache ticket, "t:<ticket>"):
     *   the whole common prefix with the previous request is reused, but only when that request had the same scope;
     *   otherwise only what an earlier unscoped hub job left of the public part (for a caller: of this prompt's
     *   public part). The cache then keeps this request whole, for the next request of the same scope, and none of
     *   it (not even its system messages) becomes public.
     * A request never reuses (and so can never time) another scope's messages.
     */
    std::string complete(const std::string & request_json, const ChunkSink * sink, int64_t ticket, const std::string & scope = "");

    /**
     * Cancels every request whose ticket is at most {@code upto} (from any thread), also one that has not reached
     * the engine yet; it ends with status 499. Later tickets are not affected, so no flag has to be reset.
     */
    void cancel(int64_t upto) {
        int64_t cur = cancel_upto_.load();
        while (cur < upto && !cancel_upto_.compare_exchange_weak(cur, upto)) {}
    }
    bool cancelled() const { return ticket_.load() <= cancel_upto_.load(); }

    /** Model and engine facts as JSON text (context, KV type, threads, model description, llama.cpp version). */
    std::string info() const;

  private:
    ChatEngine() = default;
    /** Puts tokens in the KV cache, reusing at most max_keep of the cached ones; returns how many were reused. */
    size_t prefill(const std::vector<int32_t> & tokens, size_t max_keep);
    /** Cuts the KV cache back to its first n tokens. */
    void keep_only(size_t n);
    /** Times the thread choices; when stop says so it ends early, on the configured threads, and runs again next time. */
    void tune(const std::function<bool()> & stop);
    /** Loads the MTP drafter of cfg_.mtp_path; on any failure the engine runs without it (mtp_ says why). */
    void init_mtp();
    /** Empties the KV cache (and the drafter's). */
    void mem_clear();
    /** Removes positions n.. from the KV cache (and the drafter's); false when that is not possible (then cleared). */
    bool mem_rm(size_t n);

    llama_model * model_ = nullptr;
    llama_context * ctx_ = nullptr;
    llama_adapter_lora * lora_ = nullptr; // freed with the model
    ggml_threadpool * pool_ = nullptr;    // with a cpu mask: the threads pinned to it (freed after the context)
    std::vector<int> mask_;               // the mask's CPUs, sorted; empty: none
    int threads_ = 0;                     // decode threads in use (the configured ones, or the tuner's)
    int threads_batch_ = 0;               // prompt threads in use
    std::string tune_;                    // the tuner's report (JSON object text), empty when it did not run
    bool tuning_ = false;                 // the tuner runs at load and again when the allowed CPUs change
    std::vector<int> tuned_for_;          // the allowed CPUs the current choice was timed on
    std::vector<ggml_threadpool *> tune_pools_; // the chosen decode / prompt pools (freed after the context)
    llama_model * model_dft_ = nullptr;   // the MTP drafter (null: no drafting)
    llama_context * ctx_dft_ = nullptr;   // its context, paired with ctx_ (reads the target's hidden states)
    common_speculative * spec_ = nullptr; // llama.cpp's speculative state for the drafter
    std::string mtp_;                     // info(): "on" or why the drafter is off; empty when none was configured
    common_chat_templates * tmpls_ = nullptr;
    EngineConfig cfg_;
    std::string kv_type_used_;
    std::vector<int32_t> cached_;       // tokens in the KV cache (sequence 0), for prompt prefix reuse
    size_t public_cached_ = 0;          // how many of cached_ an unscoped hub job left (public): all another scope may reuse
    std::string cache_scope_;           // the scope of the request whose tokens fill cached_ ("": none / unscoped)
    std::atomic<int64_t> ticket_{0};        // ticket of the running request
    std::atomic<int64_t> cancel_upto_{0};   // requests with a ticket up to this one are cancelled
    std::mutex run_mu_;                 // one request at a time
};

} // namespace kinherd
