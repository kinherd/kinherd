// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.sealing.NodeSealing;
import dev.kinherd.app.sealing.Sealing;

import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.concurrent.atomic.AtomicLong;

/** Sealed relay jobs through the hub link (docs/E2E.md §6), with the HubLinkTest fakes. */
public class HubLinkSealedTest extends HubLinkTest {
    final AtomicLong clock = new AtomicLong(1_798_761_600);
    NodeSealing sealing;

    HubLinkTest.FakeSocket sealedNode() throws Exception {
        return sealedNode("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30,\"node\":\"pixel\",\"sealingNonce\":\"bm9uY2U=\"}");
    }

    HubLinkTest.FakeSocket sealedNode(String welcome) throws Exception {
        sealing = new NodeSealing(Sealing.ed25519Signer(new byte[32]), clock::get);
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, new HubLink.Backend() {
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body) { return backend.run(hubName, model, ct, body); }
            @Override public org.json.JSONArray models() { return backend.models(); }
            @Override public int queue() { return 0; }
            @Override public java.util.List<dev.kinherd.app.sched.RunStats> stats() { return java.util.List.of(); }
            @Override public NodeSealing sealing() { return sealing; }
        }, timer, Runnable::run, 4, new Backoff(1_000, 60_000, () -> 0.0), now::get, "pixel-7-pro", "0.3", new JSONObject());
        link.start();
        HubLinkTest.FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub(welcome);
        return s;
    }

    static String sealedRun(String id, String model, byte[] env) throws Exception {
        return new JSONObject().put("type", "run").put("id", id).put("model", model).put("contentType", Sealing.CONTENT_TYPE)
                .put("bodyB64", Base64.getEncoder().encodeToString(env)).toString();
    }

    @Test public void sealedJobsOpenRunAndSealTheAnswer() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode();
        JSONObject hello = s.ofType("hello").get(0);
        Sealing.JobKey jk = Sealing.JobKey.parse(hello.getJSONObject("jobKey"));
        assertEquals(sealing.fingerprint(), jk.trust(clock.get(), sealing.shortFingerprint(), false));
        JSONObject proof = s.ofType("jobKeyProof").get(0); // answers the welcome's nonce with the device key
        assertEquals(jk.kid, proof.getString("kid"));
        jk.verifyProof("home-hub", "bm9uY2U=", proof.getString("sig"));
        assertEquals("software", sealing.mode());
        assertTrue(link.describe(), link.describe().contains("Sealing key: " + sealing.shortFingerprint() + " (software) · pending proof"));
        s.hub(new JSONObject().put("type", "jobKeyStatus").put("kid", jk.kid).put("status", "active").toString());
        assertEquals("active", sealing.proofState());
        timer.advance(30_000);
        assertEquals(1, s.ofType("jobKeyProof").size()); // active: no retry

        Sealing.Sealed req = Sealing.sealRequest(jk.pub, new Sealing.Binding("pixel", "clip", ""), "image/jpeg",
                "secret".getBytes(StandardCharsets.UTF_8), clock.get());
        s.hub(sealedRun("s1", "clip", req.envelope));
        JSONObject res = s.last();
        assertEquals(200, res.getInt("status"));
        JSONObject body = res.getJSONObject("body");
        assertFalse(body.has("output"));
        JSONObject inner = req.pending.openAnswer(body);
        assertEquals(0.6, inner.getJSONObject("output").getJSONArray("embedding").getDouble(0), 0);
        assertEquals("home-hub clip image/jpeg secret", backend.calls.get(backend.calls.size() - 1)); // the inner body ran

        s.hub(sealedRun("s2", "clip", req.envelope)); // replay
        assertEquals(409, s.last().getInt("status"));
        assertEquals("sealed_replay", s.last().getJSONObject("body").getJSONObject("error").getString("code"));

        Sealing.Sealed other = Sealing.sealRequest(jk.pub, new Sealing.Binding("pixel", "nope", ""), "image/jpeg", new byte[]{1}, clock.get());
        s.hub(sealedRun("s3", "nope", other.envelope));
        JSONObject err = s.last().getJSONObject("body");
        assertEquals(404, s.last().getInt("status"));
        assertEquals("model_not_found", err.getJSONObject("error").getString("code"));
        assertEquals("sealed", err.getJSONObject("error").getString("message"));
        assertTrue(new String(other.pending.openResponse(Base64.getDecoder().decode(err.getString("sealed"))).body, StandardCharsets.UTF_8).contains("no model"));

        Sealing.Sealed wrongNode = Sealing.sealRequest(jk.pub, new Sealing.Binding("pixel-7-pro", "clip", ""), "image/jpeg", new byte[]{1}, clock.get());
        s.hub(sealedRun("s4", "clip", wrongNode.envelope)); // the hello label, not the hub's name for the node
        assertEquals(400, s.last().getInt("status"));
    }

    /** Sealed chat (docs/E2E.md §6): the inner chat request runs in one piece; token counts go out in the clear. */
    @Test public void sealedChatCarriesTheTokenUsageOutsideTheCiphertext() throws Exception {
        sealing = new NodeSealing(Sealing.ed25519Signer(new byte[32]), clock::get);
        java.util.List<String> got = new java.util.ArrayList<>();
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, new HubLink.Backend() {
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body) { throw new AssertionError("4-arg run"); }
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body, String path, Boolean otherOwner) {
                got.add(model + " " + ct + " " + new String(body, StandardCharsets.UTF_8) + " other=" + otherOwner);
                try {
                    return new HubLink.Answer(200, "{\"object\":\"chat.completion\",\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"none\"}}]}",
                            0, new JSONObject().put("input_tokens", 311).put("output_tokens", 10));
                } catch (org.json.JSONException e) { throw new RuntimeException(e); }
            }
            @Override public org.json.JSONArray models() { return backend.models(); }
            @Override public int queue() { return 0; }
            @Override public java.util.List<dev.kinherd.app.sched.RunStats> stats() { return java.util.List.of(); }
            @Override public NodeSealing sealing() { return sealing; }
        }, timer, Runnable::run, 4, new Backoff(1_000, 60_000, () -> 0.0), now::get, "pixel-7-pro", "0.3", new JSONObject());
        link.start();
        HubLinkTest.FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"pixel\",\"sealingNonce\":\"bm9uY2U=\"}");
        Sealing.JobKey jk = Sealing.JobKey.parse(s.ofType("hello").get(0).getJSONObject("jobKey"));
        String ask = "{\"messages\":[{\"role\":\"user\",\"content\":\"which archetype\"}],\"max_tokens\":256}";
        Sealing.Sealed req = Sealing.sealRequest(jk.pub, new Sealing.Binding("pixel", "ygo101-e2b", ""), "application/json",
                ask.getBytes(StandardCharsets.UTF_8), clock.get());
        s.hub(new JSONObject(sealedRun("c1", "ygo101-e2b", req.envelope)).put("otherOwner", false).toString());
        JSONObject res = s.last();
        assertEquals(200, res.getInt("status"));
        assertEquals(311, res.getJSONObject("usage").getInt("input_tokens"));
        assertEquals(10, res.getJSONObject("usage").getInt("output_tokens"));
        assertFalse(res.toString(), res.toString().contains("which archetype")); // the question never leaves sealed
        assertEquals("chat.completion", req.pending.openAnswer(res.getJSONObject("body")).getString("object"));
        assertEquals("ygo101-e2b application/json " + ask + " other=false", got.get(0));
    }

    /** That a job was sealed comes from opening its envelope, never from what the frame or the request says. */
    @Test public void onlyAnOpenedEnvelopeMakesAJobSealed() throws Exception {
        sealing = new NodeSealing(Sealing.ed25519Signer(new byte[32]), clock::get);
        java.util.List<String> got = new java.util.ArrayList<>();
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, new HubLink.Backend() {
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body) { throw new AssertionError("4-arg run"); }
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body, String path, Boolean otherOwner,
                                                dev.kinherd.app.chat.ChatModels.Job job) {
                got.add("sealed=" + job.sealed() + " other=" + otherOwner);
                return new HubLink.Answer(200, "{}");
            }
            @Override public org.json.JSONArray models() { return backend.models(); }
            @Override public int queue() { return 0; }
            @Override public java.util.List<dev.kinherd.app.sched.RunStats> stats() { return java.util.List.of(); }
            @Override public NodeSealing sealing() { return sealing; }
        }, timer, Runnable::run, 4, new Backoff(1_000, 60_000, () -> 0.0), now::get, "pixel-7-pro", "0.3", new JSONObject());
        link.start();
        HubLinkTest.FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"pixel\"}");
        byte[] ask = "{\"sealed\":true,\"messages\":[]}".getBytes(StandardCharsets.UTF_8);
        s.hub(new JSONObject().put("type", "run").put("id", "o1").put("model", "gemma").put("contentType", "application/json").put("sealed", true)
                .put("bind", "name").put("otherOwner", true).put("bodyB64", Base64.getEncoder().encodeToString(ask)).toString());
        Sealing.JobKey jk = Sealing.JobKey.parse(s.ofType("hello").get(0).getJSONObject("jobKey"));
        Sealing.Sealed req = Sealing.sealRequest(jk.pub, new Sealing.Binding("pixel", "gemma", ""), "application/json", ask, clock.get());
        s.hub(new JSONObject(sealedRun("o2", "gemma", req.envelope)).put("otherOwner", true).toString());
        s.hub(sealedRun("o3", "gemma", new byte[80])); // does not open: nothing runs
        assertEquals(java.util.List.of("sealed=false other=true", "sealed=true other=true"), got);
    }

    @Test public void rotationKeepsThePreviousKey() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode();
        Sealing.JobKey first = Sealing.JobKey.parse(sealing.bundle());
        assertNull(sealing.rotateIfDue());
        timer.advance(30_000); // unchanged bundles are repeated in every heartbeat (a lost rotation gets resent)
        assertEquals(first.kid, s.ofType("heartbeat").get(s.ofType("heartbeat").size() - 1).getJSONObject("jobKey").getString("kid"));
        clock.addAndGet(NodeSealing.ROTATE_EVERY);
        timer.advance(30_000); // the next heartbeat carries the rotated bundle
        JSONObject hb = s.ofType("heartbeat").get(s.ofType("heartbeat").size() - 1);
        Sealing.JobKey second = Sealing.JobKey.parse(hb.getJSONObject("jobKey"));
        assertFalse(first.kid.equals(second.kid));
        assertEquals(first.fingerprint(), second.fingerprint()); // same device key
        assertNotNull(sealing.jobPrivate(first.kid));
        clock.addAndGet(NodeSealing.LIFETIME - NodeSealing.ROTATE_EVERY);
        assertNull(sealing.jobPrivate(first.kid));
        assertNotNull(sealing.jobPrivate(second.kid));
    }

    @Test public void withoutSealingSealedJobsAreRefused() throws Exception {
        HubLinkTest.FakeSocket s = connected(); // the plain FakeBackend has no sealing
        assertFalse(s.ofType("hello").get(0).has("jobKey"));
        s.hub(sealedRun("x", "clip", new byte[80]));
        assertEquals(409, s.last().getInt("status"));
    }

    @Test public void refusedProofIsRetriedOnce() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode();
        String kid = s.ofType("jobKeyProof").get(0).getString("kid");
        s.hub(new JSONObject().put("type", "jobKeyStatus").put("kid", kid).put("status", "refused").put("reason", "nope").toString());
        assertEquals("refused: nope", sealing.proofState());
        assertTrue(link.status().lastError.contains("refused"));
        timer.advance(30_000);
        assertEquals(2, s.ofType("jobKeyProof").size());
        timer.advance(30_000);
        assertEquals(2, s.ofType("jobKeyProof").size()); // only once
    }

    /**
     * Seller alias (docs/E2E.md §3): the hello lists seal-alias, and a sealed run opens with exactly the name the
     * run's "bind" names, never the other one, so a buyer cannot confirm a guessed real name.
     */
    @Test public void sealedRunsOpenWithTheOneBindingTheHubNames() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"alice.tv\","
                + "\"sealAlias\":\"dev-abcdefghijklmnop\"}");
        JSONObject hello = s.ofType("hello").get(0);
        assertEquals("seal-alias", hello.getJSONArray("features").getString(0));
        Sealing.JobKey jk = Sealing.JobKey.parse(hello.getJSONObject("jobKey"));

        Sealing.Sealed toAlias = Sealing.sealRequest(jk.pub, new Sealing.Binding("dev-abcdefghijklmnop", "clip", ""), "image/jpeg", new byte[]{1}, clock.get());
        s.hub(new JSONObject(sealedRun("a1", "clip", toAlias.envelope)).put("bind", "alias").toString());
        assertEquals(200, s.last().getInt("status"));
        JSONObject inner = toAlias.pending.openAnswer(s.last().getJSONObject("body"));
        assertFalse(inner.has("servedBy"));                                   // the registered name never goes inside

        Sealing.Sealed guess = Sealing.sealRequest(jk.pub, new Sealing.Binding("alice.tv", "clip", ""), "image/jpeg", new byte[]{2}, clock.get());
        s.hub(new JSONObject(sealedRun("a2", "clip", guess.envelope)).put("bind", "alias").toString());
        assertEquals(400, s.last().getInt("status"));                         // another account guessing the real name
        assertEquals("sealed_invalid", s.last().getJSONObject("body").getJSONObject("error").getString("code"));

        Sealing.Sealed own = Sealing.sealRequest(jk.pub, new Sealing.Binding("dev-abcdefghijklmnop", "clip", ""), "image/jpeg", new byte[]{3}, clock.get());
        s.hub(sealedRun("a3", "clip", own.envelope));                         // bind absent = the name: the alias does not open
        assertEquals(400, s.last().getInt("status"));

        Sealing.Sealed byName = Sealing.sealRequest(jk.pub, new Sealing.Binding("alice.tv", "clip", ""), "image/jpeg", new byte[]{4}, clock.get());
        s.hub(new JSONObject(sealedRun("a4", "clip", byName.envelope)).put("bind", "name").toString());
        assertEquals(200, s.last().getInt("status"));
    }

    /** The hello says that this node refuses an unsealed chat of another owner, so the hub asks another device. */
    @Test public void helloSaysThatOthersChatsMustBeSealed() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"alice.tv\"}");
        assertTrue(s.ofType("hello").get(0).getJSONArray("features").toString().contains("\"sealed-others\""));
    }

    @Test public void anAliasBindingWithoutAnAliasOpensNothing() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"alice.tv\"}");
        Sealing.JobKey jk = Sealing.JobKey.parse(s.ofType("hello").get(0).getJSONObject("jobKey"));
        Sealing.Sealed byName = Sealing.sealRequest(jk.pub, new Sealing.Binding("alice.tv", "clip", ""), "image/jpeg", new byte[]{5}, clock.get());
        s.hub(new JSONObject(sealedRun("b1", "clip", byName.envelope)).put("bind", "alias").toString());
        assertEquals(400, s.last().getInt("status"));
    }

    /**
     * Per-buyer keys (docs/E2E.md §3): the hello lists per-buyer-keys, a jobKeyFor gets that buyer's v2 bundle and
     * proof, and a run naming the buyer opens only with that buyer's keys and the run's alias.
     */
    @Test public void perBuyerKeys() throws Exception {
        HubLinkTest.FakeSocket s = perBuyerNode();
        org.json.JSONArray fs = s.ofType("hello").get(0).getJSONArray("features");
        assertEquals("seal-alias", fs.getString(0));
        assertEquals("per-buyer-keys", fs.getString(1));
        String a = "aaaaaaaaaaaaaaaaaaaaaaaaaa", b = "bbbbbbbbbbbbbbbbbbbbbbbbbb";
        s.hub(new JSONObject().put("type", "jobKeyFor").put("buyer", a).put("nonce", "bm9uY2U=").toString());
        JSONObject ans = s.last();
        assertEquals("buyerJobKey", ans.getString("type"));
        Sealing.JobKey ja = Sealing.JobKey.parse(ans.getJSONObject("jobKey"));
        assertEquals(2, ja.v);
        ja.verifyBuyerProof("cell", "bm9uY2U=", a, ans.getString("sig"));
        Sealing.JobKey own = Sealing.JobKey.parse(s.ofType("hello").get(0).getJSONObject("jobKey"));
        assertFalse(ja.fingerprint().equals(own.fingerprint()));

        Sealing.Sealed req = Sealing.sealRequest(ja.pub, new Sealing.Binding("dev-buyeraaaaaaaaaaaa", "clip", ""), "image/jpeg", new byte[]{1}, clock.get());
        s.hub(new JSONObject(sealedRun("b1", "clip", req.envelope)).put("bind", "alias").put("buyer", a).put("alias", "dev-buyeraaaaaaaaaaaa").toString());
        assertEquals(200, s.last().getInt("status"));
        assertFalse(req.pending.openAnswer(s.last().getJSONObject("body")).has("servedBy"));

        Sealing.Sealed other = Sealing.sealRequest(ja.pub, new Sealing.Binding("dev-buyeraaaaaaaaaaaa", "clip", ""), "image/jpeg", new byte[]{2}, clock.get());
        s.hub(new JSONObject(sealedRun("b2", "clip", other.envelope)).put("bind", "alias").put("buyer", b).put("alias", "dev-buyeraaaaaaaaaaaa").toString());
        assertEquals(409, s.last().getInt("status")); // another buyer's keys never open it
        s.hub(new JSONObject(sealedRun("b3", "clip", other.envelope)).put("bind", "alias").put("buyer", a).put("alias", "dev-abcdefghijklmnop").toString());
        assertEquals(400, s.last().getInt("status")); // bound to the run's alias only, not the welcome's
        s.hub(new JSONObject(sealedRun("b4", "clip", other.envelope)).put("buyer", a).put("alias", "dev-buyeraaaaaaaaaaaa").toString());
        assertEquals(409, s.last().getInt("status")); // a buyer without bind=alias: refused
        Sealing.Sealed toOwn = Sealing.sealRequest(own.pub, new Sealing.Binding("dev-buyeraaaaaaaaaaaa", "clip", ""), "image/jpeg", new byte[]{3}, clock.get());
        s.hub(new JSONObject(sealedRun("b5", "clip", toOwn.envelope)).put("bind", "alias").put("buyer", a).put("alias", "dev-buyeraaaaaaaaaaaa").toString());
        assertEquals(409, s.last().getInt("status")); // the node's own key under a buyer: refused
    }

    /** Without per-buyer keys the hello lists seal-alias only and a jobKeyFor is ignored (today's behaviour). */
    @Test public void withoutPerBuyerKeysNothingChanges() throws Exception {
        HubLinkTest.FakeSocket s = sealedNode();
        assertEquals(3, s.ofType("hello").get(0).getJSONArray("features").length()); // seal-alias, sealed-others, revocations
        int frames = s.sent.size();
        s.hub(new JSONObject().put("type", "jobKeyFor").put("buyer", "aaaaaaaaaaaaaaaaaaaaaaaaaa").put("nonce", "bm9uY2U=").toString());
        assertEquals(frames, s.sent.size());
    }

    HubLinkTest.FakeSocket perBuyerNode() throws Exception {
        sealing = new NodeSealing(Sealing.ed25519Signer(new byte[32]), clock::get);
        sealing.setBuyerKeys(new dev.kinherd.app.sealing.BuyerKeys(dev.kinherd.app.sealing.BuyerKeys.software(new byte[32]), clock::get, 0));
        NodeSealing keep = sealing;
        link = new HubLink(HubEndpoint.of("wss://hub.example.com", TOKEN, null), connector, new HubLink.Backend() {
            @Override public HubLink.Answer run(String hubName, String model, String ct, byte[] body) { return backend.run(hubName, model, ct, body); }
            @Override public org.json.JSONArray models() { return backend.models(); }
            @Override public int queue() { return 0; }
            @Override public java.util.List<dev.kinherd.app.sched.RunStats> stats() { return java.util.List.of(); }
            @Override public NodeSealing sealing() { return keep; }
        }, timer, Runnable::run, 4, new Backoff(1_000, 60_000, () -> 0.0), now::get, "pixel-7-pro", "0.3", new JSONObject());
        link.keyWork = Runnable::run; // answers computed inline, so the test sees them at once
        link.start();
        HubLinkTest.FakeSocket s = sockets.get(sockets.size() - 1);
        s.open();
        s.hub("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"node\":\"alice.tv\",\"sealAlias\":\"dev-abcdefghijklmnop\"}");
        return s;
    }

    /** jobKeyFor answers run on the link's bounded key executor, not on the socket thread. */
    @Test public void jobKeyForRunsOffTheSocketThread() throws Exception {
        HubLinkTest.FakeSocket s = perBuyerNode();
        java.util.List<Runnable> queued = new java.util.ArrayList<>();
        link.keyWork = queued::add;
        int frames = s.sent.size();
        s.hub(new JSONObject().put("type", "jobKeyFor").put("buyer", "aaaaaaaaaaaaaaaaaaaaaaaaaa").put("nonce", "bm9uY2U=").toString());
        assertEquals(frames, s.sent.size()); // nothing computed on the socket thread
        assertEquals(1, queued.size());
        queued.get(0).run();
        assertEquals("buyerJobKey", s.last().getString("type"));
        java.util.concurrent.Executor real = HubLink.keyExecutor(); // the default drops beyond its queue instead of blocking
        for (int i = 0; i < 200; i++) real.execute(() -> { try { Thread.sleep(1); } catch (InterruptedException ignored) { } });
    }
}
