// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.chat;

import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.util.List;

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

        public Options(int queueSize, int endpointPort, File privateDir, int timeoutSeconds) { this(queueSize, endpointPort, privateDir, timeoutSeconds, null); }

        public Options(int queueSize, int endpointPort, File privateDir, int timeoutSeconds, java.util.function.BiPredicate<String, String> revoked) {
            this.queueSize = queueSize; this.endpointPort = endpointPort; this.privateDir = privateDir; this.timeoutSeconds = timeoutSeconds;
            this.revoked = revoked;
        }
    }

    interface Log { void line(String s); }

    /** True when {@code id} is one of these chat models. */
    boolean has(String id);

    /** The installed version of chat model {@code id}, or null. */
    String version(String id);

    /** The models' hello / heartbeat entries ({@code task: "chat"}, backend, state). */
    JSONArray models();

    /** Runs one OpenAI chat completion body the hub relayed (blocking, no streaming). */
    Result run(String id, byte[] body);

    /**
     * Why the on-device endpoint is not running (e.g. "chat endpoint: port 8089 in use"; its token file is then
     * removed), or null when it runs.
     */
    String endpointProblem();

    /** Stops the endpoint and frees the engines. */
    void close();

    /** The implementation class of the phone build; absent from the TV build. */
    String IMPL = "dev.kinherd.app.llm.ChatHost";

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
