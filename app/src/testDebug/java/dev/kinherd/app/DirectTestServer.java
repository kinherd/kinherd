// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.graphics.Bitmap;

import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.direct.DirectUsage;
import dev.kinherd.app.direct.TicketVerifier;
import dev.kinherd.app.direct.TicketVerifierTest;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import java.net.ServerSocket;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Map;

import javax.net.ssl.KeyManagerFactory;

import fi.iki.elonen.NanoHTTPD;

/** A node's direct listener as GatewayService runs it (GatewayServer + handleDirect + TLS), on 127.0.0.1 for tests. */
public final class DirectTestServer {
    public final int port;
    private final GatewayServer server;
    private final ModelScheduler sched;
    private int jti;

    private DirectTestServer(int port, GatewayServer server, ModelScheduler sched) { this.port = port; this.server = server; this.sched = sched; }

    public static DirectTestServer start(DirectIdentity id) throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true));
        ModelScheduler sched = new ModelScheduler(pk, new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) { return RunResult.embedding(new float[]{0.6f, 0.8f}); }
            @Override public void unload() {}
            @Override public String backend() { return "fake-gpu"; }
        }), new ModelScheduler.Options(4, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        GatewayApi api = new GatewayApi(new GatewayApi.Settings("pixel-7-pro", "0.3", null, 10 * 1024 * 1024, 1024, 5, 120, Role.NODE),
                TokenStore.empty(), new RateLimiter(System::currentTimeMillis), sched, (bytes, max) -> null, new Metrics(), e -> {},
                System::currentTimeMillis, null, GatewayApi.Peering.NONE);
        TicketVerifier tickets = new TicketVerifier(System::currentTimeMillis, () -> "pixel-7-pro");
        tickets.setKeys(Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        DirectUsage usage = new DirectUsage(null, System::currentTimeMillis);
        int port;
        try (ServerSocket s = new ServerSocket(0)) { port = s.getLocalPort(); }
        GatewayServer server = new GatewayServer("127.0.0.1", port, req -> api.handleDirect(req, tickets, usage));
        KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
        kmf.init(id.keyStore, id.password);
        server.makeSecure(NanoHTTPD.makeSSLSocketFactory(id.keyStore, kmf), new String[]{"TLSv1.3", "TLSv1.2"});
        server.start(NanoHTTPD.SOCKET_READ_TIMEOUT, true);
        return new DirectTestServer(port, server, sched);
    }

    /** A fresh ticket signed with the test-vector key. */
    public String ticket(String node, String model, String ver) { return ticket(node, model, ver, 1); }

    /** A ticket for {@code uses} runs. */
    public synchronized String ticket(String node, String model, String ver, int uses) {
        long iat = System.currentTimeMillis() / 1000;
        return TicketVerifierTest.sign("{\"v\":1,\"kid\":\"" + TicketVerifierTest.KID + "\",\"sub\":\"7\",\"cn\":\"bench\",\"node\":\"" + node
                + "\",\"model\":\"" + model + "\",\"ver\":\"" + ver + "\",\"jti\":\"" + String.format("%032x", ++jti) + "\"" + (uses > 1 ? ",\"uses\":" + uses : "") + ",\"iat\":" + iat
                + ",\"exp\":" + (iat + 60) + "}");
    }

    public void stop() { server.stop(); sched.shutdown(); }
}
