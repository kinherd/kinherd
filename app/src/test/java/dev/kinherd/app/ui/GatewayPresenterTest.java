// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class GatewayPresenterTest {
    private static GatewayInput paired(String state, boolean pending) {
        GatewayInput in = new GatewayInput();
        in.configured = true; in.servingEnabled = true; in.serviceRunning = true; in.coreRunning = true;
        in.link = new GatewayInput.Link();
        in.link.state = state; in.link.pending = pending; in.link.hubName = "home-hub"; in.link.url = "wss://ai.example.com/v1/nodes/connect";
        return in;
    }

    @Test public void unpairedShowsWelcome() {
        UiState s = GatewayPresenter.present(new GatewayInput(), PairingProgress.IDLE);
        assertEquals(UiState.Screen.WELCOME, s.screen);
    }

    @Test public void deviceFlowShowsTheCodeScreenUntilDismissed() {
        PairingProgress p = PairingProgress.contacting("https://h", true);
        assertEquals(UiState.Screen.DEVICE_CODE, GatewayPresenter.screen(new GatewayInput(), p));
        p = p.showingCode("K7TQ3MZA", "https://h/admin/pair", null, 1000, 5);
        assertEquals(UiState.Screen.DEVICE_CODE, GatewayPresenter.screen(new GatewayInput(), p));
        assertEquals(UiState.Screen.DEVICE_CODE, GatewayPresenter.screen(new GatewayInput(), p.failed("denied")));
        // a code pairing in flight stays on the Pair screen pushed over Welcome
        assertEquals(UiState.Screen.WELCOME, GatewayPresenter.screen(new GatewayInput(), PairingProgress.contacting("https://h", false)));
    }

    @Test public void pendingApprovalShowsWaiting() {
        assertEquals(UiState.Screen.WAITING, GatewayPresenter.screen(paired("CONNECTED", true), PairingProgress.IDLE));
        // just paired, link not up yet: still waiting
        PairingProgress justPaired = PairingProgress.contacting("https://h", false).paired("home-hub", true);
        assertEquals(UiState.Screen.WAITING, GatewayPresenter.screen(paired("CONNECTING", false), justPaired));
        // approved on the hub
        assertEquals(UiState.Screen.HOME, GatewayPresenter.screen(paired("CONNECTED", false), justPaired));
        assertTrue(GatewayPresenter.approved(paired("CONNECTED", false)));
        assertFalse(GatewayPresenter.approved(paired("CONNECTED", true)));
    }

    @Test public void bannerFollowsTheLink() {
        assertEquals(UiState.Banner.SERVING, GatewayPresenter.banner(paired("CONNECTED", false)));
        assertEquals(UiState.Banner.PENDING, GatewayPresenter.banner(paired("CONNECTED", true)));
        assertEquals(UiState.Banner.CONNECTING, GatewayPresenter.banner(paired("CONNECTING", false)));
        assertEquals(UiState.Banner.NO_NETWORK, GatewayPresenter.banner(paired("OFFLINE", false)));
        GatewayInput b = paired("BACKOFF", false);
        b.link.backoffSeconds = 8;
        b.link.lastError = "cannot connect: timeout";
        UiState s = GatewayPresenter.present(b, PairingProgress.IDLE);
        assertEquals(UiState.Banner.RECONNECTING, s.banner);
        assertEquals(UiState.Tone.WARN, s.tone);
        assertEquals(8, s.bannerSeconds);
        assertEquals(Problems.Link.TIMEOUT, s.connection.problem);
        b.link.lastError = "hub rejected the node token (HTTP 403)";
        assertEquals(UiState.Banner.TOKEN_REJECTED, GatewayPresenter.banner(b));
        assertEquals(UiState.Tone.ERROR, GatewayPresenter.tone(UiState.Banner.TOKEN_REJECTED));
    }

    @Test public void bannerForLifecycle() {
        GatewayInput in = paired("CONNECTED", false);
        in.servingEnabled = false; in.serviceRunning = false; in.coreRunning = false;
        assertEquals(UiState.Banner.PAUSED, GatewayPresenter.banner(in));
        in.servingEnabled = true; in.serviceRunning = true;
        assertEquals(UiState.Banner.STARTING, GatewayPresenter.banner(in));
        in.startError = "no space left";
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        assertEquals(UiState.Banner.START_FAILED, s.banner);
        assertEquals("no space left", s.bannerDetail);
    }

    @Test public void staleErrorIsHiddenOnceConnected() {
        GatewayInput in = paired("CONNECTED", false);
        in.link.lastError = "cannot connect: timeout";
        UiState.Connection c = GatewayPresenter.connection(in.link);
        assertNull(c.rawError);
        assertEquals(Problems.Link.NONE, c.problem);
    }

    @Test public void modelRows() {
        GatewayInput in = paired("CONNECTED", false);
        GatewayInput.Model m = new GatewayInput.Model();
        m.id = "clip"; m.name = ""; m.version = "1"; m.state = "loaded"; m.backend = "litert-gpu"; m.p50 = 36.8; m.runs = 10; m.requests = 12;
        m.sha256 = "9b1f3c2a7d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8";
        in.models.add(m);
        GatewayInput.Model idle = new GatewayInput.Model();
        idle.id = "mnv3"; idle.name = "MobileNet"; idle.version = "3"; idle.state = "unloaded"; idle.accelerators.add("npu");
        in.models.add(idle);
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = "r"; r.title = "Pixel GPU"; r.version = 1; r.modelIds.add("clip"); r.knownIssues.add("slow first run");
        in.recipes.add(r);
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        UiState.ModelRow row = s.model("clip");
        assertEquals("clip", row.title); // falls back to the id
        assertEquals(UiState.ModelState.LOADED, row.state);
        assertEquals(Formatters.Accelerator.GPU, row.accelerator);
        assertEquals("36.8\u00A0ms", row.p50);
        assertEquals(12, row.jobs);
        assertEquals("9b1f3c2a…b5c6d7e8", row.sha256Short);
        assertEquals("slow first run", row.knownIssues.get(0));
        UiState.ModelRow i = s.model("mnv3");
        assertEquals(UiState.ModelState.UNLOADED, i.state);
        assertEquals(Formatters.Accelerator.NPU, i.accelerator); // preferred accelerator before the first load
        assertNull(i.p50);
    }

    @Test public void recipeChips() {
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.version = 2;
        assertEquals(UiState.RecipeChip.NOT_APPLIED, GatewayPresenter.recipeChip(r));
        r.outcome = "applied"; r.outcomeVersion = 2;
        assertEquals(UiState.RecipeChip.APPLIED, GatewayPresenter.recipeChip(r));
        assertFalse(GatewayPresenter.recipe(r).canApply);
        r.outcomeVersion = 1;
        assertEquals(UiState.RecipeChip.UPDATE, GatewayPresenter.recipeChip(r));
        assertTrue(GatewayPresenter.recipe(r).canApply);
        r.outcome = "failed";
        assertEquals(UiState.RecipeChip.FAILED, GatewayPresenter.recipeChip(r));
        r.outcome = "applying";
        assertEquals(UiState.RecipeChip.INTERRUPTED, GatewayPresenter.recipeChip(r));
        r.activity = "applying: downloading clip";
        assertEquals(UiState.RecipeChip.APPLYING, GatewayPresenter.recipeChip(r));
        assertEquals("downloading clip", GatewayPresenter.recipe(r).detail);
        r.activity = "queued";
        assertEquals(UiState.RecipeChip.QUEUED, GatewayPresenter.recipeChip(r));
    }

    /** After a first pairing automatic recipes are off: the home screen asks the owner to choose recipes. */
    @Test public void firstPairingAsksToChooseRecipes() {
        GatewayInput in = paired("CONNECTED", false);
        in.autoApplyRecipes = false; // what a first pairing leaves (ConfigEdits.autoApplyAfterPairing)
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        assertTrue(s.showEnableAutoApply);
        assertTrue("no recipe yet: the prompt says recipes will appear", GatewayPresenter.chooseRecipes(s));
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = "r"; r.title = "Pixel GPU"; r.version = 2;
        in.recipes.add(r);
        assertTrue("an offered recipe not applied", GatewayPresenter.chooseRecipes(GatewayPresenter.present(in, PairingProgress.IDLE)));
        r.outcome = "failed";
        assertTrue("a failed one still needs a choice", GatewayPresenter.chooseRecipes(GatewayPresenter.present(in, PairingProgress.IDLE)));
        r.outcome = null; r.activity = "queued";
        assertFalse("chosen: queued", GatewayPresenter.chooseRecipes(GatewayPresenter.present(in, PairingProgress.IDLE)));
        r.activity = null; r.outcome = "applied"; r.outcomeVersion = 2;
        assertFalse("chosen: applied", GatewayPresenter.chooseRecipes(GatewayPresenter.present(in, PairingProgress.IDLE)));
        r.outcome = null;
        in.autoApplyRecipes = true;
        assertFalse("automatic recipes on", GatewayPresenter.chooseRecipes(GatewayPresenter.present(in, PairingProgress.IDLE)));
        GatewayInput local = new GatewayInput();
        local.configured = true;
        assertFalse("not linked to a hub", GatewayPresenter.chooseRecipes(GatewayPresenter.present(local, PairingProgress.IDLE)));
    }

    @Test public void deviceCard() {
        GatewayInput.Device d = new GatewayInput.Device();
        d.manufacturer = "Google"; d.model = "Pixel 7 Pro"; d.ramMB = 12288; d.batteryPct = 80;
        UiState.DeviceCard c = GatewayPresenter.device(d);
        assertEquals("Google Pixel 7 Pro", c.title);
        assertEquals("12\u00A0GB", c.ram);
        assertTrue(c.suggestExemption);
        d.model = "google tv streamer"; d.batteryPct = -1;
        c = GatewayPresenter.device(d);
        assertEquals("google tv streamer", c.title);
        assertFalse(c.hasBattery);
        assertFalse(c.suggestExemption);
    }

    @Test public void digestIgnoresSecondsButNotMinutes() {
        GatewayInput a = paired("CONNECTED", false);
        a.link.connectedSeconds = 600;
        GatewayInput b = paired("CONNECTED", false);
        b.link.connectedSeconds = 630;
        assertEquals(GatewayPresenter.present(a, PairingProgress.IDLE), GatewayPresenter.present(b, PairingProgress.IDLE));
        b.link.connectedSeconds = 700;
        assertNotEquals(GatewayPresenter.present(a, PairingProgress.IDLE), GatewayPresenter.present(b, PairingProgress.IDLE));
        b.link.connectedSeconds = 600;
        b.link.served = 1;
        assertNotEquals(GatewayPresenter.present(a, PairingProgress.IDLE), GatewayPresenter.present(b, PairingProgress.IDLE));
    }

    @Test public void directCard() {
        GatewayInput in = paired("CONNECTED", false);
        in.directConfigured = true; in.directPort = 9443;
        in.direct = new GatewayInput.Direct();
        in.direct.serving = true; in.direct.endpoint = "https://10.0.0.2:9443"; in.direct.ticketKeys = 1;
        UiState.DirectCard d = GatewayPresenter.direct(in);
        assertTrue(d.enabled && d.serving);
        assertEquals("https://10.0.0.2:9443", d.endpoint);
        GatewayInput none = new GatewayInput();
        assertNull(GatewayPresenter.direct(none)); // not a hub-linked node, direct not configured
    }

    private static GatewayInput.JobIn job(String model, String path, int status, long at) {
        GatewayInput.JobIn j = new GatewayInput.JobIn();
        j.model = model; j.path = path; j.status = status; j.atMs = at; j.ms = 42;
        return j;
    }

    @Test public void recentJobsShowLocalOrViaCloud() {
        GatewayInput in = paired("CONNECTED", false);
        in.jobs.add(job("clip", "hub-public", 200, 5));
        in.jobs.add(job("clip", "hub-lan", 200, 4));
        in.jobs.add(job("clip", "direct-lan", 503, 3));
        in.jobs.add(job("clip", "ipc", 200, 2));
        in.jobs.add(job("clip", null, 200, 1));
        in.jobs.add(job("clip", "cloud-provider", 200, 0));
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        assertEquals(6, s.jobs.size());
        assertEquals(UiState.JobPath.CLOUD, s.jobs.get(0).path);       // newest first, as given
        assertEquals("hub-public", s.jobs.get(0).detail);
        assertEquals(UiState.JobPath.LOCAL, s.jobs.get(1).path);
        assertEquals(UiState.JobPath.LOCAL, s.jobs.get(2).path);
        assertFalse(s.jobs.get(2).ok);
        assertEquals(503, s.jobs.get(2).status);
        assertEquals(UiState.JobPath.LOCAL, s.jobs.get(3).path);
        assertEquals(UiState.JobPath.UNKNOWN, s.jobs.get(4).path);
        assertEquals(UiState.JobPath.CLOUD, s.jobs.get(5).path);
        assertTrue(s.jobs.get(1).ok);

        // "All local" is said only when it is known of every job
        assertEquals(UiState.JobPath.CLOUD, GatewayPresenter.overall(s.jobs));
        assertEquals(UiState.JobPath.LOCAL, GatewayPresenter.overall(s.jobs.subList(1, 4)));
        assertEquals(UiState.JobPath.UNKNOWN, GatewayPresenter.overall(s.jobs.subList(1, 5)));

        // the digest notices a new job, and the list is capped
        GatewayInput more = paired("CONNECTED", false);
        for (int i = 0; i < 20; i++) more.jobs.add(job("clip", "hub-lan", 200, i));
        UiState m = GatewayPresenter.present(more, PairingProgress.IDLE);
        assertEquals(GatewayPresenter.MAX_JOBS, m.jobs.size());
        assertNotEquals(s, m);
        assertTrue(GatewayPresenter.present(paired("CONNECTED", false), PairingProgress.IDLE).jobs.isEmpty());
    }

    @Test public void offeredPublisherKeysReachSettingsAndChangeTheDigest() {
        UiState none = GatewayPresenter.present(paired("CONNECTED", false), PairingProgress.IDLE);
        assertEquals(0, none.settings.keysPending);
        GatewayInput in = paired("CONNECTED", false);
        in.offeredKeysPending = 1; in.offeredKeysIgnored = 2;
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        assertEquals(1, s.settings.keysPending);
        assertEquals(2, s.settings.keysIgnored);
        assertNotEquals("the dashboard redraws when a key starts / stops waiting", none, s);
    }

    @Test public void settingsOffersToAskTheHubOnlyWhenNothingIsTrustedOrRecorded() {
        GatewayInput in = paired("CONNECTED", false);
        in.noTrustedPublisher = true;
        assertTrue(GatewayPresenter.present(in, PairingProgress.IDLE).settings.canAskHubForKeys);
        in.offeredKeysIgnored = 1;
        assertFalse("an offer on record: review it instead", GatewayPresenter.present(in, PairingProgress.IDLE).settings.canAskHubForKeys);
        in.offeredKeysIgnored = 0; in.noTrustedPublisher = false;
        assertFalse(GatewayPresenter.present(in, PairingProgress.IDLE).settings.canAskHubForKeys);
        GatewayInput unpaired = new GatewayInput();
        unpaired.noTrustedPublisher = true;
        assertFalse(GatewayPresenter.present(unpaired, PairingProgress.IDLE).settings.canAskHubForKeys);
    }

    static GatewayInput.Chat chat(String id, String state, double tps) {
        GatewayInput.Chat c = new GatewayInput.Chat();
        c.id = id; c.version = "1"; c.state = state; c.contextSize = 4096; c.tokensPerSecond = tps;
        return c;
    }

    @Test public void fileNamesOnlyCutsAbsolutePaths() {
        assertNull(GatewayPresenter.fileNamesOnly(null));
        assertEquals("model file missing: a.gguf", GatewayPresenter.fileNamesOnly("model file missing: a.gguf"));
        assertEquals("open b.gguf and c.bin failed", GatewayPresenter.fileNamesOnly("open /x/y/b.gguf and /sdcard/c.bin failed"));
        assertEquals("12 tokens/s, q8_0/f16", GatewayPresenter.fileNamesOnly("12 tokens/s, q8_0/f16"));
    }

    @Test public void settingsShowsTheChatEngineSwitchOnlyWhereTheBuildHasOne() {
        GatewayInput in = paired("CONNECTED", false);
        UiState.SettingsState tv = GatewayPresenter.present(in, PairingProgress.IDLE).settings;
        assertFalse("hidden unless the build reports a chat runtime (GatewayStatusSource sets it from ChatModels.available())", tv.chatEngineAvailable);
        in.chatEngineAvailable = true;
        UiState.SettingsState off = GatewayPresenter.present(in, PairingProgress.IDLE).settings;
        assertTrue("phone build, even before a chat package is installed", off.chatEngineAvailable);
        assertFalse(off.chatEngine);
        in.chatEngine = true;
        assertTrue(GatewayPresenter.present(in, PairingProgress.IDLE).settings.chatEngine);
    }

    @Test public void chatModelsCardShowsStateContextSpeedAndTheEndpoint() {
        GatewayInput in = paired("CONNECTED", false);
        assertNull("no chat package: no card", GatewayPresenter.present(in, PairingProgress.IDLE).chat);
        assertFalse(GatewayPresenter.onlyChatModels(GatewayPresenter.present(in, PairingProgress.IDLE)));
        in.chatEndpointPort = 8089;
        in.chats.add(chat("gemma", "off", Double.NaN));
        in.chatEndpoint = "off";
        UiState.ChatCard off = GatewayPresenter.present(in, PairingProgress.IDLE).chat;
        assertTrue("only chat models: the Models card does not say \"No models yet\"",
                GatewayPresenter.onlyChatModels(GatewayPresenter.present(in, PairingProgress.IDLE)));
        GatewayInput.Model clip = new GatewayInput.Model();
        clip.id = "clip"; clip.name = ""; clip.version = "1"; clip.state = "loaded";
        in.models.add(clip);
        assertFalse(GatewayPresenter.onlyChatModels(GatewayPresenter.present(in, PairingProgress.IDLE)));
        in.models.clear();
        assertFalse(off.engineOn);
        assertEquals(UiState.ChatState.OFF, off.rows.get(0).state);
        assertEquals(UiState.EndpointState.OFF, off.endpoint);
        assertEquals(4096, off.rows.get(0).contextSize);
        assertNull(off.rows.get(0).tokensPerSecond);

        in.chatEngine = true;
        in.chats.clear();
        in.chats.add(chat("gemma", "loaded", 12.345));
        in.chats.get(0).signed = true;
        in.chats.add(chat("qwen", "loading", Double.NaN));
        GatewayInput.Chat failed = chat("phi", "failed", Double.NaN);
        failed.error = "cannot read the model file: /data/user/0/dev.kinherd.app/files/models/phi/model.gguf (Permission denied)";
        in.chats.add(failed);
        in.chats.add(chat("old", "revoked", 3.0));
        in.chatEndpoint = "listening";
        UiState.ChatCard on = GatewayPresenter.present(in, PairingProgress.IDLE).chat;
        assertTrue(on.engineOn);
        assertEquals(UiState.EndpointState.LISTENING, on.endpoint);
        assertEquals("127.0.0.1:8089", on.address);
        assertEquals(UiState.ChatState.LOADED, on.rows.get(0).state);
        assertEquals("12.3", on.rows.get(0).tokensPerSecond);
        assertTrue(on.rows.get(0).signed);
        assertFalse(on.rows.get(1).signed);
        assertEquals(UiState.ChatState.LOADING, on.rows.get(1).state);
        assertEquals(UiState.ChatState.NOT_LOADED, on.rows.get(2).state);
        assertEquals("the card shows the file name, not its path", "cannot read the model file: model.gguf (Permission denied)", on.rows.get(2).error);
        assertEquals(UiState.ChatState.REVOKED, on.rows.get(3).state);

        in.chatEndpoint = "port_in_use";
        UiState s = GatewayPresenter.present(in, PairingProgress.IDLE);
        assertEquals(UiState.EndpointState.PORT_IN_USE, s.chat.endpoint);
        assertNotEquals("the digest sees the chat card", GatewayPresenter.present(paired("CONNECTED", false), PairingProgress.IDLE).digest, s.digest);
    }
}
