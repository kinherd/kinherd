// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.trust.CanonicalJson;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Deque;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.function.BooleanSupplier;
import java.util.function.LongSupplier;
import java.util.function.Supplier;

/**
 * The node's recipe side of the hub link, living for the whole process (it survives the core restarts a recipe
 * causes). Receives {@code {"type":"recipes","recipes":[…]}} (pushed by the hub after hello and on changes, or fetched
 * from {@code GET /v1/recipes/match}), keeps the ones whose {@code match} fits this device for the status screen,
 * and applies them one at a time on its worker: automatically ({@code autoApplyRecipes}) once per recipe version,
 * or on a tap. Frames for the hub ({@code recipeStatus}, {@code benchmark}) wait in an outbox while the link is down
 * (e.g. during the reload) and go out after the next {@code welcome}.
 */
public final class RecipeManager implements HubLink.Extension {
    /** Seconds after a welcome without a recipes push before the node asks {@code GET /v1/recipes/match} itself. */
    public static final int FETCH_AFTER_SEC = 15;
    private static final int OUTBOX = 64;

    /** {@code GET /v1/recipes/match} body: {@code {"recipes":[…]}} or a bare array. */
    public interface Fetcher { String fetch() throws Exception; }

    /** One recipe as the status screen shows it. */
    public static final class Entry {
        public final Recipe recipe;
        /** Null when it matches this device. */
        public final String mismatch;
        Entry(Recipe recipe, String mismatch) { this.recipe = recipe; this.mismatch = mismatch; }
    }

    private final RecipeStore store;
    private final Supplier<RecipeApplier.Env> env;
    private final BooleanSupplier autoApply;
    private final ScheduledExecutorService worker;
    private final LongSupplier clock;
    private volatile Fetcher fetcher;
    private volatile java.util.function.Consumer<String> trustHandler;
    private volatile RevocationHandler revocationHandler;
    private volatile java.util.function.Function<Recipe, String> revoked = r -> null;

    /** The revocation side of the hub link (docs/REVOCATION.md): its frames, and each welcome. */
    public interface RevocationHandler {
        /** A {@code {"type":"revocations"}} frame, on the worker (after any trust frame before it). */
        void frame(String text);
        /** A welcome on the hub link (fetch the list now). */
        default void welcomed(HubLink link) {}
    }

    // guarded by this
    private final List<Entry> entries = new ArrayList<>();
    private final List<String> invalid = new ArrayList<>();
    private final Set<String> queued = new LinkedHashSet<>();
    private final Deque<String> outbox = new ArrayDeque<>();
    private HubLink link;
    private String applying, step, lastError;
    private long pushes, welcomes;

    public RecipeManager(RecipeStore store, Supplier<RecipeApplier.Env> env, BooleanSupplier autoApply, ScheduledExecutorService worker,
                         LongSupplier clock) {
        this.store = store; this.env = env; this.autoApply = autoApply; this.worker = worker; this.clock = clock;
    }

    public void setFetcher(Fetcher f) { fetcher = f; }

    /**
     * Handles {@code {"type":"trust"}} frames (signed publisher trust updates) on the worker, so a trust update the
     * hub sends before its recipes is applied before those recipes are verified.
     */
    public void setTrustHandler(java.util.function.Consumer<String> h) { trustHandler = h; }

    public void setRevocationHandler(RevocationHandler h) { revocationHandler = h; }

    /**
     * Why a recipe is revoked by the signed revocation list ("revoked by list serial N"), or null: such a recipe is
     * listed as not matching, never applied automatically, and refused on a tap or when it is about to apply.
     */
    public void setRevokedCheck(java.util.function.Function<Recipe, String> f) { revoked = f == null ? r -> null : f; }

    public RecipeStore store() { return store; }

    // ---- hub link ----

    @Override public void welcomed(HubLink l) {
        long w;
        synchronized (this) {
            link = l;
            w = ++welcomes;
        }
        flush();
        RevocationHandler rh = revocationHandler;
        if (rh != null) try { rh.welcomed(l); } catch (RuntimeException ignored) {}
        if (fetcher != null) try {
            worker.schedule(() -> {
                synchronized (this) { if (welcomes != w || pushes > 0) return; }
                refresh();
            }, FETCH_AFTER_SEC, TimeUnit.SECONDS);
        } catch (RejectedExecutionException ignored) {}
    }

    @Override public void message(HubLink l, String type, String text) {
        java.util.function.Consumer<String> th = trustHandler;
        if ("trust".equals(type) && th != null) {
            try { worker.execute(() -> th.accept(text)); } catch (RejectedExecutionException ignored) {}
            return;
        }
        RevocationHandler rh = revocationHandler;
        if ("revocations".equals(type) && rh != null) {
            try { worker.execute(() -> rh.frame(text)); } catch (RejectedExecutionException ignored) {}
            return;
        }
        if (!"recipes".equals(type)) return;
        synchronized (this) { pushes++; }
        offer(text);
    }

    /** Sends {@code frame} on the current link, or queues it until the next welcome. */
    public void send(String frame) {
        HubLink l;
        synchronized (this) {
            l = link;
            if (!outbox.isEmpty() || l == null) { enqueue(frame); return; }
        }
        if (!l.send(frame)) synchronized (this) { enqueue(frame); }
    }

    private void enqueue(String frame) {
        if (outbox.size() >= OUTBOX) outbox.pollFirst();
        outbox.addLast(frame);
    }

    private void flush() {
        while (true) {
            HubLink l;
            String f;
            synchronized (this) {
                l = link;
                f = outbox.peekFirst();
                if (l == null || f == null) return;
            }
            if (!l.send(f)) return;
            synchronized (this) { if (outbox.peekFirst() == f) outbox.pollFirst(); }
        }
    }

    // ---- recipes ----

    /** Asks the hub for this node's recipes ({@code GET /v1/recipes/match}); runs on the worker. */
    public void refresh() {
        Fetcher f = fetcher;
        if (f == null) return;
        try {
            worker.execute(() -> {
                try { offer(f.fetch()); }
                catch (Exception e) { synchronized (this) { lastError = "fetching recipes: " + e.getMessage(); } }
            });
        } catch (RejectedExecutionException ignored) {}
    }

    /** Takes a recipes frame or {@code /v1/recipes/match} answer, re-matches locally and auto-applies what is due. */
    public void offer(String text) {
        List<Object> docs;
        Map<String, List<String>> provision = new java.util.LinkedHashMap<>(); // "recipeId@version" -> provision request ids
        try {
            Object v = CanonicalJson.parse(text);
            Object list = v instanceof Map ? ((Map<?, ?>) v).get("recipes") : v;
            Object pl = v instanceof Map ? ((Map<?, ?>) v).get("provision") : null;
            if (pl instanceof List) for (Object p : (List<?>) pl) { // provision requests this node opted in to (docs/PROVISION.md)
                if (!(p instanceof Map)) continue;
                Object req = ((Map<?, ?>) p).get("request"), rid = ((Map<?, ?>) p).get("recipe"), ver = ((Map<?, ?>) p).get("version");
                int version = ver instanceof CanonicalJson.Num && ((CanonicalJson.Num) ver).literal.matches("[1-9][0-9]{0,8}")
                        ? Integer.parseInt(((CanonicalJson.Num) ver).literal) : -1; // the parser keeps numbers as literals
                if (req instanceof String && PROVISION_ID.matcher((String) req).matches() && rid instanceof String && version > 0)
                    provision.computeIfAbsent(rid + "@" + version, k -> new ArrayList<>()).add((String) req);
            }
            if (!(list instanceof List)) throw new CanonicalJson.JsonException("no \"recipes\" list");
            @SuppressWarnings("unchecked") List<Object> l = (List<Object>) list;
            docs = l;
        } catch (CanonicalJson.JsonException e) {
            synchronized (this) { lastError = "bad recipes message: " + e.getMessage(); }
            return;
        }
        RecipeApplier.Env e = env.get();
        DeviceFacts d = e == null ? null : e.device();
        List<Entry> fresh = new ArrayList<>();
        List<String> bad = new ArrayList<>();
        for (Object o : docs) {
            if (!(o instanceof Map)) { bad.add("a recipe that is not an object"); continue; }
            @SuppressWarnings("unchecked") Map<String, Object> doc = (Map<String, Object>) o;
            try {
                Recipe r = Recipe.parse(doc);
                String why = revoked.apply(r);
                fresh.add(new Entry(r, why != null ? why : d == null ? "device unknown" : RecipeMatcher.mismatch(r, d)));
            } catch (Recipe.RecipeException x) { bad.add(x.getMessage()); }
        }
        List<Recipe> due = new ArrayList<>();
        boolean auto = autoApply.getAsBoolean();
        synchronized (this) {
            entries.clear();
            entries.addAll(fresh);
            invalid.clear();
            invalid.addAll(bad);
            lastError = null;
            if (auto) for (Entry x : fresh) {
                if (x.mismatch != null) continue;
                RecipeStore.Outcome oc = store.outcome(x.recipe.id);
                if (oc == null || oc.version != x.recipe.version) due.add(x.recipe);
            }
        }
        for (Recipe r : due) enqueue(r);
        // add-on recipes of provision requests: applied only for requests the owner opted in to ON THIS DEVICE (the
        // store's consent, never the hub's word alone), without autoApplyRecipes, once per request and version; a
        // failed or interrupted one is tried again at the next push. Outcomes: "provision:<request>:<recipeId>".
        for (Entry x : fresh) {
            String ref = x.recipe.id + "@" + x.recipe.version;
            List<String> reqs = provision.get(ref);
            if (reqs == null || x.mismatch != null) continue;
            for (String req : reqs) {
                if (!ref.equals(store.consented(req))) continue;
                RecipeStore.Outcome oc = store.outcome(addOnKey(req, x.recipe.id));
                if (oc == null || oc.version != x.recipe.version || transientFailure(oc)) enqueueAddOn(x.recipe, req);
            }
        }
    }

    static String addOnKey(String request, String recipeId) { return PROVISION_PREFIX + request + ":" + recipeId; }

    /**
     * An add-on outcome worth another try at the next push: an apply that never finished ("applying" after a crash),
     * no node yet, or a download / reload error. A missed benchmark expectation, a skip (adapter, flavor, device) or
     * a signature failure stays as it is (trust changes retry those through {@link #trustChanged()}).
     */
    static boolean transientFailure(RecipeStore.Outcome o) {
        if ("applying".equals(o.status)) return true;
        if (!RecipeApplier.FAILED.equals(o.status) || o.notes == null) return false;
        return o.notes.equals("node not ready") || o.notes.startsWith("package ") || o.notes.startsWith("reload: ");
    }

    /** Store key prefix of an add-on recipe's outcome. */
    static final String PROVISION_PREFIX = "provision:";
    private static final java.util.regex.Pattern PROVISION_ID = java.util.regex.Pattern.compile("[A-Za-z0-9_-]{1,64}");

    private void enqueueAddOn(Recipe r, String request) {
        String key = addOnKey(request, r.id);
        synchronized (this) {
            if (!queued.add(key)) return;
            store.record(key, r.version, "applying", "", clock.getAsLong(), r.signedBy);
        }
        try {
            worker.execute(() -> runAddOn(r, request));
        } catch (RejectedExecutionException e) {
            synchronized (this) { queued.remove(key); }
        }
    }

    private void runAddOn(Recipe r, String request) {
        String key = addOnKey(request, r.id);
        if (!(r.id + "@" + r.version).equals(store.consented(request))) { // withdrawn while it waited: nothing runs
            synchronized (this) { queued.remove(key); }
            store.dropOutcome(key); // the "applying" its enqueue recorded
            return;
        }
        RecipeApplier.Env e = env.get();
        synchronized (this) { applying = key; step = "starting"; }
        RecipeApplier.Outcome o = null;
        String why = revoked.apply(r);
        if (why == null) {
            try { o = e == null ? null : new RecipeApplier(e).apply(r, request); }
            catch (RuntimeException x) { synchronized (this) { lastError = key + ": " + x; } }
        } else {
            send(dev.kinherd.app.node.NodeProtocol.recipeStatus(r.id, r.version, RecipeStore.REVOKED, why, request));
        }
        synchronized (this) {
            String status = why != null ? RecipeStore.REVOKED : o == null ? RecipeApplier.FAILED : o.status;
            String notes = why != null ? why : o == null ? "node not ready" : o.notes;
            store.record(key, r.version, status, notes, clock.getAsLong(), r.signedBy);
            queued.remove(key);
            applying = null;
            step = null;
        }
    }

    /** A failure only because the recipe's signing key was not trusted (yet): worth another try once trust changes. */
    public static boolean untrustedKey(RecipeStore.Outcome o) {
        return o != null && RecipeApplier.FAILED.equals(o.status) && o.notes != null && o.notes.startsWith(RecipeApplier.SIGNATURE_NOTE);
    }

    /**
     * {@code trustedPublishers} changed (a Trust tap, or a signed trust update from the hub): recipes that failed only
     * because their key was not trusted lose that outcome, so they show as not applied, and with automatic recipes on
     * they are applied again at once. Runs on the worker, after anything already queued there (a trust frame first).
     */
    public void trustChanged() {
        try {
            worker.execute(() -> {
                List<String> cleared = new ArrayList<>(store.forget(RecipeManager::untrustedKey));
                RecipeApplier.Env e = env.get();
                if (e != null) cleared.addAll(store.dropUntrusted(e.publishers().keyIds(), clock.getAsLong()));
                if (cleared.isEmpty()) return;
                boolean auto = autoApply.getAsBoolean();
                List<Recipe> due = new ArrayList<>();
                synchronized (this) {
                    if (auto) for (Entry x : entries) if (x.mismatch == null && cleared.contains(x.recipe.id)) due.add(x.recipe);
                }
                for (Recipe r : due) enqueue(r);
            });
        } catch (RejectedExecutionException ignored) {}
    }

    /** Applies a listed recipe now (a tap), even if this version was applied or failed before. */
    public boolean apply(String recipeId) {
        Recipe r = null;
        synchronized (this) { for (Entry e : entries) if (e.recipe.id.equals(recipeId)) r = e.recipe; }
        if (r == null) return false;
        enqueue(r);
        return true;
    }

    private void enqueue(Recipe r) {
        synchronized (this) {
            if (!queued.add(r.id)) return;
            store.record(r.id, r.version, "applying", "", clock.getAsLong(), r.signedBy); // so a reconnect during the apply does not start it again
        }
        try {
            worker.execute(() -> run(r));
        } catch (RejectedExecutionException e) {
            synchronized (this) { queued.remove(r.id); }
        }
    }

    private void run(Recipe r) {
        RecipeApplier.Env e = env.get();
        synchronized (this) { applying = r.id; step = "starting"; }
        String why = revoked.apply(r); // a list that came while it was queued
        if (why != null) {
            send(dev.kinherd.app.node.NodeProtocol.recipeStatus(r.id, r.version, RecipeStore.REVOKED, why));
            synchronized (this) {
                store.record(r.id, r.version, RecipeStore.REVOKED, why, clock.getAsLong(), r.signedBy);
                queued.remove(r.id);
                applying = null;
                step = null;
            }
            return;
        }
        RecipeApplier.Outcome o;
        try {
            o = e == null ? null : new RecipeApplier(e).apply(r);
        } catch (RuntimeException x) {
            o = null;
            synchronized (this) { lastError = r.id + ": " + x; }
        }
        synchronized (this) {
            String status = o == null ? RecipeApplier.FAILED : o.status, notes = o == null ? "node not ready" : o.notes;
            if (e != null && r.signedBy != null && !e.publishers().keyIds().contains(r.signedBy.toLowerCase(java.util.Locale.ROOT))
                    && RecipeApplier.APPLIED.equals(status)) { // the key was removed while it applied: never recorded as applied
                status = RecipeStore.REVOKED;
                notes = "signed by publisher key " + r.signedBy + ", which this device no longer trusts";
                for (Recipe.ModelSpec m : r.models) store.putTweaks(m.id, null);
            }
            store.record(r.id, r.version, status, notes, clock.getAsLong(), r.signedBy);
            queued.remove(r.id);
            applying = null;
            step = null;
        }
    }

    /** Called by the Env while applying. */
    public synchronized void progress(Recipe r, String s) { step = s; }

    // ---- status ----

    public synchronized List<Entry> entries() { return Collections.unmodifiableList(new ArrayList<>(entries)); }

    public synchronized boolean busy() { return applying != null || !queued.isEmpty(); }

    /** What is happening to one recipe right now, for the status screen: "applying[: step]", "queued", or null. */
    public synchronized String activity(String recipeId) {
        if (recipeId.equals(applying)) return step == null ? "applying" : "applying: " + step;
        return queued.contains(recipeId) ? "queued" : null;
    }

    /** Text for the status screen: matching recipes with models, prerequisites, known issues and the last outcome. */
    public synchronized String describe() {
        StringBuilder b = new StringBuilder();
        int other = 0;
        for (Entry e : entries) {
            if (e.mismatch != null) { other++; continue; }
            Recipe r = e.recipe;
            b.append("• ").append(r.title).append("  (").append(r.ref()).append(r.author.isEmpty() ? "" : ", by " + r.author).append(")\n");
            if (!r.models.isEmpty()) {
                b.append("    models:");
                for (Recipe.ModelSpec m : r.models)
                    b.append(' ').append(m.id).append(" v").append(m.version).append(m.accelerators.isEmpty() ? "" : " " + m.accelerators);
                b.append('\n');
            }
            if (r.flavor != null) b.append("    flavor: ").append(r.flavor).append('\n');
            for (Recipe.Prerequisite p : r.prerequisites) {
                b.append("    before: ").append(p.title).append('\n');
                for (String s : p.steps) b.append("      - ").append(s).append('\n');
            }
            for (String k : r.knownIssues) b.append("    known issue: ").append(k).append('\n');
            if (r.id.equals(applying)) b.append("    now: ").append(step == null ? "applying" : step).append('\n');
            else if (queued.contains(r.id)) b.append("    queued\n");
            else {
                RecipeStore.Outcome o = store.outcome(r.id);
                if (o != null) b.append("    last: ").append(o.status).append(" (v").append(o.version).append(')')
                        .append(o.notes.isEmpty() ? "" : ": " + o.notes).append('\n');
                else b.append("    not applied yet").append(autoApply.getAsBoolean() ? "" : " (tap Apply)").append('\n');
            }
        }
        if (other > 0) b.append("• ").append(other).append(" recipe(s) from the hub do not match this device\n");
        for (String s : invalid) b.append("• invalid recipe: ").append(s).append('\n');
        if (lastError != null) b.append("• ").append(lastError).append('\n');
        if (b.length() == 0) b.append(pushes == 0 ? "none received yet\n" : "none for this device\n");
        if (!outbox.isEmpty()) b.append("(").append(outbox.size()).append(" message(s) waiting for the hub link)\n");
        return b.toString();
    }
}
