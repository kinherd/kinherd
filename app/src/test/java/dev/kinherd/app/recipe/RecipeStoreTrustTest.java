// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.model.ModelTweaks;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.util.List;

/** Recipe outcomes and tweaks keep their publisher key; a key that is no longer trusted revokes them. */
public class RecipeStoreTrustTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    @Test public void removedKeyRevokesOutcomeAndTweaks() throws Exception {
        File f = new File(tmp.getRoot(), "recipes.json");
        RecipeStore st = new RecipeStore(f);
        ModelTweaks t = ModelTweaks.fromJson(new JSONObject().put("numThreads", 2));
        st.record("r-a", 1, RecipeApplier.APPLIED, "ok", 1, "aaaaaaaaaaaaaaaa");
        st.record("r-c", 1, RecipeApplier.APPLIED, "ok", 1, "cccccccccccccccc");
        st.record("r-old", 1, RecipeApplier.APPLIED, "ok", 1); // from before the signer was kept
        st.putTweaks("m-a", t, "aaaaaaaaaaaaaaaa");
        st.putTweaks("m-c", t, "cccccccccccccccc");
        st.putTweaks("m-old", t); // from before the signer was kept

        assertEquals(List.of("r-old"), st.dropUntrusted(List.of("cccccccccccccccc"), 5));
        RecipeStore again = new RecipeStore(f); // persisted
        for (RecipeStore s : new RecipeStore[]{st, again}) {
            assertEquals(RecipeStore.REVOKED, s.outcome("r-a").status);
            assertTrue(s.outcome("r-a").notes.contains("aaaaaaaaaaaaaaaa"));
            assertEquals(RecipeApplier.APPLIED, s.outcome("r-c").status);
            assertNull(s.outcome("r-old")); // unknown signer: applies again when the hub sends it
            assertFalse(s.tweaks().containsKey("m-old"));
            assertFalse(s.tweaks().containsKey("m-a"));
            assertTrue(s.tweaks().containsKey("m-c"));
        }
        // trusted again: the revoked outcome is forgotten, so the recipe applies again
        assertEquals(List.of("r-a"), again.dropUntrusted(List.of("AAAAAAAAAAAAAAAA".toLowerCase(), "cccccccccccccccc"), 6));
        assertNull(again.outcome("r-a"));
    }
}
