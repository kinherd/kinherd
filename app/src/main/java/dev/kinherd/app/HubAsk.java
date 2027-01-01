// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import java.util.concurrent.Executor;
import java.util.function.BiConsumer;

/**
 * A question to the hub asked by an action. Only the request waits on {@code net}, for as long as the hub takes; the
 * answer comes back on {@code actions}, where the other actions run too, so what it changes is never mixed with theirs.
 * Other actions may have run meanwhile: {@code then} checks again what it relies on.
 */
final class HubAsk {
    interface Request<T> { T send() throws Exception; }

    private final Executor net, actions;

    HubAsk(Executor net, Executor actions) { this.net = net; this.actions = actions; }

    /** {@code then} gets the answer, or null and why there is none. */
    <T> void ask(Request<T> request, BiConsumer<T, Exception> then) {
        net.execute(() -> {
            T answer = null;
            Exception failed = null;
            try { answer = request.send(); } catch (Exception e) { failed = e; }
            T a = answer;
            Exception f = failed;
            actions.execute(() -> then.accept(a, f));
        });
    }
}
