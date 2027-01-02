// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.util.List;
import java.util.function.Consumer;

/** Which question the home screen asks after a pairing. */
public class ModelOfferTest {
    /** A phone right after its first pairing: approved, the hub has sent its recipes and told about the package. */
    private static GatewayInput fresh(GatewayInput.RecipeIn... recipes) {
        GatewayInput in = new GatewayInput();
        in.configured = true; in.servingEnabled = true; in.serviceRunning = true; in.coreRunning = true;
        in.link = new GatewayInput.Link();
        in.link.state = "CONNECTED"; in.link.hubName = "home-hub"; in.link.url = "wss://hub.example.com/v1/nodes/connect";
        in.protections = new GatewayInput.Protections();
        in.device.flavor = "litert2";
        in.chatEngineAvailable = true;
        in.offerModel = true;
        in.recipesListed = true;
        in.recipes.addAll(List.of(recipes));
        return in;
    }

    private static GatewayInput.RecipeIn recipe(String id, String task, long bytes) {
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = id; r.title = id; r.version = 2; r.trusted = true;
        GatewayInput.PackageIn p = new GatewayInput.PackageIn();
        p.id = id + "-model"; p.version = "1"; p.name = id.toUpperCase(java.util.Locale.ROOT); p.task = task; p.bytes = bytes;
        r.modelIds.add(p.id);
        r.packages.add(p);
        return r;
    }

    private static GatewayInput.RecipeIn clip() { return recipe("clip", "image-embedding", 611_000_001); }

    private static ModelOffer with(Consumer<GatewayInput> change) {
        GatewayInput in = fresh(clip());
        change.accept(in);
        return ModelOffer.of(in);
    }

    @Test public void offersTheHubsFirstRecipe() {
        ModelOffer o = ModelOffer.of(fresh(clip(), recipe("mnv3", "image-classification", 5_000_000)));
        assertEquals(ModelOffer.Kind.READY, o.kind);
        assertEquals("clip", o.recipeId);
        assertEquals(612, o.megabytes());
        assertEquals("CLIP", o.names());
        assertFalse(o.metered);
    }

    @Test public void addsUpTheModelsOfOneRecipe() {
        GatewayInput.RecipeIn two = clip();
        two.packages.addAll(recipe("mnv3", "image-classification", 4_000_000).packages);
        ModelOffer o = ModelOffer.of(fresh(two));
        assertEquals(616, o.megabytes());
        assertEquals("CLIP, MNV3", o.names());
    }

    @Test public void onAMeteredNetworkAsksForAnotherUnlessTheOwnerAllowsIt() {
        assertEquals(ModelOffer.Kind.NEEDS_UNMETERED, with(in -> in.metered = true).kind);
        ModelOffer o = with(in -> { in.metered = true; in.protections.allowMetered = true; });
        assertEquals(ModelOffer.Kind.READY, o.kind);
        assertTrue(o.metered);
        assertFalse(with(in -> in.protections.allowMetered = true).metered);
    }

    @Test public void saysSoWhenTheHubHasNoModelForThisDevice() {
        assertEquals(ModelOffer.Kind.NONE_YET, ModelOffer.of(fresh()).kind);
        GatewayInput.RecipeIn settingsOnly = clip();
        settingsOnly.packages.clear();
        assertEquals(ModelOffer.Kind.NONE_YET, ModelOffer.of(fresh(settingsOnly)).kind);
        GatewayInput.RecipeIn tv = clip();
        tv.flavor = "nnapi";
        assertEquals(ModelOffer.Kind.NONE_YET, ModelOffer.of(fresh(tv)).kind);
        assertEquals("the next recipe that fits", "mnv3", ModelOffer.of(fresh(tv, recipe("mnv3", "image-classification", 1))).recipeId);
        assertEquals(ModelOffer.Kind.NONE_YET, ModelOffer.of(fresh(recipe("new", "speech", 1))).kind);
        GatewayInput in = fresh(recipe("gemma", "chat", 2_490_000_000L));
        assertEquals(ModelOffer.Kind.READY, ModelOffer.of(in).kind);
        in.chatEngineAvailable = false;
        assertEquals(ModelOffer.Kind.NONE_YET, ModelOffer.of(in).kind);
    }

    @Test public void waitsForTheHub() {
        assertNull("no list yet", with(in -> in.recipesListed = false));
        assertNull("not approved", with(in -> in.link.pending = true));
        assertNull("no link", with(in -> in.link.state = "BACKOFF"));
        assertNull("no core", with(in -> in.link = null));
        assertNull("size not known yet", with(in -> in.recipes.get(0).packages.get(0).task = null));
    }

    @Test public void theKeyQuestionComesFirst() {
        assertNull(with(in -> in.recipes.get(0).trusted = false));
        GatewayInput.RecipeIn other = clip();
        other.trusted = false;
        assertEquals("mnv3", ModelOffer.of(fresh(other, recipe("mnv3", "image-classification", 1))).recipeId);
    }

    @Test public void asksNothingOnceAnsweredOrWhenAModelIsThere() {
        assertNull("answered, or paired long ago", with(in -> in.offerModel = false));
        assertNull("automatic recipes", with(in -> in.autoApplyRecipes = true));
        assertNull("a model", with(in -> in.models.add(new GatewayInput.Model())));
        assertNull("a chat model", with(in -> in.chats.add(new GatewayInput.Chat())));
        for (String activity : new String[]{"queued", "applying: downloading"}) assertNull(activity, with(in -> in.recipes.get(0).activity = activity));
        for (String outcome : new String[]{"applied", "applying"}) assertNull(outcome, with(in -> {
            in.recipes.get(0).outcome = outcome;
            in.recipes.get(0).outcomeVersion = 1;
        }));
        assertEquals("an earlier try failed", ModelOffer.Kind.READY, with(in -> in.recipes.get(0).outcome = "failed").kind);
    }

    /** The hub is asked about the packages of exactly the recipe that is then shown. */
    @Test public void theCandidateIsKnownBeforeItsSize() {
        GatewayInput in = fresh(clip());
        in.recipes.get(0).packages.get(0).task = null;
        assertEquals("clip", ModelOffer.candidate(in).id);
        in.offerModel = false;
        assertNull(ModelOffer.candidate(in));
    }

    @Test public void theScreenHearsOfAChange() {
        UiState ready = GatewayPresenter.present(fresh(clip()), PairingProgress.IDLE);
        assertEquals("clip", ready.offer.recipeId);
        GatewayInput in = fresh(clip());
        in.metered = true;
        assertNotEquals(ready.digest, GatewayPresenter.present(in, PairingProgress.IDLE).digest);
        in.offerModel = false;
        assertNull(GatewayPresenter.present(in, PairingProgress.IDLE).offer);
    }
}
