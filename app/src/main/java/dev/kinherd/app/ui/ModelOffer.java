// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.ArrayList;
import java.util.List;

import dev.kinherd.app.model.ModelManifest;

/**
 * The question on the home screen after a pairing: does the owner want the model that the hub's recipe has for this
 * device? Asked until it is answered, and only while automatic recipes are off and the device has no model. No Android
 * types; covered by ModelOfferTest.
 */
public final class ModelOffer {
    public enum Kind {
        /** The hub has answered and has no recipe with a model that this app can run on this device. */
        NONE_YET,
        /** A model is there, but this network is metered and the owner does not allow those. */
        NEEDS_UNMETERED,
        READY
    }

    public final Kind kind;
    /** The recipe to apply, null for {@link Kind#NONE_YET}. */
    public final String recipeId;
    public final List<GatewayInput.PackageIn> packages;
    public final List<String> prerequisites;
    /** READY on a metered network, which the owner allows. */
    public final boolean metered;
    public final boolean chatEngine;

    private ModelOffer(Kind kind, GatewayInput.RecipeIn r, boolean metered, boolean chatEngine) {
        this.kind = kind;
        recipeId = r == null ? null : r.id;
        packages = r == null ? List.of() : new ArrayList<>(r.packages);
        prerequisites = r == null ? List.of() : new ArrayList<>(r.prerequisites);
        this.metered = metered;
        this.chatEngine = chatEngine;
    }

    /** What to show now, or null: nothing to ask, or the hub has not told everything yet. */
    static ModelOffer of(GatewayInput in) {
        if (!open(in)) return null;
        GatewayInput.RecipeIn r = candidate(in);
        if (r == null) {
            for (GatewayInput.RecipeIn x : in.recipes) if (fits(x, in)) return null; // its key is not trusted: the Recipes card asks about that
            return new ModelOffer(Kind.NONE_YET, null, false, false);
        }
        for (GatewayInput.PackageIn p : r.packages) if (p.task == null) return null;
        boolean allowed = in.protections != null && in.protections.allowMetered;
        return new ModelOffer(in.metered && !allowed ? Kind.NEEDS_UNMETERED : Kind.READY, r, in.metered && allowed, in.chatEngine);
    }

    /** The recipe the question is about: the hub's best one that this app can apply; null when there is nothing to ask. */
    public static GatewayInput.RecipeIn candidate(GatewayInput in) {
        if (open(in)) for (GatewayInput.RecipeIn r : in.recipes) if (r.trusted && fits(r, in)) return r;
        return null;
    }

    private static boolean open(GatewayInput in) {
        if (!in.offerModel || in.autoApplyRecipes || !in.recipesListed || !GatewayPresenter.approved(in)) return false;
        if (!in.models.isEmpty() || !in.chats.isEmpty()) return false;
        for (GatewayInput.RecipeIn r : in.recipes) {
            if (r.packages.isEmpty()) continue;
            UiState.RecipeChip c = GatewayPresenter.recipeChip(r);
            if (c != UiState.RecipeChip.NOT_APPLIED && c != UiState.RecipeChip.FAILED && c != UiState.RecipeChip.SKIPPED) return false; // applied, or on its way
        }
        return true;
    }

    private static boolean fits(GatewayInput.RecipeIn r, GatewayInput in) {
        if (r.packages.isEmpty() || (r.flavor != null && !r.flavor.equals(in.device.flavor))) return false;
        if (GatewayPresenter.recipeChip(r) == UiState.RecipeChip.SKIPPED) return false;
        for (GatewayInput.PackageIn p : r.packages) if (p.task != null && !runs(p.task, in.chatEngineAvailable)) return false;
        return true;
    }

    private static boolean runs(String task, boolean chat) {
        for (ModelManifest.Task t : ModelManifest.Task.values()) if (t.wire.equals(task)) return t != ModelManifest.Task.CHAT || chat;
        return false; // newer than this app
    }

    /** Download size in MB (10^6 bytes), rounded up. */
    public long megabytes() {
        long b = 0;
        for (GatewayInput.PackageIn p : packages) b += p.bytes;
        return (b + 999_999) / 1_000_000;
    }

    /** The models' names, for the button's description. */
    public String names() {
        List<String> n = new ArrayList<>();
        for (GatewayInput.PackageIn p : packages) n.add(p.name);
        return String.join(", ", n);
    }
}
