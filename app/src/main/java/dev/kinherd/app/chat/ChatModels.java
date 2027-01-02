// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.chat;

import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.util.List;
import java.util.Map;

/**
 * The node's chat (GGUF) models: run by the llama.cpp engine of the phone build ({@code litert2}), off unless
 * the owner's gateway.conf sets {@code "chatEngine": true} (a recipe cannot). The TV build ({@code nnapi}) has no implementation:
 * {@link #create} returns null there and chat packages stay unloaded.
 */
public interface ChatModels {
    /** A chat job's answer: status, the chat.completion (or error) JSON, and the token usage for the result frame. */
    final class Result {
        public final int status;
        public final String json;
        /** {@code {"input_tokens","output_tokens"}}, or null. */
        public final JSONObject usage;
        /** Retry-After seconds for 429 / 503, 0 = none. */
        public final int retryAfter;

        public Result(int status, String json, JSONObject usage, int retryAfter) {
            this.status = status; this.json = json; this.usage = usage; this.retryAfter = retryAfter;
        }
    }

    /** Settings from gateway.conf. */
    final class Options {
        /** Jobs that may wait for the engine (gateway.conf queueSize); more are refused with 429 busy. */
        public final int queueSize;
        /** The on-device endpoint's port on 127.0.0.1 (gateway.conf chatEndpointPort). */
        public final int endpointPort;
        /** App-private directory for the endpoint's bearer token file. */
        public final File privateDir;
        public final int timeoutSeconds;
        /**
         * (id, version) → true when the node's current revocation list names the package (checked before every job; a
         * revoked model is unloaded), or null without a list.
         */
        public final java.util.function.BiPredicate<String, String> revoked;
        /** Model id → SHA-256 of the manifest.json its package was loaded from ({@link #manifestSha256}). */
        public final Map<String, String> manifestSums;

        public Options(int queueSize, int endpointPort, File privateDir, int timeoutSeconds) { this(queueSize, endpointPort, privateDir, timeoutSeconds, null); }

        public Options(int queueSize, int endpointPort, File privateDir, int timeoutSeconds, java.util.function.BiPredicate<String, String> revoked) {
            this(queueSize, endpointPort, privateDir, timeoutSeconds, revoked, Map.of());
        }

        public Options(int queueSize, int endpointPort, File privateDir, int timeoutSeconds, java.util.function.BiPredicate<String, String> revoked,
                       Map<String, String> manifestSums) {
            this.queueSize = queueSize; this.endpointPort = endpointPort; this.privateDir = privateDir; this.timeoutSeconds = timeoutSeconds;
            this.revoked = revoked; this.manifestSums = manifestSums;
        }
    }

    interface Log { void line(String s); }

    /** True when {@code id} is one of these chat models. */
    boolean has(String id);

    /** The installed version of chat model {@code id}, or null. */
    String version(String id);

    /**
     * The digest of the signed manifest chat model {@code id} was loaded from, or null: its package is not signed by a
     * trusted key, or its manifest could not be read. Without one the model serves its owner only.
     */
    String manifestSha256(String id);

    /** The models' hello / heartbeat entries ({@code task: "chat"}, backend, state). */
    JSONArray models();

    /** Runs one OpenAI chat completion body the hub relayed (blocking, no streaming). */
    Result run(String id, byte[] body);

    /**
     * {@link #run(String, byte[])} with a live channel: {@code job}'s chunks (when it has a sink) and the hub's cancel.
     * A cancelled job ends with 499 {@code cancelled}.
     */
    default Result run(String id, byte[] body, Job job) { return run(id, body); }

    /** The longest answer another owner gets, in tokens; the node owner's own requests have the package's maxTokens. */
    int OTHER_OWNER_MAX_TOKENS = 400;

    /**
     * A job of another owner: at most {@link #OTHER_OWNER_MAX_TOKENS}, and 429 {@code busy} instead of a wait for the
     * engine, so that the owner's own chat never waits for more than one such answer.
     */
    Result runOther(String id, byte[] body, Job job);

    /**
     * True when the hub path may stream: at least one chat model is loaded (the hello's {@code chat-stream} and
     * {@code cancel} features, docs/NODE_PROTOCOL.md "Chat models and streaming").
     */
    default boolean streams() { return false; }

    /** The models' facts for the status screen, in package order. */
    default java.util.List<Status> status() { return java.util.Collections.emptyList(); }

    /** The endpoint's state for the status screen. */
    default EndpointState endpointState() { return endpointProblem() == null ? EndpointState.LISTENING : EndpointState.PORT_IN_USE; }

    /** The on-device endpoint: listening on 127.0.0.1, or its port taken by another app. */
    enum EndpointState { LISTENING, PORT_IN_USE }

    /** One chat model for the status screen. */
    final class Status {
        /** loading, loaded, failed or revoked. */
        public final String id, version, state, error;
        public final int contextSize;
        /** Decode speed of the last answer (tokens per second), or NaN before the first one. */
        public final double lastTokensPerSecond;

        public Status(String id, String version, String state, String error, int contextSize, double lastTokensPerSecond) {
            this.id = id; this.version = version; this.state = state; this.error = error; this.contextSize = contextSize;
            this.lastTokensPerSecond = lastTokensPerSecond;
        }
    }

    /**
     * A hub job's live channel: where its {@code chat.completion.chunk} objects go (null sink: the answer comes in one
     * piece) and the hub's {@code cancel}. Thread-safe; a cancel before the run starts stops it before the engine.
     */
    final class Job {
        /** Takes one chunk (JSON text); false stops the run (the link went away). */
        public interface Sink { boolean chunk(String json); }

        private final Sink sink;
        private final boolean sealed;
        private Runnable stop;
        private boolean cancelled;

        public Job(Sink sink) { this(sink, false); }

        /** {@code sealed}: the request was opened from a sealed run (only its caller reads the answer). */
        public Job(Sink sink, boolean sealed) { this.sink = sink; this.sealed = sealed; }

        /** True for a sealed run: the engine may then keep a cache scope for its caller (a cache ticket). */
        public boolean sealed() { return sealed; }

        /** The chunk sink, or null when the job does not stream. */
        public Sink sink() { return sink; }

        /**
         * The hub cancelled the run: stops it if it runs, or keeps it from starting. Runs the stop action under this
         * job's lock, so it never reaches a later request once {@link #running} cleared it.
         */
        public synchronized void cancel() {
            if (cancelled) return;
            cancelled = true;
            if (stop != null) stop.run();
        }

        public synchronized boolean cancelled() { return cancelled; }

        /**
         * While the run holds the engine: what a cancel does ({@code stop}), or null when the run is done. Returns
         * false (and keeps nothing) when the job was already cancelled.
         */
        public synchronized boolean running(Runnable stop) {
            if (stop != null && cancelled) return false;
            this.stop = stop;
            return true;
        }
    }

    /**
     * Why the on-device endpoint is not running (e.g. "chat endpoint: port 8089 in use"; its token file is then
     * removed), or null when it runs.
     */
    String endpointProblem();

    /** Stops the endpoint and frees the engines. */
    void close();

    /** The implementation class of the phone build; absent from the TV build. */
    String IMPL = "dev.kinherd.app.llm.ChatHost";

    /** True on a build with the chat runtime (the phone build, litert2). */
    static boolean available() {
        try { Class.forName(IMPL, false, ChatModels.class.getClassLoader()); return true; }
        catch (ClassNotFoundException e) { return false; }
    }

    /**
     * The chat models of this build for {@code pkgs} (chat packages only), or null when this build has no chat
     * runtime. Loading starts in the background; the endpoint starts with it.
     */
    static ChatModels create(List<ModelPackage> pkgs, Options opts, Log log) {
        try {
            Class<?> c = Class.forName(IMPL);
            return (ChatModels) c.getMethod("create", List.class, Options.class, Log.class).invoke(null, pkgs, opts, log);
        } catch (ClassNotFoundException e) {
            return null;
        } catch (ReflectiveOperationException e) {
            Throwable t = e.getCause() == null ? e : e.getCause();
            throw new IllegalStateException("chat runtime: " + t, t);
        }
    }
}
