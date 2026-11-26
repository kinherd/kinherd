// SPDX-License-Identifier: Apache-2.0
// In-process chat engine on llama.cpp: one model, one context, one request at a time. It answers OpenAI chat
// completion requests the way llama-server does (chat template, tool calls, reasoning_content, usage, timings), without
// a network listener: the caller hands it a request body and gets the answer (and streamed chunks) back as JSON text.
#pragma once

#include <atomic>
#include <functional>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string>
#include <vector>

struct llama_model;
struct llama_context;
struct common_chat_templates;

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
};

/** Called with each chat.completion.chunk (JSON text). Returning false cancels the request. */
using ChunkSink = std::function<bool(const std::string &)>;

class ChatEngine {
  public:
    /** Loads a GGUF (already checked against its pinned SHA-256 by the caller). Throws EngineError. */
    static std::unique_ptr<ChatEngine> load(const std::string & path, const EngineConfig & cfg);
    ~ChatEngine();

    /**
     * Runs one OpenAI chat completion request (the body the hub relays: no stream fields). With a sink the answer
     * also goes out as chunks while it is generated. Returns the chat.completion object as JSON text. Throws
     * EngineError (status 400 for a bad request, 499 when cancelled, 500 for an engine failure).
     */
    std::string complete(const std::string & request_json, const ChunkSink * sink);

    /** Stops the running request (from any thread); it ends with status 499. */
    void cancel() { cancelled_.store(true); }

    /** Model and engine facts as JSON text (context, KV type, threads, model description, llama.cpp version). */
    std::string info() const;

  private:
    ChatEngine() = default;
    void prefill(const std::vector<int32_t> & tokens);

    llama_model * model_ = nullptr;
    llama_context * ctx_ = nullptr;
    common_chat_templates * tmpls_ = nullptr;
    EngineConfig cfg_;
    std::string kv_type_used_;
    std::vector<int32_t> cached_;       // tokens in the KV cache (sequence 0), for prompt prefix reuse
    std::atomic<bool> cancelled_{false};
    std::mutex run_mu_;                 // one request at a time
};

} // namespace kinherd
