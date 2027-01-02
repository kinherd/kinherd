// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import android.os.Build;

import dev.kinherd.app.ui.GatewayInput;
import dev.kinherd.app.ui.Market;
import dev.kinherd.app.ui.PairingProgress;
import dev.kinherd.app.ui.PreviewScript;

/**
 * Debug builds with {@code -PuiPreview=true}: walks through every screen with fake state so they can be reviewed
 * and screenshotted on paired devices without unpairing them (the real gateway keeps serving underneath; every
 * UI action is a no-op in this mode). Logcat tag {@code aigw-ui} names each step.
 */
public final class UiPreview implements PreviewScript {
    private static final String[] STEPS = {
            "01-welcome", "02-pair", "03-pair-error", "04-device-code-requesting", "05-device-code", "06-confirm-hub",
            "07-waiting", "08-home", "09-home-reconnecting", "10-home-paused-empty", "11-model-detail", "12-settings",
            "13-licences", "14-trust-key", "15-reset-confirm", "16-device-code-denied", "17-home-protected", "18-pair-empty-hub",
            "19-home-offer", "20-home-offer-metered", "21-home-no-model"};
    private final long started = System.currentTimeMillis();

    @Override public int steps() { return STEPS.length; }

    /** CLIP on the market with sales today, MobileNet private; shapes as GET /v1/listings and /v1/earnings?days=1. */
    @Override public Market.State market() {
        String node = television() ? "living-room-tv" : "pixel-7-pro";
        String listings = "{\"owner\":1,\"feePercent\":15,\"listings\":["
                + "{\"node\":\"" + node + "\",\"model\":\"clip-l14-336\",\"version\":\"1\",\"online\":true,\"class\":\"gpu\","
                + "\"listing\":{\"id\":7},\"price\":0.0025,\"pricePerSecond\":0,\"enabled\":true,\"visibility\":\"market\","
                + "\"suggestion\":{\"price\":0.00145,\"low\":0.001,\"high\":0.003,\"explanation\":\"84 ms p50 on gpu\"}},"
                + "{\"node\":\"" + node + "\",\"model\":\"mobilenet-v3\",\"online\":true,\"class\":\"npu\",\"listing\":null,"
                + "\"price\":0,\"pricePerSecond\":0,\"enabled\":true,\"visibility\":\"private\",\"suggestion\":{\"price\":0.000132,\"low\":0.0001,\"high\":0.000264}},"
                + "{\"node\":\"other-node\",\"model\":\"clip-l14-336\",\"price\":0.01,\"enabled\":true,\"visibility\":\"market\"}]}";
        String earnings = "{\"owner\":1,\"days\":1,\"earnings\":[{\"day\":\"2026-11-18\",\"node\":\"" + node + "\",\"model\":\"clip-l14-336\","
                + "\"requests\":148,\"gross\":0.37,\"fee\":0.0555,\"net\":0.3145,\"unverified\":0}],\"total\":{}}";
        try {
            return new Market.State(Market.Status.OK, "https://hub.example.com", node, Market.parseListings(listings, node),
                    Market.parseEarnings(earnings, node), System.currentTimeMillis(), null, 15);
        } catch (org.json.JSONException e) {
            return null;
        }
    }

    private static boolean television() { return device().television; }

    @Override public long stepMs() { return 9000; }

    @Override public String label(int step) { return STEPS[step]; }

    @Override public String overlay(int step) {
        switch (STEPS[step]) {
            case "02-pair": case "03-pair-error": case "18-pair-empty-hub": return "pair";
            case "06-confirm-hub": return "confirm";
            case "11-model-detail": return "model:clip-l14-336";
            case "12-settings": return "settings";
            case "13-licences": return "licences";
            case "14-trust-key": return "trust";
            case "15-reset-confirm": return "reset";
            default: return null;
        }
    }

    @Override public PairingProgress pairing(int step) {
        String hub = "https://hub.example.com";
        switch (STEPS[step]) {
            case "03-pair-error": return PairingProgress.contacting(hub, false)
                    .failed("Pairing failed: the code is unknown, used or expired: create a new one on the hub (HTTP 403)");
            case "04-device-code-requesting": return PairingProgress.contacting(hub, true);
            case "05-device-code": return PairingProgress.contacting(hub, true).showingCode("K7TQ3MZA", hub + "/admin/pair",
                    hub + "/admin/pair?code=K7TQ3MZA", started + 15 * 60_000L, 5);
            case "16-device-code-denied": return PairingProgress.contacting(hub, true)
                    .failed("Pairing failed: device_limit: this account has reached its device limit; remove a device first");
            case "07-waiting": return PairingProgress.contacting(hub, false).paired("home-hub", true);
            default: return PairingProgress.IDLE;
        }
    }

    @Override public GatewayInput input(int step) {
        String s = STEPS[step];
        GatewayInput in = new GatewayInput();
        in.device = device();
        boolean unpaired = s.startsWith("01") || s.startsWith("02") || s.startsWith("03") || s.startsWith("04") || s.startsWith("05")
                || s.startsWith("06") || s.startsWith("16") || s.startsWith("18");
        in.servingEnabled = !s.startsWith("10");
        in.serviceRunning = in.servingEnabled;
        in.coreRunning = in.servingEnabled;
        in.configured = !unpaired;
        in.name = Build.MODEL;
        in.directPort = 9443;
        if (unpaired) return in;
        in.directConfigured = true;
        in.autoApplyRecipes = false;
        in.usedMB = 620;
        in.budgetMB = 1500;
        if (!in.coreRunning) return in;

        GatewayInput.Link l = new GatewayInput.Link();
        l.url = "wss://hub.example.com/v1/nodes/connect";
        l.hubName = "home-hub";
        l.nodeName = in.device.television ? "living-room-tv" : "pixel-7-pro";
        l.state = s.startsWith("09") ? "BACKOFF" : "CONNECTED";
        l.pending = s.startsWith("07");
        l.backoffSeconds = 8;
        l.lastError = s.startsWith("09") ? "cannot connect: Unable to resolve host \"hub.example.com\": No address associated with hostname" : null;
        l.connectedSeconds = 2 * 3600 + 17 * 60;
        l.served = 1284;
        l.failed = 3;
        in.link = l;

        GatewayInput.Direct d = new GatewayInput.Direct();
        d.serving = !s.startsWith("09");
        d.endpoint = "https://192.168.1.42:9443";
        d.ticketKeys = 1;
        d.served = 212; d.servedOk = 209;
        in.direct = d;

        in.protections = new GatewayInput.Protections(); // phone defaults; paused in 17 while the screen is on
        in.protections.requireCharging = true; in.protections.requireScreenOff = true; in.protections.idleMinutes = 5;
        in.protections.pauseAtThermal = "moderate"; in.protections.hasBattery = !in.device.television;
        in.protections.serving = !s.startsWith("17");
        if (s.startsWith("19") || s.startsWith("20") || s.startsWith("21")) { // right after a pairing
            in.offerModel = true; in.recipesListed = true; in.metered = s.startsWith("20");
            if (!s.startsWith("21")) in.recipes.add(offered());
            return in;
        }

        GatewayInput.Model m = new GatewayInput.Model();
        m.id = "clip-l14-336"; m.name = "CLIP ViT-L/14-336"; m.version = "1"; m.task = "image-embedding"; m.state = "loaded";
        m.backend = in.device.television ? "nnapi:mtk-mdla_shim" : "litert-gpu";
        m.sha256 = "9b1f3c2a7d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8";
        m.signed = true; m.signatureKeyId = "9f5f41fe560113f7"; m.memoryMB = 610;
        m.input = "image 336 clip-two-view NCHW float32"; m.output = "embedding 768";
        m.samples = 64; m.p50 = 84.2; m.p90 = 97.5; m.loads = 2; m.runs = 1231; m.requests = 1240;
        m.accelerators.add("gpu"); m.accelerators.add("cpu");
        m.tweaks.add(new String[]{"accelerators", "GPU, CPU"});
        m.tweaks.add(new String[]{"allowFp16", "true"});
        m.tweakSource = "Google Pixel 7 Pro (Tensor G2) — CLIP on the GPU";
        in.models.add(m);
        GatewayInput.Model m2 = new GatewayInput.Model();
        m2.id = "mobilenet-v3"; m2.name = "MobileNet V3 labels"; m2.version = "3"; m2.task = "image-classification"; m2.state = "unloaded";
        m2.backend = null; m2.accelerators.add("npu"); m2.sha256 = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809";
        m2.signed = true; m2.signatureKeyId = "9f5f41fe560113f7"; m2.memoryMB = 24; m2.requests = 44; m2.runs = 44;
        in.models.add(m2);

        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = "pixel7pro-clip"; r.title = "CLIP ViT-L/14-336 on the GPU with LiteRT 2"; r.version = 2; r.author = "alice";
        r.outcome = "applied"; r.outcomeVersion = 1; r.modelIds.add("clip-l14-336");
        r.knownIssues.add("The first run after a reboot takes about 4 s while the GPU program compiles.");
        in.recipes.add(r);
        GatewayInput.RecipeIn r2 = new GatewayInput.RecipeIn();
        r2.id = "mnv3-npu"; r2.title = "MobileNet V3 on the NPU"; r2.version = 1; r2.author = "alice";
        in.recipes.add(r2);
        in.otherRecipes = 3;
        if (s.startsWith("17")) {
            in.protections.reasons.add("screen on");
            in.protections.codes.add(dev.kinherd.app.lifecycle.OwnerProtections.Reason.SCREEN_ON);
            r2.outcome = "failed"; r2.outcomeVersion = 1;
            r2.outcomeNotes = "signature: signed by untrusted key 9f0a19140a5e6b4f (no trustedPublishers configured)";
        }
        in.notes.add("hub token: from pairing (Keystore-encrypted)");
        return in;
    }

    private static GatewayInput.RecipeIn offered() {
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = "pixel7pro-clip"; r.title = "CLIP ViT-L/14-336 on the GPU with LiteRT 2"; r.version = 2; r.author = "alice"; r.trusted = true;
        GatewayInput.PackageIn p = new GatewayInput.PackageIn();
        p.id = "clip-l14-336"; p.version = "1"; p.name = "CLIP ViT-L/14-336"; p.task = "image-embedding"; p.bytes = 611_500_000;
        r.modelIds.add(p.id);
        r.packages.add(p);
        return r;
    }

    private static GatewayInput.Device device() {
        GatewayInput.Device d = new GatewayInput.Device();
        d.manufacturer = Build.MANUFACTURER; d.model = Build.MODEL;
        d.soc = Build.VERSION.SDK_INT >= 31 ? Build.SOC_MANUFACTURER + " " + Build.SOC_MODEL : Build.HARDWARE;
        d.os = "Android " + Build.VERSION.RELEASE + " (API " + Build.VERSION.SDK_INT + ")";
        d.abi = Build.SUPPORTED_ABIS.length > 0 ? Build.SUPPORTED_ABIS[0] : "";
        d.ramMB = 12 * 1024; d.cpus = Runtime.getRuntime().availableProcessors();
        d.flavor = dev.kinherd.app.runtime.LiteRtRunnerFactory.flavor();
        d.appVersion = "0.2-preview";
        d.television = Build.MODEL.toLowerCase(java.util.Locale.ROOT).contains("tv")
                || (android.content.res.Resources.getSystem().getConfiguration().uiMode & android.content.res.Configuration.UI_MODE_TYPE_MASK) == android.content.res.Configuration.UI_MODE_TYPE_TELEVISION;
        if (!d.television) { d.batteryPct = 82; d.charging = true; d.ignoringBatteryOptimizations = false; }
        return d;
    }
}
