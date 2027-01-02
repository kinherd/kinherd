// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.UiModeManager;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.res.Configuration;
import android.os.BatteryManager;
import android.os.PowerManager;

import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.ModelTweaks;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.peer.DiscoveredGateways;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.recipe.PackageFacts;
import dev.kinherd.app.recipe.Recipe;
import dev.kinherd.app.recipe.RecipeManager;
import dev.kinherd.app.recipe.RecipeStore;
import dev.kinherd.app.runtime.LiteRtRunnerFactory;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.sched.RunStats;
import dev.kinherd.app.ui.GatewayInput;
import dev.kinherd.app.ui.ModelOffer;
import dev.kinherd.app.ui.StatusSource;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.util.Map;

/**
 * Reads the live gateway into a {@link GatewayInput} for the UI (on the UI monitor's background thread): the core's
 * hub link, scheduler, recipes and direct listener, plus pairing, battery and device facts. Only in-memory reads,
 * except gateway.conf, which is re-read only when its modification time changes.
 */
final class GatewayStatusSource implements StatusSource {
    /** in.configured when a core last ran (process-wide): bridges the moment of a core reload. */
    private static volatile boolean lastConfigured;
    /** One for the process: a new source (another screen start) does not ask the hub again. */
    private static final PackageFacts PACKAGES = new PackageFacts(java.util.concurrent.Executors.newSingleThreadExecutor(r -> {
        Thread t = new Thread(r, "ui-packages"); t.setDaemon(true); return t;
    }), android.os.SystemClock::elapsedRealtime, GatewayStatusSource::hubGet);
    private final Context app;
    private JSONObject device;
    private String confStamp = "";
    private JSONObject conf = new JSONObject();

    GatewayStatusSource(Context ctx) { app = ctx.getApplicationContext(); }

    private GatewayInput.Protections protections(dev.kinherd.app.lifecycle.ProtectionGate g) {
        dev.kinherd.app.lifecycle.OwnerProtections.Rules r = g.rules();
        dev.kinherd.app.lifecycle.OwnerProtections.Decision d = g.decision();
        dev.kinherd.app.lifecycle.OwnerProtections.Sample s = g.sample();
        GatewayInput.Protections p = new GatewayInput.Protections();
        p.serving = d.serving; p.reasons.addAll(d.reasons); p.codes.addAll(d.codes);
        p.requireCharging = r.requireCharging; p.requireScreenOff = r.requireScreenOff; p.idleMinutes = r.idleMinutes; p.allowMetered = r.allowMetered;
        p.pauseAtThermal = r.pauseAtThermal > 0 ? dev.kinherd.app.lifecycle.OwnerProtections.THERMAL[r.pauseAtThermal] : null;
        p.hasBattery = s != null ? s.hasBattery : ProtectionMonitor.hasBattery(app);
        long left = d.resumeAtMs - System.currentTimeMillis();
        p.resumeMinutes = d.resumeAtMs > 0 && left > 0 ? (left + 59_999) / 60_000 : 0;
        return p;
    }

    @Override public GatewayInput collect() {
        GatewayInput in = new GatewayInput();
        GatewayCore c = CoreHolder.current();
        JSONObject cf = conf();
        in.servingEnabled = GatewayPrefs.enabled(app);
        in.serviceRunning = GatewayService.running;
        in.coreRunning = c != null;
        in.startError = c == null ? CoreHolder.error() : null;
        in.lanAddress = GatewayService.address;
        in.localAppsBound = LocalGatewayService.bound;
        boolean pinned = CoreHolder.vault(app).pin() != null; // plain preference read, no Keystore decrypt
        in.hubRole = c != null ? c.config.role == GatewayConfig.Role.HUB : "hub".equals(cf.optString("role"));
        in.configured = pinned || in.hubRole || cf.has("hubLink") || cf.has("hub") || (c != null && (c.hubLink != null || c.registrar != null));
        // a core reload (a Settings switch, a recipe) leaves no core for a moment: keep the last configured answer, so the
        // root screen does not flip to Welcome and back, which would pop the screen the owner is on (Settings)
        if (c != null) lastConfigured = in.configured;
        else if (lastConfigured && in.startError == null) in.configured = true;
        in.name = c != null ? c.config.name : cf.optString("name", "");
        in.autoApplyRecipes = c != null ? c.config.autoApplyRecipes : cf.optBoolean("autoApplyRecipes", false);
        dev.kinherd.app.pair.OfferedPublisherKeys offers = PublisherOffers.store(app); // read from disk once, then in memory
        in.offeredKeysPending = offers.count(dev.kinherd.app.pair.OfferedPublisherKeys.State.PENDING);
        in.offeredKeysIgnored = offers.count(dev.kinherd.app.pair.OfferedPublisherKeys.State.IGNORED);
        JSONArray tp = cf.optJSONArray("trustedPublishers");
        in.noTrustedPublisher = tp == null || tp.length() == 0;
        in.keepAwake = c != null ? c.config.keepAwake : cf.optBoolean("keepAwake", false);
        in.chatEngineAvailable = dev.kinherd.app.chat.ChatModels.available(); // Settings offers the switch on the phone build
        in.chatEngine = in.chatEngineAvailable && (c != null ? c.config.chatEngine : cf.optBoolean("chatEngine", false));
        in.directConfigured = c != null ? c.config.direct : cf.optBoolean("direct", false);
        in.directPort = c != null ? c.config.directPort : cf.optInt("directPort", 9443);
        if (c != null) {
            in.usedMB = c.scheduler.usedMB();
            in.budgetMB = c.scheduler.budgetMB();
            in.notes.addAll(c.notes);
            in.notes.addAll(c.liveNotes(System.currentTimeMillis())); // revocation list, local token ages (docs/REVOCATION.md)
            if (c.hubLink != null) in.link = link(c.hubLink.status());
            if (c.hubLink != null) in.protections = protections(dev.kinherd.app.lifecycle.ProtectionGate.NODE);
            if (c.direct != null) {
                GatewayInput.Direct d = new GatewayInput.Direct();
                d.serving = c.direct.serving();
                JSONArray eps = c.direct.advert().optJSONArray("endpoints");
                d.endpoint = eps == null ? null : eps.optString(0, null);
                d.error = c.direct.error();
                d.ticketKeys = c.direct.tickets.keyCount();
                d.pendingUsage = c.direct.usage.pending();
                d.served = c.direct.usage.served();
                d.servedOk = c.direct.usage.servedOk();
                in.direct = d;
            }
            models(c, in);
            chats(c, in);
            for (dev.kinherd.app.api.RecentJobs.Job j : c.api.recentJobs()) {
                GatewayInput.JobIn x = new GatewayInput.JobIn();
                x.atMs = j.atMs; x.ms = j.ms; x.model = j.model; x.status = j.status; x.path = j.path;
                in.jobs.add(x);
            }
            for (PeerDirectory.State p : c.peers.snapshot()) {
                GatewayInput.PeerIn x = new GatewayInput.PeerIn();
                x.name = p.peer.name; x.url = p.peer.url; x.up = c.peers.reachable(p.peer); x.node = true;
                in.peers.add(x);
            }
            for (DiscoveredGateways.Gateway g : c.discovered.list()) {
                GatewayInput.PeerIn x = new GatewayInput.PeerIn();
                x.name = g.name; x.url = "https://" + g.host + ":" + g.port; x.discovered = true; x.up = true;
                x.node = DiscoveredGateways.NODE.equals(g.kind);
                in.peers.add(x);
            }
            if (c.hubLink != null) recipes(c, in);
        }
        in.device = device();
        if (c != null && c.hubLink != null) offer(c.hubLink.hub().url, in);
        return in;
    }

    private static GatewayInput.Link link(HubLink.Status s) {
        GatewayInput.Link l = new GatewayInput.Link();
        l.state = s.state.name();
        l.url = s.url; l.hubName = s.hubName; l.nodeName = s.nodeName; l.lastError = s.lastError;
        l.served = s.served; l.failed = s.failed; l.busy = s.busy; l.backoffSeconds = s.backoffSeconds;
        l.connectedSeconds = s.connectedSeconds; l.inFlight = s.inFlight; l.pending = s.pending;
        return l;
    }

    private void models(GatewayCore c, GatewayInput in) {
        Map<String, ModelTweaks> tweaks = CoreHolder.recipes(app).store().tweaks();
        for (ModelStatus s : c.scheduler.snapshot()) {
            GatewayInput.Model m = new GatewayInput.Model();
            m.id = s.manifest.id; m.name = s.manifest.name; m.version = s.manifest.version;
            m.task = s.manifest.task == null ? null : s.manifest.task.wire;
            m.state = s.state.wire(); m.backend = s.backend; m.error = s.error; m.queue = s.queueDepth;
            m.runs = s.runs; m.failures = s.failures; m.requests = c.metrics.requestsFor(m.id);
            m.sha256 = s.manifest.sha256; m.memoryMB = s.manifest.memoryMB;
            m.signatureKeyId = s.manifest.signatureKeyId; m.publicKeyId = s.manifest.publicKeyId;
            m.signed = s.manifest.signatureKeyId != null || s.manifest.sig != null;
            try { m.input = s.manifest.inputSummary(); m.output = s.manifest.outputSummary(); } catch (RuntimeException ignored) {}
            for (dev.kinherd.app.model.ModelManifest.Accelerator a : s.manifest.accelerators) m.accelerators.add(a.wire);
            RunStats rs = c.scheduler.runStats(m.id);
            if (rs != null) {
                m.samples = rs.count(); m.p50 = rs.percentile(50); m.p90 = rs.percentile(90); m.loads = rs.loads;
                m.skipped.addAll(rs.skipped);
                if (m.backend == null) m.backend = rs.backend;
            }
            ModelTweaks t = tweaks.get(m.id);
            if (t != null && !t.isEmpty()) {
                if (t.accelerators != null) {
                    StringBuilder b = new StringBuilder();
                    for (dev.kinherd.app.model.ModelManifest.Accelerator a : t.accelerators) b.append(b.length() == 0 ? "" : ", ").append(a.wire.toUpperCase(java.util.Locale.ROOT));
                    m.tweaks.add(new String[]{"accelerators", b.toString()});
                }
                if (t.nnapiAccelerator != null) m.tweaks.add(new String[]{"nnapiAccelerator", t.nnapiAccelerator});
                if (t.mmapModel != null) m.tweaks.add(new String[]{"mmapModel", String.valueOf(t.mmapModel)});
                if (t.allowFp16 != null) m.tweaks.add(new String[]{"allowFp16", String.valueOf(t.allowFp16)});
                if (t.numThreads != null) m.tweaks.add(new String[]{"numThreads", String.valueOf(t.numThreads)});
                m.tweakSource = t.source;
            }
            in.models.add(m);
        }
    }

    /** The chat packages and the on-device endpoint (phone build only: the TV build has no chat runtime). */
    private static void chats(GatewayCore c, GatewayInput in) {
        if (!dev.kinherd.app.chat.ChatModels.available() || c.chatPackages.isEmpty()) return;
        in.chatEndpointPort = c.config.chatEndpointPort;
        dev.kinherd.app.chat.ChatModels ch = c.chat();
        Map<String, dev.kinherd.app.chat.ChatModels.Status> live = new java.util.HashMap<>();
        if (ch != null) for (dev.kinherd.app.chat.ChatModels.Status s : ch.status()) live.put(s.id, s);
        for (dev.kinherd.app.model.ModelPackage p : c.chatPackages) {
            GatewayInput.Chat x = new GatewayInput.Chat();
            dev.kinherd.app.chat.ChatModels.Status s = live.get(p.id());
            x.id = p.id(); x.version = p.manifest.version;
            x.contextSize = s != null ? s.contextSize : p.manifest.llm != null && p.manifest.llm.contextSize > 0 ? p.manifest.llm.contextSize : 4096;
            x.state = s != null ? s.state : "off";
            x.error = s != null ? s.error : null;
            x.tokensPerSecond = s != null ? s.lastTokensPerSecond : Double.NaN;
            x.signed = ch != null && ch.manifestSha256(x.id) != null;
            in.chats.add(x);
        }
        in.chatEndpoint = ch == null ? "off" : ch.endpointState() == dev.kinherd.app.chat.ChatModels.EndpointState.PORT_IN_USE ? "port_in_use" : "listening";
    }

    /** What the model question needs besides the recipes. A device that has a model needs no question, also not later. */
    private void offer(String hub, GatewayInput in) {
        in.offerModel = GatewayPrefs.offerModel(app);
        if (in.offerModel && ModelOffer.hasModel(in)) {
            GatewayPrefs.setOfferModel(app, false);
            return;
        }
        ModelOffer.ask(in, PACKAGES, hub);
        if (ModelOffer.candidate(in) != null) in.metered = AndroidRecipeEnv.metered(app);
    }

    private static String hubGet(String path) throws Exception {
        HubHttp.Answer a = HubHttp.of(CoreHolder.current()).get(path);
        if (a.code == 404) return null;
        if (a.code != 200) throw new java.io.IOException("hub answered HTTP " + a.code);
        return a.body;
    }

    private void recipes(GatewayCore c, GatewayInput in) {
        RecipeManager rm = CoreHolder.recipes(app);
        in.recipesListed = c.hubLink.ready() && rm.listArrived();
        java.util.List<String> trusted = c.config.trustedPublishers.keyIds();
        RecipeStore store = rm.store();
        for (RecipeManager.Entry e : rm.entries()) {
            if (e.mismatch != null) { in.otherRecipes++; continue; }
            Recipe r = e.recipe;
            GatewayInput.RecipeIn x = new GatewayInput.RecipeIn();
            x.id = r.id; x.title = r.title; x.author = r.author; x.version = r.version; x.flavor = r.flavor;
            x.activity = rm.activity(r.id);
            x.waiting = rm.waitingFor(r.id);
            x.retries = rm.retries(r.id);
            RecipeStore.Outcome o = store.outcome(r.id);
            if (o != null) { x.outcome = o.status; x.outcomeNotes = o.notes; x.outcomeVersion = o.version; }
            x.trusted = r.signedBy != null && trusted.contains(r.signedBy);
            for (Recipe.ModelSpec m : r.models) {
                x.modelIds.add(m.id);
                GatewayInput.PackageIn p = new GatewayInput.PackageIn();
                p.id = m.id; p.version = m.version;
                x.packages.add(p);
            }
            x.knownIssues.addAll(r.knownIssues);
            for (Recipe.Prerequisite p : r.prerequisites) x.prerequisites.add(p.title);
            in.recipes.add(x);
        }
    }

    private GatewayInput.Device device() {
        if (device == null) device = NodeDevice.json(app); // static facts: read once
        GatewayInput.Device d = new GatewayInput.Device();
        d.manufacturer = device.optString("manufacturer"); d.model = device.optString("model"); d.soc = device.optString("soc");
        d.os = device.optString("os"); d.ramMB = device.optLong("ramMB"); d.cpus = device.optInt("cpus");
        JSONArray abi = device.optJSONArray("abi");
        d.abi = abi == null ? "" : abi.optString(0, "");
        d.flavor = LiteRtRunnerFactory.flavor();
        d.appVersion = CoreHolder.appVersion(app);
        Intent b = app.registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
        if (b != null && b.getBooleanExtra(BatteryManager.EXTRA_PRESENT, false)) {
            int level = b.getIntExtra(BatteryManager.EXTRA_LEVEL, -1), scale = b.getIntExtra(BatteryManager.EXTRA_SCALE, 100);
            d.batteryPct = level < 0 || scale <= 0 ? -1 : Math.round(level * 100f / scale);
            d.charging = b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0) != 0;
        }
        PowerManager pm = app.getSystemService(PowerManager.class);
        d.ignoringBatteryOptimizations = pm != null && pm.isIgnoringBatteryOptimizations(app.getPackageName());
        UiModeManager um = app.getSystemService(UiModeManager.class);
        d.television = um != null && um.getCurrentModeType() == Configuration.UI_MODE_TYPE_TELEVISION;
        return d;
    }

    /** gateway.conf as JSON, re-parsed only when the file changed. */
    private JSONObject conf() {
        String stamp = dev.kinherd.app.config.ConfFile.stamp(NodePairing.confFile(app)); // edits here bump it; hand edits change the tuple
        if (!stamp.equals(confStamp)) {
            confStamp = stamp;
            try { String t = NodePairing.readConf(app); conf = t.isEmpty() ? new JSONObject() : new JSONObject(t); }
            catch (Exception e) { conf = new JSONObject(); }
        }
        return conf;
    }
}
