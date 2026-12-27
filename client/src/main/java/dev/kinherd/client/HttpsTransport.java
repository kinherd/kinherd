// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.graphics.Bitmap;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.URI;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.util.List;
import java.util.regex.Pattern;

import javax.net.ssl.HostnameVerifier;
import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLSocketFactory;

/**
 * A hub over HTTPS (the relay path, and the source of direct routes): bearer token, JPEG (quality 95) request bodies, the hub's native API ({@code GET /v1/models},
 * {@code POST /v1/models/{id}/run}) under the URL's path. TLS trust: with a certificate PEM, only that self-signed
 * certificate (a gateway on the LAN); without one, the system trust store and normal host-name verification (a hub
 * with a public certificate, e.g. behind Cloudflare).
 */
final class HttpsTransport implements Transport {
    static final int JPEG_QUALITY = 95;
    /** The hub's path indicator header (docs/SERVER.md, "Local only and the path indicator"). */
    static final String PATH_DETAIL_HEADER = "X-AIGW-Path-Detail";
    private static final Pattern MODEL_ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,63}");
    /** What the hub accepts as {@code X-Request-ID} (server.go requestID: 8 to 64 of A-Z a-z 0-9 . _ -; anything else is replaced). */
    static final Pattern REQUEST_ID = Pattern.compile("[A-Za-z0-9._-]{8,64}");
    private static final int MAX_ANSWER_BYTES = 4 * 1024 * 1024;

    private final String base, token;
    private final SSLSocketFactory sockets;
    private final HostnameVerifier verifier;
    private final int connectMs, readMs;

    HttpsTransport(String url, String token, String certPem, int connectMs, int readMs) {
        URI u;
        try { u = new URI(url == null ? "" : url.trim()); } catch (Exception e) { throw new IllegalArgumentException("bad gateway URL: " + url); }
        if (!"https".equalsIgnoreCase(u.getScheme()) || u.getHost() == null)
            throw new IllegalArgumentException("gateway URL must be https://<host>[:port][/path], got " + url);
        if (u.getRawQuery() != null || u.getRawFragment() != null || u.getRawUserInfo() != null)
            throw new IllegalArgumentException("gateway URL must not have a query, fragment or user info: " + url);
        if (token == null || token.length() < 32) throw new IllegalArgumentException("gateway token must be at least 32 characters");
        String b = u.toString();
        while (b.endsWith("/")) b = b.substring(0, b.length() - 1);
        base = b;
        this.token = token;
        if (certPem == null) { // public certificate: platform defaults (system CAs, host-name verification)
            sockets = null;
            verifier = null;
            this.connectMs = connectMs; this.readMs = readMs;
            return;
        }
        try {
            PinnedCert pin = new PinnedCert(certPem);
            if (!pin.matchesHost(u.getHost()))
                throw new IllegalArgumentException("pinned certificate has no subject alternative name for " + u.getHost());
            sockets = pin.socketFactory();
            verifier = pin.hostnameVerifier();
        } catch (GeneralSecurityException e) {
            throw new IllegalArgumentException("bad gateway certificate: " + e.getMessage(), e);
        }
        this.connectMs = connectMs; this.readMs = readMs;
    }

    @Override public Path path() { return Path.RELAY; }

    @Override public String label() { return base; }

    @Override public String unavailableReason() { return null; }

    @Override public long maxAttemptMs() { return (long) connectMs + relayReadMs(readMs); }

    @Override public List<ModelInfo> models() throws IOException {
        HttpsURLConnection c = open("/v1/models");
        try {
            int status = c.getResponseCode();
            return Json.models(read(c, status), status, Path.RELAY, base);
        } finally {
            c.disconnect();
        }
    }

    /** JPEG (quality {@link #JPEG_QUALITY}) of {@code bitmap}, the body of every network run. */
    static byte[] jpeg(Bitmap bitmap) throws IOException {
        ByteArrayOutputStream jpeg = new ByteArrayOutputStream(256 * 1024);
        if (!bitmap.compress(Bitmap.CompressFormat.JPEG, JPEG_QUALITY, jpeg)) throw new IOException("JPEG encoding failed");
        return jpeg.toByteArray();
    }

    /**
     * {@code POST <hub>/v1/route} (docs/DIRECT.md): where to run {@code body}'s model, with tickets for nearby nodes.
     * Returns the JSON answer; throws {@link GatewayException} for an error answer.
     */
    String route(String body) throws IOException {
        byte[] b = body.getBytes(StandardCharsets.UTF_8);
        HttpsURLConnection c = open("/v1/route");
        try {
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "application/json");
            c.setFixedLengthStreamingMode(b.length);
            try (OutputStream out = c.getOutputStream()) { out.write(b); }
            int status = c.getResponseCode();
            return Json.parse(read(c, status), status).toString();
        } finally {
            c.disconnect();
        }
    }

    private volatile String routing;
    private volatile Double maxPrice;

    /** Marketplace preferences for relayed runs ({@code X-Routing}, {@code X-Max-Price}); null = the key's defaults. */
    void market(String routing, Double maxPrice) { this.routing = routing; this.maxPrice = maxPrice; }

    /** Read timeout of a relayed run: {@link GatewayClient#RELAY_READ_MS} or more, whatever was configured. */
    static int relayReadMs(int readMs) { return Math.max(readMs, GatewayClient.RELAY_READ_MS); }

    @Override public Result run(String modelId, Bitmap bitmap) throws IOException {
        return run(modelId, bitmap, java.util.UUID.randomUUID().toString());
    }

    /**
     * One relayed run with {@code requestId} as {@code X-Request-ID}. A 409 {@code duplicate_request} (that id was
     * already charged or is still running) is never retried under a new id; like a missing answer after the body was
     * sent, it ends as an {@link OutcomeUnknownException}.
     */
    @Override public Result run(String modelId, Bitmap bitmap, String requestId) throws IOException {
        if (modelId == null || !MODEL_ID.matcher(modelId).matches()) throw new IllegalArgumentException("bad model id: " + modelId);
        if (requestId == null || !REQUEST_ID.matcher(requestId).matches()) throw new IllegalArgumentException("bad request id");
        byte[] body = jpeg(bitmap);
        return post(modelId, body, requestId);
    }

    private Result post(String modelId, byte[] body, String requestId) throws IOException {
        HttpsURLConnection c = open("/v1/models/" + modelId + "/run");
        c.setReadTimeout(relayReadMs(readMs));   // longer than the hub's own request limit: its answer is final
        boolean sent = false;
        try {
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "image/jpeg");
            c.setRequestProperty("X-Request-ID", requestId);
            String r = routing;
            Double mp = maxPrice;
            if (r != null) c.setRequestProperty("X-Routing", r);
            if (mp != null) c.setRequestProperty("X-Max-Price", java.math.BigDecimal.valueOf(mp).toPlainString());
            c.setFixedLengthStreamingMode(body.length);
            try (OutputStream out = c.getOutputStream()) { out.write(body); }
            sent = true;
            int status = c.getResponseCode();
            return Json.result(read(c, status), status, Path.RELAY, base).servedOn(c.getHeaderField(PATH_DETAIL_HEADER));
        } catch (IOException e) {
            throw sent ? OutcomeUnknownException.afterSend(base, e) : e;
        } finally {
            c.disconnect();
        }
    }

    private HttpsURLConnection open(String path) throws IOException {
        HttpsURLConnection c = (HttpsURLConnection) new URL(base + path).openConnection();
        if (sockets != null) c.setSSLSocketFactory(sockets);
        if (verifier != null) c.setHostnameVerifier(verifier);
        c.setConnectTimeout(connectMs);
        c.setReadTimeout(readMs);
        c.setUseCaches(false);
        c.setInstanceFollowRedirects(false);
        c.setRequestProperty("Authorization", "Bearer " + token);
        c.setRequestProperty("Accept", "application/json");
        return c;
    }

    static String read(HttpsURLConnection c, int status) throws IOException {
        InputStream in = status >= 400 ? c.getErrorStream() : c.getInputStream();
        if (in == null) return null;
        try (InputStream i = in) {
            ByteArrayOutputStream out = new ByteArrayOutputStream();
            byte[] buf = new byte[16 * 1024];
            int n;
            while ((n = i.read(buf)) > 0) {
                out.write(buf, 0, n);
                if (out.size() > MAX_ANSWER_BYTES) throw new GatewayException("protocol", status, "answer larger than 4 MB");
            }
            return new String(out.toByteArray(), StandardCharsets.UTF_8);
        }
    }

    /** True when this transport trusts a pinned self-signed certificate rather than the system store. */
    boolean pinned() { return sockets != null; }

    @Override public void close() {}
}
