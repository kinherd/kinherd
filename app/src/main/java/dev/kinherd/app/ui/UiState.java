// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.lang.reflect.Field;
import java.lang.reflect.Modifier;
import java.util.Collections;
import java.util.List;

/**
 * Everything the screens show, already decided: which screen, which banner, which chip. Built by
 * {@link GatewayPresenter} from a {@link GatewayInput}; the Android views only map enums to string resources and
 * colors. Two states with the same {@link #digest} render identically, so observers are told only about real changes.
 */
public final class UiState {
    public enum Screen { WELCOME, DEVICE_CODE, WAITING, HOME }

    public enum Tone { GOOD, BUSY, WARN, ERROR, NEUTRAL, INFO }

    public enum Banner { SERVING, PROTECTED, PENDING, CONNECTING, RECONNECTING, NO_NETWORK, TOKEN_REJECTED, PAUSED, STARTING, START_FAILED, HUB_MODE, LOCAL_ONLY }

    public enum LinkState { CONNECTED, PENDING, CONNECTING, RECONNECTING, OFFLINE, STOPPED }

    public enum ModelState { LOADED, LOADING, UNLOADED, ERROR }

    /** A chat model: engine off, failed to load, loading, loaded, or refused by the revocation list. */
    public enum ChatState { OFF, NOT_LOADED, LOADING, LOADED, REVOKED }

    /** The on-device chat endpoint (127.0.0.1 only). */
    public enum EndpointState { OFF, LISTENING, PORT_IN_USE }

    /** "Local ✓" (never left the LAN), "Not on your network", or not known (an older hub did not say). */
    public enum JobPath { LOCAL, CLOUD, UNKNOWN }

    public enum RecipeChip { APPLIED, UPDATE, FAILED, APPLYING, QUEUED, NOT_APPLIED, SKIPPED, INTERRUPTED }

    /** Why a recipe failed, when it can be said in plain words (the raw notes stay under Details), or what it waits for. */
    public enum RecipeProblem { NONE, UNTRUSTED_KEY, NOT_READY, DOWNLOAD, OTHER, WAITS_UNMETERED, WAITS_HUB }

    public final Screen screen;
    public final Banner banner;
    public final Tone tone;
    /** Seconds for RECONNECTING ("retrying in 8 s"). */
    public final long bannerSeconds;
    /** Raw detail under the banner (start-up error, LAN address), or null. */
    public final String bannerDetail;
    public final boolean servingEnabled;
    public final Connection connection;
    public final DirectCard direct;
    /** Owner protections card (hub-linked nodes), else null. */
    public final ProtectionsCard protections;
    public final List<ModelRow> models;
    /** Chat models card (phone build with chat packages), else null. */
    public final ChatCard chat;
    /** The model question after a pairing, else null. */
    public final ModelOffer offer;
    public final List<RecipeRow> recipes;
    public final boolean showEnableAutoApply, recipesVisible;
    public final int otherRecipes;
    public final String recipeError;
    public final DeviceCard device;
    public final List<String> notes;
    public final List<PeerRow> peers;
    public final PairingProgress pairing;
    public final SettingsState settings;
    /** Recent jobs, newest first (at most {@link GatewayPresenter#MAX_JOBS}); empty: none yet. */
    public final List<JobRow> jobs;
    /** Equality key over every displayed field. */
    public final transient String digest;

    UiState(Screen screen, Banner banner, Tone tone, long bannerSeconds, String bannerDetail, boolean servingEnabled, Connection connection,
            DirectCard direct, List<ModelRow> models, List<RecipeRow> recipes, boolean showEnableAutoApply, boolean recipesVisible, int otherRecipes,
            String recipeError, DeviceCard device, List<String> notes, List<PeerRow> peers, PairingProgress pairing, SettingsState settings,
            ProtectionsCard protections, List<JobRow> jobs) {
        this(screen, banner, tone, bannerSeconds, bannerDetail, servingEnabled, connection, direct, models, recipes, showEnableAutoApply,
                recipesVisible, otherRecipes, recipeError, device, notes, peers, pairing, settings, protections, jobs, null, null);
    }

    UiState(Screen screen, Banner banner, Tone tone, long bannerSeconds, String bannerDetail, boolean servingEnabled, Connection connection,
            DirectCard direct, List<ModelRow> models, List<RecipeRow> recipes, boolean showEnableAutoApply, boolean recipesVisible, int otherRecipes,
            String recipeError, DeviceCard device, List<String> notes, List<PeerRow> peers, PairingProgress pairing, SettingsState settings,
            ProtectionsCard protections, List<JobRow> jobs, ChatCard chat, ModelOffer offer) {
        this.chat = chat;
        this.offer = offer;
        this.protections = protections;
        this.jobs = Collections.unmodifiableList(jobs);
        this.screen = screen; this.banner = banner; this.tone = tone; this.bannerSeconds = bannerSeconds; this.bannerDetail = bannerDetail;
        this.servingEnabled = servingEnabled; this.connection = connection; this.direct = direct;
        this.models = Collections.unmodifiableList(models); this.recipes = Collections.unmodifiableList(recipes);
        this.showEnableAutoApply = showEnableAutoApply; this.recipesVisible = recipesVisible; this.otherRecipes = otherRecipes;
        this.recipeError = recipeError; this.device = device; this.notes = Collections.unmodifiableList(notes);
        this.peers = Collections.unmodifiableList(peers); this.pairing = pairing; this.settings = settings;
        this.digest = digestOf(this);
    }

    /** The model row with this id, or null. */
    public ModelRow model(String id) {
        for (ModelRow m : models) if (m.id.equals(id)) return m;
        return null;
    }

    @Override public boolean equals(Object o) { return o instanceof UiState && ((UiState) o).digest.equals(digest); }

    @Override public int hashCode() { return digest.hashCode(); }

    public static final class Connection {
        public String hubName, hubHost, nodeName;
        public LinkState state;
        public long backoffSeconds;
        /** Whole minutes connected (minutes, so the digest changes at most once a minute). */
        public long connectedMinutes;
        public Problems.Link problem;
        public String rawError;
        public long served, failed, busy;
        public int inFlight;
    }

    public static final class JobRow {
        public String model;
        /** Path detail for the second line (hub-lan, hub-public, direct-lan, ipc, …), or null. */
        public String detail;
        public JobPath path;
        public long atMs, ms;
        public int status;
        public boolean ok;
    }

    public static final class ProtectionsCard {
        public boolean serving, requireCharging, requireScreenOff, allowMetered, hasBattery;
        public int idleMinutes;
        public String pauseAtThermal;
        public List<String> reasons;
        /** The pause reasons as codes (translated in {@link Texts#pauseReason}), in the same order. */
        public List<dev.kinherd.app.lifecycle.OwnerProtections.Reason> codes;
        public long resumeMinutes;
    }

    public static final class DirectCard {
        public boolean enabled, serving;
        public String endpoint, error;
        public int port, ticketKeys, pendingUsage;
        /** Jobs served directly since start (2xx), and through the hub link (relayed); -1 relayed: no hub link. */
        public long served, relayed = -1;
        /** The direct listener reported counts (the core runs); else no jobs row. */
        public boolean counted;
    }

    public static final class ModelRow {
        public String id, title, version, task, backend, p50, p90, error, sha256, sha256Short, signedBy, input, output, tweakSource;
        public ModelState state;
        public Formatters.Accelerator accelerator;
        public boolean signed;
        public int samples, queue, memoryMB;
        public long jobs, failures, loads;
        public List<String> skipped, accelerators, knownIssues, recipeTitles;
        /** Applied recipe settings: {key, value} pairs. */
        public List<String[]> tweaks;
    }

    public static final class ChatCard {
        public boolean engineOn;
        public EndpointState endpoint;
        /** "127.0.0.1:8089". */
        public String address;
        public int port;
        public List<ChatRow> rows;
    }

    public static final class ChatRow {
        public String id, version, error;
        public ChatState state;
        public int contextSize;
        /** "12.3" tokens per second of the last answer, or null before one. */
        public String tokensPerSecond;
        /** False: it serves its owner only, whatever the hub lists. */
        public boolean signed;
    }

    public static final class RecipeRow {
        public String id, title, author, detail;
        public int version;
        public RecipeChip chip;
        public RecipeProblem problem = RecipeProblem.NONE;
        /** {@code retries}: it failed and is tried again without a tap. */
        public boolean canApply, retries;
        public List<String> knownIssues, prerequisites;
    }

    public static final class DeviceCard {
        public String title, soc, ram, os, abi, runtime, appVersion;
        public int cpus;
        public boolean hasBattery, charging, television;
        public int batteryPct;
        /** On battery power devices without the battery-optimisation exemption: suggest it. */
        public boolean suggestExemption;
    }

    public static final class PeerRow {
        public String name, url;
        public boolean up, discovered, node;
    }

    public static final class SettingsState {
        public boolean paired, servingEnabled, keepAwake, directEnabled, autoApply, canEditConfig, hasBattery, exempt, chatEngine, chatEngineAvailable;
        public int directPort;
        /** Hub-offered publisher keys waiting for a decision / ignored (Settings row; dashboard reminder when pending). */
        public int keysPending, keysIgnored;
        /** Paired, nothing trusted and no offer on record: Settings can ask the hub for its keys again. */
        public boolean canAskHubForKeys;
        public String hubName, hubHost, appVersion, runtime;
        /** The owner protections to edit (hub-linked nodes), else null. */
        public ProtectionsCard protections;
    }

    // ---- digest ----

    static String digestOf(Object o) {
        StringBuilder b = new StringBuilder(512);
        append(b, o, 0);
        return b.toString();
    }

    private static void append(StringBuilder b, Object o, int depth) {
        if (o == null) { b.append('~'); return; }
        if (o instanceof String || o instanceof Number || o instanceof Boolean || o instanceof Enum || o instanceof Character) {
            b.append(o).append('|');
            return;
        }
        if (o instanceof Object[]) {
            b.append('[');
            for (Object x : (Object[]) o) append(b, x, depth + 1);
            b.append(']');
            return;
        }
        if (o instanceof Iterable) {
            b.append('[');
            for (Object x : (Iterable<?>) o) append(b, x, depth + 1);
            b.append(']');
            return;
        }
        if (o instanceof PairingProgress) { // value class with private-ish fields: use its own equality fields
            PairingProgress p = (PairingProgress) o;
            b.append(p.phase).append(p.deviceFlow).append(p.hub).append(p.hubName).append(p.userCode).append(p.verificationUrl)
                    .append(p.verificationUrlComplete).append(p.expiresAtMs).append(p.intervalSec).append(p.error).append('|');
            return;
        }
        if (depth > 6) { b.append('?'); return; }
        b.append('{');
        for (Field f : o.getClass().getFields()) {
            int m = f.getModifiers();
            if (Modifier.isStatic(m) || Modifier.isTransient(m)) continue;
            try { append(b, f.get(o), depth + 1); } catch (IllegalAccessException e) { b.append('!'); }
        }
        b.append('}');
    }
}
