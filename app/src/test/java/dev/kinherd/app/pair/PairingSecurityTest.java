// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.config.ConfigException;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;

/**
 * Pairing hardening: the device authorization polling state machine, refusal to re-point a paired node, publisher
 * keys only via out-of-band keyIds, provisioning files, and hub certificate pins.
 */
public class PairingSecurityTest {
    static final String TOKEN = "node-token-".repeat(4);
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    final MockWebServer hub = new MockWebServer();
    final AtomicLong now = new AtomicLong(1_000_000);
    final List<Long> sleeps = new ArrayList<>();
    final DeviceFlow.Sleeper sleeper = ms -> { sleeps.add(ms); now.addAndGet(ms); };

    @Before public void setUp() throws Exception { hub.start(); }
    @After public void tearDown() throws Exception { hub.close(); }

    OkHttpClient http() {
        return new OkHttpClient.Builder().addInterceptor(ch -> ch.proceed(ch.request().newBuilder()
                .url(ch.request().url().newBuilder().scheme("http").build()).build())).build();
    }

    PairingPayload payload() { return PairingPayload.deviceFlow(hub.url("/").toString().replace("http://", "https://")); }

    static MockResponse json(int code, String body) { return new MockResponse.Builder().code(code).body(body).build(); }

    static final String START = "{\"deviceCode\":\"dc-secret\",\"userCode\":\"WXYZ-1234\",\"verificationUrl\":\"https://hub/admin/pair\",\"interval\":5,\"expiresIn\":600}";
    static final String OK = "{\"nodeToken\":\"" + TOKEN + "\",\"hubName\":\"home-hub\",\"wsUrl\":\"wss://hub.example.com/v1/nodes/connect\",\"pending\":false}";

    // ---- device authorization flow ----

    @Test public void deviceFlowPollsThroughPendingAndSlowDownUntilApproved() throws Exception {
        hub.enqueue(json(200, START));
        hub.enqueue(json(428, "{\"error\":{\"code\":\"authorization_pending\",\"message\":\"waiting\"}}"));
        hub.enqueue(json(429, "{\"error\":{\"code\":\"slow_down\",\"message\":\"slower\"}}"));
        hub.enqueue(json(400, "{\"error\":\"authorization_pending\"}")); // RFC 8628 form
        hub.enqueue(json(200, OK));
        DeviceFlow f = new DeviceFlow(http(), sleeper, now::get);
        DeviceFlow.Authorization a = f.start(payload(), "tv", new JSONObject().put("model", "TV"));
        assertEquals("WXYZ-1234", a.userCode);
        assertFalse(a.toString().contains("dc-secret"));
        PairingClient.Result r = f.poll(payload(), a, null);
        assertEquals(TOKEN, r.nodeToken);
        assertEquals(List.of(5000L, 5000L, 10000L, 10000L), sleeps); // slow_down adds 5 s
        RecordedRequest start = hub.takeRequest();
        assertEquals("/v1/nodes/pair/device", start.getUrl().encodedPath());
        assertEquals("tv", new JSONObject(start.getBody().utf8()).getString("name"));
        RecordedRequest poll = hub.takeRequest();
        assertEquals("/v1/nodes/pair/device/token", poll.getUrl().encodedPath());
        assertEquals("dc-secret", new JSONObject(poll.getBody().utf8()).getString("deviceCode"));
    }

    /** A full account is not "an admin denied this device": the hub's words reach the person (A3-07). */
    @Test public void deviceLimitAndDenialKeepTheHubsMessage() throws Exception {
        DeviceFlow f = new DeviceFlow(http(), sleeper, now::get);
        hub.enqueue(json(200, START));
        hub.enqueue(json(403, "{\"error\":{\"code\":\"device_limit\",\"message\":\"this account has reached its device limit; remove a device first\"}}"));
        DeviceFlow.Authorization a = f.start(payload(), "tv", null);
        String m = expectPairingError(() -> f.poll(payload(), a, null), "remove a device first");
        assertEquals(dev.kinherd.app.ui.Problems.Pairing.DEVICE_LIMIT, dev.kinherd.app.ui.Problems.pairing("Pairing failed: " + m));
        // an older hub answered the limit with access_denied: still recognised by its message
        hub.enqueue(json(403, "{\"error\":{\"code\":\"access_denied\",\"message\":\"this account has reached its device limit; remove a device first\"}}"));
        m = expectPairingError(() -> f.poll(payload(), a, null), "device limit");
        assertEquals(dev.kinherd.app.ui.Problems.Pairing.DEVICE_LIMIT, dev.kinherd.app.ui.Problems.pairing("Pairing failed: " + m));
        hub.enqueue(json(403, "{\"error\":{\"code\":\"access_denied\",\"message\":\"denied on the account page\"}}"));
        m = expectPairingError(() -> f.poll(payload(), a, null), "denied on the account page");
        assertEquals(dev.kinherd.app.ui.Problems.Pairing.DENIED, dev.kinherd.app.ui.Problems.pairing("Pairing failed: " + m));
        assertFalse(m, m.contains("admin"));
    }

    @Test public void deviceFlowEndsOnDenialExpiryOrDeadline() throws Exception {
        DeviceFlow f = new DeviceFlow(http(), sleeper, now::get);
        hub.enqueue(json(200, START));
        hub.enqueue(json(403, "{\"error\":{\"code\":\"access_denied\"}}"));
        DeviceFlow.Authorization a = f.start(payload(), "tv", null);
        expectPairingError(() -> f.poll(payload(), a, null), "denied");
        hub.enqueue(json(403, "{\"error\":{\"code\":\"expired_token\"}}"));
        expectPairingError(() -> f.poll(payload(), a, null), "expired");
        // the hub never answers yes: the node gives up at expiresIn without asking forever
        hub.enqueue(json(200, START.replace("\"expiresIn\":600", "\"expiresIn\":12")));
        DeviceFlow.Authorization b = f.start(payload(), "tv", null);
        for (int i = 0; i < 2; i++) hub.enqueue(json(428, "{\"error\":{\"code\":\"authorization_pending\"}}"));
        expectPairingError(() -> f.poll(payload(), b, null), "expired before an admin approved");
        hub.enqueue(json(503, "{}"));
        expectPairingError(() -> f.start(payload(), "tv", null), "HTTP 503");
    }

    interface Call { void run() throws Exception; }

    static String expectPairingError(Call c, String why) throws Exception {
        try { c.run(); fail("no error"); }
        catch (PairingClient.PairingException e) { assertTrue(e.getMessage(), e.getMessage().contains(why)); return e.getMessage(); }
        return null;
    }

    // ---- hub pin: no re-pointing ----

    @Test public void pairedNodeRefusesAnotherHub() throws Exception {
        String pin = new HubPin("https://hub.example.com", "wss://hub.example.com/v1/nodes/connect", null).toJson();
        HubPin.checkRepoint(null, "https://evil.example");              // not paired: allowed
        HubPin.checkRepoint(pin, "https://hub.example.com:443/");       // same hub: allowed (token renewal)
        try { HubPin.checkRepoint(pin, "https://evil.example"); fail(); }
        catch (HubPin.RepointException e) { assertTrue(e.getMessage().contains("Reset pairing")); }
        try { HubPin.checkRepoint(pin, "https://hub.example.com:8443"); fail(); }
        catch (HubPin.RepointException expected) {}
    }

    @Test public void editedConfigCannotSendTheTokenElsewhere() throws Exception {
        String pin = new HubPin("https://192.168.50.20:8080", "wss://hub.example.com/v1/nodes/connect", "ab".repeat(32)).toJson();
        String good = "{\"role\":\"node\",\"hub\":{\"url\":\"wss://hub.example.com/v1/nodes/connect\",\"certSha256\":\"" + "ab".repeat(32) + "\"}}";
        assertEquals(TOKEN, GatewayConfig.parse(good, "TV", TOKEN, pin).hubLink.token);
        try { GatewayConfig.parse(good.replace("hub.example.com", "evil.example"), "TV", TOKEN, pin); fail(); }
        catch (ConfigException e) { assertTrue(e.getMessage(), e.getMessage().contains("not the paired hub")); }
        try { GatewayConfig.parse(good.replace("ab".repeat(32), "cd".repeat(32)), "TV", TOKEN, pin); fail(); }
        catch (ConfigException e) { assertTrue(e.getMessage(), e.getMessage().contains("certSha256")); }
        TokenVault v = new TokenVault.Memory();
        v.put(TOKEN);
        v.setPin(pin);
        v.clear(); // local reset forgets both
        assertNull(v.get());
        assertNull(v.pin());
        HubPin.checkRepoint(v.pin(), "https://other.example");
        assertFalse(new JSONObject(ConfigEdits.resetPairing(good, false)).has("hub"));
    }

    // ---- publisher keys only via out-of-band keyIds ----

    static JSONArray offered() throws Exception {
        String other = java.util.Base64.getEncoder().encodeToString(TestKeys.OTHER_PUBLIC);
        return new JSONArray("[" + TestKeys.configEntry() + ",{\"keyId\":\"" + Ed25519.keyId(TestKeys.OTHER_PUBLIC) + "\",\"publicKey\":\"" + other + "\"},{\"publicKey\":\"junk\"}]");
    }

    @Test public void hubOfferedKeysNeedAnOutOfBandKeyId() throws Exception {
        String mine = Ed25519.keyId(TestKeys.PUBLIC);
        PublisherTrust none = PublisherTrust.select(offered(), List.of());
        assertEquals(0, none.accepted.length());
        assertEquals(2, none.unconfirmed.length());                  // left for on-screen fingerprint confirmation
        assertFalse(none.verifiedOutOfBand());
        PublisherTrust one = PublisherTrust.select(offered(), List.of(mine));
        assertEquals(1, one.accepted.length());
        assertEquals(mine, one.accepted.getJSONObject(0).getString("keyId"));
        assertTrue(one.verifiedOutOfBand());
        PublisherTrust missing = PublisherTrust.select(offered(), List.of(mine, "0123456789abcdef"));
        assertEquals(List.of("0123456789abcdef"), missing.missing);
        assertFalse(missing.verifiedOutOfBand());
        // a hub lying about keyId: the id is computed from the key, so it cannot claim the listed one
        JSONArray liar = new JSONArray().put(new JSONObject().put("keyId", mine).put("publicKey", java.util.Base64.getEncoder().encodeToString(TestKeys.OTHER_PUBLIC)));
        assertEquals(0, PublisherTrust.select(liar, List.of(mine)).accepted.length());
        assertEquals(64 + 15, PublisherTrust.fingerprint(java.util.Base64.getEncoder().encodeToString(TestKeys.PUBLIC)).length());
    }

    @Test public void pairedConfigTrustsOnlyWhatItIsGivenAndAutoApplyIsExplicit() throws Exception {
        ConfigEdits.Edit e = ConfigEdits.paired("", "wss://hub.example.com/v1/nodes/connect", null, "home-hub", null, false, TOKEN, "TV");
        JSONObject o = new JSONObject(e.text);
        assertFalse(o.has("trustedPublishers"));
        assertFalse(o.getBoolean("autoApplyRecipes"));
        assertFalse(GatewayConfig.parse(e.text, "TV", TOKEN, null).autoApplyRecipes);
        String trusted = ConfigEdits.trustPublishers(e.text, new JSONArray("[" + TestKeys.configEntry() + "]"), TOKEN, "TV").text;
        assertEquals(1, GatewayConfig.parse(trusted, "TV", TOKEN, null).trustedPublishers.size());
        assertTrue(GatewayConfig.parse(ConfigEdits.set(trusted, "autoApplyRecipes", true, TOKEN, "TV").text, "TV", TOKEN, null).autoApplyRecipes);
        String pinnedCert = ConfigEdits.paired("", "wss://hub.example.com/v1/nodes/connect", "ef".repeat(32), "h", null, false, TOKEN, "TV").text;
        assertEquals("ef".repeat(32), GatewayConfig.parse(pinnedCert, "TV", TOKEN, null).hubLink.certSha256);
    }

    // ---- payload and provisioning files ----

    @Test public void payloadCarriesOutOfBandKeysAndCertPin() {
        PairingPayload p = PairingPayload.parse("{\"v\":1,\"hub\":\"https://hub.example.com\",\"code\":\"ABCD2345\",\"publishers\":[\"0123456789ABCDEF\"],"
                + "\"hubCertSha256\":\"" + "AB:".repeat(31) + "AB\"}");
        assertEquals(List.of("0123456789abcdef"), p.publishers);
        assertEquals("ab".repeat(32), p.hubCertSha256);
        assertFalse(p.deviceFlow());
        assertTrue(PairingPayload.parse("{\"v\":1,\"hub\":\"https://hub.example.com\"}").deviceFlow());
        for (String bad : new String[]{"{\"hub\":\"https://x\",\"publishers\":[\"short\"]}", "{\"hub\":\"https://x\",\"hubCertSha256\":\"zz\"}"})
            try { PairingPayload.parse(bad); fail(bad); } catch (IllegalArgumentException expected) {}
    }

    @Test public void provisioningFilesActOnce() throws Exception {
        File dir = tmp.newFolder();
        assertNull(ProvisioningFiles.takeRequest(dir));
        Files.write(new File(dir, ProvisioningFiles.REQUEST).toPath(),
                "{\"v\":1,\"hub\":\"https://hub.example.com\",\"code\":\"ABCD2345\",\"headless\":true,\"autoApplyRecipes\":true}".getBytes(StandardCharsets.UTF_8));
        assertTrue(ProvisioningFiles.hasRequest(dir));
        assertEquals("ABCD2345", ProvisioningFiles.peekRequest(dir).code); // peek keeps it
        PairingPayload p = ProvisioningFiles.takeRequest(dir);
        assertEquals(Boolean.TRUE, p.headless);
        assertEquals(Boolean.TRUE, p.autoApplyRecipes);
        assertFalse(ProvisioningFiles.hasRequest(dir));                  // taken: acts once
        Files.write(new File(dir, ProvisioningFiles.REQUEST).toPath(), "garbage".getBytes(StandardCharsets.UTF_8));
        try { ProvisioningFiles.peekRequest(dir); fail(); } catch (java.io.IOException expected) {}
        assertFalse(ProvisioningFiles.hasRequest(dir));                  // a bad request is dropped
        assertFalse(ProvisioningFiles.takeReset(dir));
        assertTrue(new File(dir, ProvisioningFiles.RESET).createNewFile());
        assertTrue(ProvisioningFiles.takeReset(dir));
        assertFalse(ProvisioningFiles.takeReset(dir));
    }

    @Test public void pairAnswerReportsPendingApproval() throws Exception {
        hub.enqueue(json(201, OK.replace("\"pending\":false", "\"pending\":true")));
        PairingClient.Result r = new PairingClient(http()).pair(PairingPayload.of(hub.url("/").toString().replace("http://", "https://"), "ABCD2345"), "tv", null);
        assertTrue(r.pending);
    }

    @Test public void provisioningNeedsApi30AndResetNeverActsAlone() {
        assertFalse(ProvisioningFiles.supported(29));
        assertTrue(ProvisioningFiles.supported(30));
        assertEquals(ProvisioningFiles.ResetAction.NONE, ProvisioningFiles.resetAction(true, false, true));
        assertEquals(ProvisioningFiles.ResetAction.ASK_ON_SCREEN, ProvisioningFiles.resetAction(false, true, true));
        assertEquals(ProvisioningFiles.ResetAction.ASK_ON_SCREEN, ProvisioningFiles.resetAction(false, true, false));
        assertEquals(ProvisioningFiles.ResetAction.RESET_THEN_PAIR, ProvisioningFiles.resetAction(true, true, true));
        assertEquals(ProvisioningFiles.ResetAction.IGNORE, ProvisioningFiles.resetAction(true, true, false));
    }

    @Test public void provisioningFileKeysFollowTheOutOfBandRule() throws Exception {
        // trustedPublishers given in the file but not listed in its "publishers": not trusted
        PairingPayload p = PairingPayload.parse("{\"v\":1,\"hub\":\"https://hub.example.com\",\"code\":\"ABCD2345\",\"trustedPublishers\":["
                + TestKeys.configEntry() + "]}");
        assertEquals(0, PublisherTrust.select(p.trustedPublishers, p.publishers).accepted.length());
        PairingPayload listed = PairingPayload.parse("{\"v\":1,\"hub\":\"https://hub.example.com\",\"code\":\"ABCD2345\",\"publishers\":[\""
                + Ed25519.keyId(TestKeys.PUBLIC) + "\"],\"trustedPublishers\":[" + TestKeys.configEntry() + "]}");
        assertTrue(PublisherTrust.select(listed.trustedPublishers, listed.publishers).verifiedOutOfBand());
    }

    @Test public void rePairingCannotDropOrSwapAPinnedCertificate() throws Exception {
        String cert = "ab".repeat(32), other = "cd".repeat(32);
        String pinned = new HubPin("https://hub.example.com", "wss://hub.example.com/v1/nodes/connect", cert).toJson();
        HubPin.checkRepoint(pinned, "https://hub.example.com", cert);           // same hub, same certificate: ok
        for (String bad : new String[]{null, other})
            try { HubPin.checkRepoint(pinned, "https://hub.example.com", bad); fail(String.valueOf(bad)); }
            catch (HubPin.RepointException e) { assertTrue(e.getMessage(), e.getMessage().contains("hubCertSha256")); }
        assertEquals(cert, HubPin.certFor(pinned, null));                        // pairing traffic keeps the old pin
        assertEquals(cert, HubPin.certFor(pinned, other));
        String noCert = new HubPin("https://hub.example.com", "wss://hub.example.com/v1/nodes/connect", null).toJson();
        HubPin.checkRepoint(noCert, "https://hub.example.com", cert);           // adding a pin is fine
        assertEquals(cert, HubPin.certFor(noCert, cert));
        assertNull(HubPin.certFor(null, null));
    }

    @Test public void pairingAnswerCannotRedirectTheNode() throws Exception {
        HubPin.checkAnswer(null, "https://hub.example.com", "wss://hub.example.com/v1/nodes/connect");
        for (String ws : new String[]{"wss://evil.example/v1/nodes/connect", "wss://hub.example.com:8443/v1/nodes/connect"})
            try { HubPin.checkAnswer(null, "https://hub.example.com", ws); fail(ws); }
            catch (HubPin.RepointException e) { assertTrue(e.getMessage().contains("refused")); }
        String pinned = new HubPin("https://192.168.50.20:8080", "wss://hub.example.com/v1/nodes/connect", null).toJson();
        HubPin.checkAnswer(pinned, "https://192.168.50.20:8080", "wss://hub.example.com/v1/nodes/connect"); // re-pair: the pinned link
        try { HubPin.checkAnswer(pinned, "https://192.168.50.20:8080", "wss://192.168.50.20:8080/v1/nodes/connect"); fail(); }
        catch (HubPin.RepointException expected) {}
    }
}
