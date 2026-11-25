// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.trust.TestKeys;

import org.junit.Test;

import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.atomic.AtomicReference;

/** A recipe the signed revocation list names is never applied, also when the list comes while it is queued. */
public class RecipeRevokedTest {
    @Test public void revokedRecipeIsListedAsNotMatchingAndRefusedOnApply() throws Exception {
        RecipeApplyTest.FakeEnv env = new RecipeApplyTest.FakeEnv();
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, worker, System::currentTimeMillis);
        AtomicReference<String> revoked = new AtomicReference<>();
        m.setRevokedCheck(r -> "tv".equals(r.id) ? revoked.get() : null);
        revoked.set("revoked by list serial 4");
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + RecipeApplyTest.BODY + "}") + "]}");
        RecipeApplyTest.drain(worker);
        assertEquals("revoked by list serial 4", m.entries().get(0).mismatch);
        assertEquals(null, store.outcome("tv")); // never queued
        assertFalse(env.calls.toString(), env.calls.contains("reload"));
        // a tap queues it; the list is checked again right before it applies
        assertTrue(m.apply("tv"));
        RecipeApplyTest.drain(worker);
        assertEquals(RecipeStore.REVOKED, store.outcome("tv").status);
        assertTrue(env.calls.toString(), env.calls.stream().noneMatch(c -> c.startsWith("install")));
        worker.shutdownNow();
    }
}
