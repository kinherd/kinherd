// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

/**
 * Pure mapping {@link GatewayInput} + {@link PairingProgress} → {@link UiState}: which screen to show, the status
 * banner, chips and rows. No Android types; covered by GatewayPresenterTest.
 */
public final class GatewayPresenter {
    private GatewayPresenter() {}

    public static UiState present(GatewayInput in, PairingProgress p) {
        PairingProgress pairing = p == null ? PairingProgress.IDLE : p;
        UiState.Screen screen = screen(in, pairing);
        UiState.Banner banner = banner(in);
        UiState.Connection conn = connection(in.link);
        List<UiState.ModelRow> models = new ArrayList<>();
        for (GatewayInput.Model m : in.models) models.add(model(m, in.recipes));
        List<UiState.RecipeRow> recipes = new ArrayList<>();
        for (GatewayInput.RecipeIn r : in.recipes) recipes.add(recipe(r));
        List<UiState.PeerRow> peers = new ArrayList<>();
        for (GatewayInput.PeerIn x : in.peers) {
            UiState.PeerRow r = new UiState.PeerRow();
            r.name = x.name; r.url = x.url; r.up = x.up; r.discovered = x.discovered; r.node = x.node;
            peers.add(r);
        }
        String detail = banner == UiState.Banner.START_FAILED ? in.startError
                : banner == UiState.Banner.HUB_MODE || banner == UiState.Banner.LOCAL_ONLY ? in.lanAddress : null;
        return new UiState(screen, banner, tone(banner), banner == UiState.Banner.RECONNECTING && in.link != null ? in.link.backoffSeconds : 0, detail,
                in.servingEnabled, conn, direct(in), models, recipes, in.link != null && !in.autoApplyRecipes, in.link != null, in.otherRecipes,
                in.recipeError, device(in.device), new ArrayList<>(in.notes), peers, pairing, settings(in), protections(in), jobs(in), chat(in), ModelOffer.of(in));
    }

    /** Recent jobs shown on the dashboard. */
    static final int MAX_JOBS = 8;

    /** The recent-jobs rows: "Local ✓" for ipc / direct-lan / hub-lan, "Not on your network" for any other known path. */
    static List<UiState.JobRow> jobs(GatewayInput in) {
        List<UiState.JobRow> out = new ArrayList<>();
        for (GatewayInput.JobIn j : in.jobs) {
            if (out.size() >= MAX_JOBS) break;
            UiState.JobRow r = new UiState.JobRow();
            r.model = j.model; r.atMs = j.atMs; r.ms = j.ms; r.status = j.status; r.ok = j.status >= 200 && j.status < 300;
            r.path = jobPath(j.path);
            r.detail = j.path;
            out.add(r);
        }
        return out;
    }

    static UiState.JobPath jobPath(String path) {
        if (path == null || path.isEmpty()) return UiState.JobPath.UNKNOWN;
        return dev.kinherd.app.api.RecentJobs.isLocal(path) ? UiState.JobPath.LOCAL : UiState.JobPath.CLOUD;
    }

    /** What the recent jobs have in common: CLOUD when any came from outside the network, LOCAL only when all are known to be local. */
    static UiState.JobPath overall(List<UiState.JobRow> jobs) {
        UiState.JobPath all = UiState.JobPath.LOCAL;
        for (UiState.JobRow j : jobs) {
            if (j.path == UiState.JobPath.CLOUD) return UiState.JobPath.CLOUD;
            if (j.path == UiState.JobPath.UNKNOWN) all = UiState.JobPath.UNKNOWN;
        }
        return all;
    }

    /** Which top-level screen: onboarding, the device-flow code, waiting for approval, or the dashboard. */
    public static UiState.Screen screen(GatewayInput in, PairingProgress p) {
        if (p.deviceFlow && (p.phase == PairingProgress.Phase.REQUESTING_CODE || p.phase == PairingProgress.Phase.SHOWING_CODE
                || p.phase == PairingProgress.Phase.FAILED)) return UiState.Screen.DEVICE_CODE;
        if (!in.configured) return UiState.Screen.WELCOME;
        GatewayInput.Link l = in.link;
        boolean connected = l != null && "CONNECTED".equals(l.state);
        if (connected && l.pending) return UiState.Screen.WAITING;
        if (p.phase == PairingProgress.Phase.PAIRED_PENDING && !(connected && !l.pending)) return UiState.Screen.WAITING;
        return UiState.Screen.HOME;
    }

    /** The pairing flow is done with once the hub link is connected and approved: the progress can be cleared. */
    public static boolean approved(GatewayInput in) {
        return in.link != null && "CONNECTED".equals(in.link.state) && !in.link.pending;
    }

    public static UiState.Banner banner(GatewayInput in) {
        if (in.startError != null) return UiState.Banner.START_FAILED;
        if (!in.servingEnabled && !in.serviceRunning) return UiState.Banner.PAUSED;
        if (!in.coreRunning) return UiState.Banner.STARTING;
        if (in.hubRole) return UiState.Banner.HUB_MODE;
        GatewayInput.Link l = in.link;
        if (l == null) return UiState.Banner.LOCAL_ONLY;
        switch (state(l)) {
            // connected and approved, but the owner protections pause it: say so, never "Serving"
            case CONNECTED: return in.protections != null && !in.protections.serving ? UiState.Banner.PROTECTED : UiState.Banner.SERVING;
            case PENDING: return UiState.Banner.PENDING;
            case CONNECTING: return UiState.Banner.CONNECTING;
            case OFFLINE: return UiState.Banner.NO_NETWORK;
            case RECONNECTING: return Problems.link(l.lastError) == Problems.Link.TOKEN_REJECTED ? UiState.Banner.TOKEN_REJECTED : UiState.Banner.RECONNECTING;
            default: return UiState.Banner.STARTING;
        }
    }

    public static UiState.Tone tone(UiState.Banner b) {
        switch (b) {
            case SERVING: case HUB_MODE: case LOCAL_ONLY: return UiState.Tone.GOOD;
            case CONNECTING: case STARTING: return UiState.Tone.BUSY;
            case PROTECTED: case PENDING: case RECONNECTING: case NO_NETWORK: return UiState.Tone.WARN;
            case TOKEN_REJECTED: case START_FAILED: return UiState.Tone.ERROR;
            default: return UiState.Tone.NEUTRAL;
        }
    }

    static UiState.LinkState state(GatewayInput.Link l) {
        String s = l.state == null ? "" : l.state;
        switch (s) {
            case "CONNECTED": return l.pending ? UiState.LinkState.PENDING : UiState.LinkState.CONNECTED;
            case "CONNECTING": return UiState.LinkState.CONNECTING;
            case "BACKOFF": return UiState.LinkState.RECONNECTING;
            case "OFFLINE": return UiState.LinkState.OFFLINE;
            default: return UiState.LinkState.STOPPED;
        }
    }

    static UiState.Connection connection(GatewayInput.Link l) {
        if (l == null) return null;
        UiState.Connection c = new UiState.Connection();
        c.hubName = l.hubName;
        c.hubHost = Formatters.host(l.url);
        c.nodeName = l.nodeName;
        c.state = state(l);
        c.backoffSeconds = c.state == UiState.LinkState.RECONNECTING ? l.backoffSeconds : 0;
        c.connectedMinutes = c.state == UiState.LinkState.CONNECTED ? l.connectedSeconds / 60 : 0;
        // A stale error from before the current connection is noise once connected.
        boolean up = c.state == UiState.LinkState.CONNECTED || c.state == UiState.LinkState.PENDING;
        c.rawError = up ? null : l.lastError;
        c.problem = Problems.link(c.rawError);
        c.served = l.served; c.failed = l.failed; c.busy = l.busy; c.inFlight = l.inFlight;
        return c;
    }

    static UiState.DirectCard direct(GatewayInput in) {
        if (in.link == null && !in.directConfigured) return null;
        UiState.DirectCard d = new UiState.DirectCard();
        d.enabled = in.directConfigured;
        d.port = in.directPort;
        if (in.direct != null) {
            d.serving = in.direct.serving;
            d.endpoint = in.direct.endpoint;
            d.error = in.direct.error;
            d.ticketKeys = in.direct.ticketKeys;
            d.pendingUsage = in.direct.pendingUsage;
            d.served = in.direct.servedOk;
            d.counted = true;
        }
        d.relayed = in.link == null ? -1 : in.link.served;
        return d;
    }

    /** The chat models card: each package's state, context and last decode speed, and the endpoint; null without any. */
    static UiState.ChatCard chat(GatewayInput in) {
        if (in.chats.isEmpty()) return null;
        UiState.ChatCard c = new UiState.ChatCard();
        c.engineOn = in.chatEngine;
        c.port = in.chatEndpointPort;
        c.address = "127.0.0.1:" + in.chatEndpointPort;
        c.endpoint = !in.chatEngine || in.chatEndpoint == null || "off".equals(in.chatEndpoint) ? UiState.EndpointState.OFF
                : "port_in_use".equals(in.chatEndpoint) ? UiState.EndpointState.PORT_IN_USE : UiState.EndpointState.LISTENING;
        c.rows = new ArrayList<>();
        for (GatewayInput.Chat x : in.chats) {
            UiState.ChatRow r = new UiState.ChatRow();
            r.id = x.id; r.version = x.version; r.contextSize = x.contextSize; r.signed = x.signed;
            r.state = in.chatEngine ? chatState(x.state) : UiState.ChatState.OFF;
            r.error = r.state == UiState.ChatState.NOT_LOADED ? fileNamesOnly(x.error) : null;
            r.tokensPerSecond = Double.isNaN(x.tokensPerSecond) || x.tokensPerSecond <= 0 ? null
                    : String.format(Locale.ROOT, "%.1f", x.tokensPerSecond);
            c.rows.add(r);
        }
        return c;
    }

    private static final java.util.regex.Pattern PATH = java.util.regex.Pattern.compile("(?<![\\w.])/(?:[^/\\s()\"']+/)+([^/\\s()\"']+)");

    /** {@code text} with each absolute path cut to its file name (a load error names the model file, not where it lives). */
    static String fileNamesOnly(String text) {
        return text == null ? null : PATH.matcher(text).replaceAll("$1");
    }

    static UiState.ChatState chatState(String s) {
        if (s == null) return UiState.ChatState.NOT_LOADED;
        switch (s) {
            case "off": return UiState.ChatState.OFF;
            case "loading": return UiState.ChatState.LOADING;
            case "loaded": return UiState.ChatState.LOADED;
            case "revoked": return UiState.ChatState.REVOKED;
            default: return UiState.ChatState.NOT_LOADED;
        }
    }

    static UiState.ModelState modelState(String s) {
        if (s == null) return UiState.ModelState.UNLOADED;
        switch (s.toLowerCase(Locale.ROOT)) {
            case "loaded": return UiState.ModelState.LOADED;
            case "loading": return UiState.ModelState.LOADING;
            case "error": return UiState.ModelState.ERROR;
            default: return UiState.ModelState.UNLOADED;
        }
    }

    static UiState.ModelRow model(GatewayInput.Model m, List<GatewayInput.RecipeIn> recipes) {
        UiState.ModelRow r = new UiState.ModelRow();
        r.id = m.id;
        r.title = m.name == null || m.name.isEmpty() ? m.id : m.name;
        r.version = m.version;
        r.task = m.task;
        r.state = modelState(m.state);
        r.backend = m.backend;
        r.accelerator = Formatters.accelerator(m.backend);
        if (r.accelerator == Formatters.Accelerator.UNKNOWN && !m.accelerators.isEmpty()) // not loaded yet: the preferred one
            r.accelerator = Formatters.accelerator(m.accelerators.get(0));
        r.p50 = Formatters.latency(m.p50);
        r.p90 = Formatters.latency(m.p90);
        r.samples = m.samples;
        r.jobs = Math.max(m.requests, m.runs);
        r.failures = m.failures;
        r.loads = m.loads;
        r.queue = m.queue;
        r.error = m.error;
        r.sha256 = m.sha256;
        r.sha256Short = Formatters.shortHash(m.sha256);
        r.signed = m.signed;
        r.signedBy = m.signatureKeyId != null ? m.signatureKeyId : m.publicKeyId;
        r.input = m.input;
        r.output = m.output;
        r.memoryMB = m.memoryMB;
        r.skipped = new ArrayList<>(m.skipped);
        r.accelerators = new ArrayList<>(m.accelerators);
        r.tweaks = new ArrayList<>(m.tweaks);
        r.tweakSource = m.tweakSource;
        r.knownIssues = new ArrayList<>();
        r.recipeTitles = new ArrayList<>();
        for (GatewayInput.RecipeIn x : recipes)
            if (x.modelIds.contains(m.id)) { r.recipeTitles.add(x.title); r.knownIssues.addAll(x.knownIssues); }
        return r;
    }

    static UiState.RecipeChip recipeChip(GatewayInput.RecipeIn r) {
        if (r.activity != null) return r.activity.startsWith("queued") ? UiState.RecipeChip.QUEUED : UiState.RecipeChip.APPLYING;
        if (r.outcome == null) return UiState.RecipeChip.NOT_APPLIED;
        switch (r.outcome) {
            case "applied": return r.outcomeVersion < r.version ? UiState.RecipeChip.UPDATE : UiState.RecipeChip.APPLIED;
            case "skipped": return UiState.RecipeChip.SKIPPED;
            case "applying": return UiState.RecipeChip.INTERRUPTED; // recorded as started, but nothing runs: the app restarted mid-way
            default: return UiState.RecipeChip.FAILED;
        }
    }

    /**
     * Whether the home screen asks the owner to choose recipes: the device is linked to a hub, automatic recipes are
     * off (as after a first pairing) and no recipe for this device is applied or on its way, so nothing is installed
     * until the owner taps Apply on one (or turns automatic recipes on).
     */
    /** No model on the Models card, but chat models are installed (they have their own card): not "No models yet". */
    public static boolean onlyChatModels(UiState s) {
        return s.models.isEmpty() && s.chat != null && s.chat.rows != null && !s.chat.rows.isEmpty();
    }

    public static boolean chooseRecipes(UiState s) {
        if (!s.recipesVisible || !s.showEnableAutoApply) return false;
        for (UiState.RecipeRow r : s.recipes) {
            if (r.chip == UiState.RecipeChip.APPLIED || r.chip == UiState.RecipeChip.UPDATE || r.chip == UiState.RecipeChip.APPLYING
                    || r.chip == UiState.RecipeChip.QUEUED) return false;
        }
        return true;
    }

    static UiState.RecipeRow recipe(GatewayInput.RecipeIn r) {
        UiState.RecipeRow x = new UiState.RecipeRow();
        x.id = r.id; x.title = r.title; x.author = r.author; x.version = r.version;
        x.chip = recipeChip(r);
        x.canApply = x.chip != UiState.RecipeChip.APPLYING && x.chip != UiState.RecipeChip.QUEUED && x.chip != UiState.RecipeChip.APPLIED;
        x.detail = r.activity != null && r.activity.startsWith("applying: ") ? r.activity.substring("applying: ".length())
                : r.outcomeNotes == null || r.outcomeNotes.isEmpty() ? null : r.outcomeNotes;
        x.problem = x.chip == UiState.RecipeChip.FAILED ? recipeProblem(r.outcomeNotes) : UiState.RecipeProblem.NONE;
        x.retries = x.chip == UiState.RecipeChip.FAILED && r.retries;
        if (r.waiting != null) { // what holds it now, not how its last try ended
            x.problem = dev.kinherd.app.recipe.RecipeApplier.METERED.equals(r.waiting) ? UiState.RecipeProblem.WAITS_UNMETERED : UiState.RecipeProblem.WAITS_HUB;
            x.detail = null;
        }
        x.knownIssues = new ArrayList<>(r.knownIssues);
        x.prerequisites = new ArrayList<>(r.prerequisites);
        return x;
    }

    /** The plain-words kind of a recipe failure from its notes ("signature: …", "node not ready", "package …"). */
    static UiState.RecipeProblem recipeProblem(String notes) {
        if (notes == null || notes.isEmpty()) return UiState.RecipeProblem.OTHER;
        String n = notes.toLowerCase(Locale.ROOT);
        if (n.startsWith(dev.kinherd.app.recipe.RecipeApplier.SIGNATURE_NOTE) && n.contains("untrusted key")) return UiState.RecipeProblem.UNTRUSTED_KEY;
        if (n.startsWith("node not ready") || n.contains("gateway is not running") || n.contains("not linked to a hub")) return UiState.RecipeProblem.NOT_READY;
        if (n.startsWith("package ")) return UiState.RecipeProblem.DOWNLOAD;
        return UiState.RecipeProblem.OTHER;
    }

    static UiState.DeviceCard device(GatewayInput.Device d) {
        UiState.DeviceCard c = new UiState.DeviceCard();
        String man = d.manufacturer == null ? "" : d.manufacturer, model = d.model == null ? "" : d.model;
        // "Google Pixel 7 Pro", but "Pixel 7 Pro" not "Google Google Pixel": skip the maker when the model repeats it
        c.title = model.toLowerCase(Locale.ROOT).startsWith(man.toLowerCase(Locale.ROOT)) || man.isEmpty() ? model
                : capitalize(man) + " " + model;
        c.soc = d.soc; c.ram = Formatters.memory(d.ramMB); c.os = d.os; c.abi = d.abi; c.cpus = d.cpus;
        c.runtime = d.flavor; c.appVersion = d.appVersion;
        c.hasBattery = d.batteryPct >= 0; c.batteryPct = d.batteryPct; c.charging = d.charging; c.television = d.television;
        c.suggestExemption = c.hasBattery && !d.ignoringBatteryOptimizations;
        return c;
    }

    static UiState.ProtectionsCard protections(GatewayInput in) {
        GatewayInput.Protections p = in.protections;
        if (p == null) return null;
        UiState.ProtectionsCard c = new UiState.ProtectionsCard();
        c.serving = p.serving; c.requireCharging = p.requireCharging; c.requireScreenOff = p.requireScreenOff; c.allowMetered = p.allowMetered;
        c.hasBattery = p.hasBattery; c.idleMinutes = p.idleMinutes; c.pauseAtThermal = p.pauseAtThermal;
        c.reasons = new ArrayList<>(p.reasons); c.codes = new ArrayList<>(p.codes); c.resumeMinutes = p.resumeMinutes;
        return c;
    }

    static UiState.SettingsState settings(GatewayInput in) {
        UiState.SettingsState s = new UiState.SettingsState();
        s.paired = in.configured && in.link != null;
        s.servingEnabled = in.servingEnabled;
        s.keepAwake = in.keepAwake;
        s.chatEngine = in.chatEngine;
        s.chatEngineAvailable = in.chatEngineAvailable;
        s.directEnabled = in.directConfigured;
        s.directPort = in.directPort;
        s.autoApply = in.autoApplyRecipes;
        s.keysPending = in.offeredKeysPending;
        s.keysIgnored = in.offeredKeysIgnored;
        s.canAskHubForKeys = s.paired && in.noTrustedPublisher && s.keysPending + s.keysIgnored == 0;
        s.canEditConfig = in.configured;
        s.hasBattery = in.device.batteryPct >= 0;
        s.exempt = in.device.ignoringBatteryOptimizations;
        s.hubName = in.link == null ? null : in.link.hubName;
        s.hubHost = in.link == null ? null : Formatters.host(in.link.url);
        s.appVersion = in.device.appVersion;
        s.runtime = in.device.flavor;
        s.protections = protections(in);
        return s;
    }

    private static String capitalize(String s) {
        return s.isEmpty() ? s : s.substring(0, 1).toUpperCase(Locale.ROOT) + s.substring(1);
    }
}
