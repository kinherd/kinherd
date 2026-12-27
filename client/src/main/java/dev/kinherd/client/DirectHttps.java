// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.IOException;
import java.io.OutputStream;
import java.net.URI;
import java.net.URL;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.security.cert.Certificate;
import java.security.cert.CertificateException;
import java.security.cert.X509Certificate;
import java.util.Locale;

import javax.net.ssl.HostnameVerifier;
import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLSession;
import javax.net.ssl.SSLSocketFactory;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

/**
 * One direct run on a model node: {@code POST <url>/v1/models/<id>/run} with {@code Authorization: Ticket <ticket>},
 * over TLS that trusts exactly the certificate whose SHA-256 the hub reported ({@code certSha256}). No CA and no
 * host-name check: the node's certificate is self-signed for its LAN IP, and the pin, which came over the
 * authenticated hub connection, is the node's identity. A different certificate fails the handshake.
 *
 * <p><b>Connection reuse:</b> one {@link SSLSocketFactory} (one {@link SSLContext}, so TLS sessions resume) and one
 * {@link HostnameVerifier} per pin, kept for the process; {@link HttpsURLConnection} pools keep-alive connections per
 * address and factory, so repeated runs on a node skip the TCP and TLS handshakes. A successful answer is read to
 * the end and its stream closed (never {@code disconnect()}, which would close the pooled socket).
 */
final class DirectHttps implements DirectClient.NodeCaller {
    /** Sockets opened by the pinned factories (tests: proves pooling). */
    static final java.util.concurrent.atomic.AtomicInteger socketsOpened = new java.util.concurrent.atomic.AtomicInteger();

    private static final class Pinned {
        final SSLSocketFactory factory;
        final HostnameVerifier verifier;
        Pinned(SSLSocketFactory f, HostnameVerifier v) { factory = f; verifier = v; }
    }

    private static final java.util.Map<String, Pinned> PINNED = java.util.Collections.synchronizedMap(
            new java.util.LinkedHashMap<String, Pinned>(16, 0.75f, true) {
                @Override protected boolean removeEldestEntry(java.util.Map.Entry<String, Pinned> e) { return size() > 32; }
            });

    private static Pinned pinned(String pin) throws GeneralSecurityException {
        synchronized (PINNED) {
            Pinned p = PINNED.get(pin);
            if (p == null) PINNED.put(pin, p = new Pinned(new Counting(socketFactory(pin)), hostnameVerifier(pin)));
            return p;
        }
    }

    @Override public Result run(String url, String certSha256, String ticket, String receipt, String modelId, byte[] jpeg, int connectMs,
                                int readMs) throws IOException {
        String pin = normalizePin(certSha256);
        if (pin == null) throw new GatewayException("bad_route", 0, "certSha256 is not 64 hex digits");
        String base = baseUrl(url);
        HttpsURLConnection c = (HttpsURLConnection) new URL(base + "/v1/models/" + modelId + "/run").openConnection();
        try {
            Pinned p = pinned(pin);
            c.setSSLSocketFactory(p.factory);
            c.setHostnameVerifier(p.verifier);
        } catch (GeneralSecurityException e) {
            throw new IOException("TLS setup failed: " + e.getMessage(), e);
        }
        c.setConnectTimeout(connectMs);
        c.setReadTimeout(readMs);
        c.setUseCaches(false);
        c.setInstanceFollowRedirects(false);
        c.setRequestProperty("Authorization", "Ticket " + ticket);
        if (receipt != null) c.setRequestProperty(UseReceipts.HEADER, receipt);
        c.setRequestProperty("Accept", "application/json");
        boolean ok = false, sent = false;
        try {
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "image/jpeg");
            c.setFixedLengthStreamingMode(jpeg.length);
            try (OutputStream out = c.getOutputStream()) { out.write(jpeg); }
            sent = true;
            int status = c.getResponseCode();
            String body = HttpsTransport.read(c, status);  // reads to the end and closes: the connection goes back to the pool
            ok = status == 200;
            return Json.result(body, status, Path.DIRECT, base);
        } catch (IOException e) {
            throw sent ? OutcomeUnknownException.afterSend(base, e) : e;   // the node may have run (and billed) it
        } finally {
            if (!ok) c.disconnect();                         // errors close the connection anyway; drop it
        }
    }

    /** {@code https://<host>:<port>} without path, query or credentials; anything else is refused. */
    static String baseUrl(String url) throws GatewayException {
        URI u;
        try { u = new URI(url == null ? "" : url.trim()); } catch (Exception e) { throw new GatewayException("bad_route", 0, "bad node URL"); }
        if (!"https".equalsIgnoreCase(u.getScheme()) || u.getHost() == null || u.getRawUserInfo() != null || u.getRawQuery() != null
                || u.getRawFragment() != null || (u.getRawPath() != null && !u.getRawPath().isEmpty() && !"/".equals(u.getRawPath())))
            throw new GatewayException("bad_route", 0, "node URL must be https://<host>:<port>");
        return "https://" + u.getRawAuthority();
    }

    /** Lower-case 64 hex digits (colons and case tolerated), or null. */
    static String normalizePin(String pin) {
        if (pin == null) return null;
        String p = pin.replace(":", "").trim().toLowerCase(Locale.ROOT);
        return p.matches("[0-9a-f]{64}") ? p : null;
    }

    static String sha256(byte[] der) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(der);
            StringBuilder b = new StringBuilder(64);
            for (byte x : d) b.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
            return b.toString();
        } catch (GeneralSecurityException e) { throw new IllegalStateException(e); }
    }

    /** Trusts only a leaf whose DER hashes to {@code pin}. */
    static X509TrustManager trustManager(String pin) {
        return new X509TrustManager() {
            @Override public void checkClientTrusted(X509Certificate[] chain, String authType) throws CertificateException {
                throw new CertificateException("client certificates are not accepted");
            }
            @Override public void checkServerTrusted(X509Certificate[] chain, String authType) throws CertificateException {
                if (chain == null || chain.length == 0) throw new CertificateException("node sent no certificate");
                if (!sha256(chain[0].getEncoded()).equals(pin)) throw new CertificateException("node certificate does not match the pin from the hub");
            }
            @Override public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[0]; }
        };
    }

    static SSLSocketFactory socketFactory(String pin) throws GeneralSecurityException {
        SSLContext ctx = SSLContext.getInstance("TLS");
        ctx.init(null, new TrustManager[]{trustManager(pin)}, null);
        return ctx.getSocketFactory();
    }

    /** Ignores the host name, but only for a session whose leaf matches the pin (checked again, independently of the trust manager). */
    static HostnameVerifier hostnameVerifier(String pin) {
        return (String host, SSLSession s) -> {
            try {
                Certificate[] peer = s.getPeerCertificates();
                return peer.length > 0 && sha256(peer[0].getEncoded()).equals(pin);
            } catch (Exception e) {
                return false;
            }
        };
    }

    /** Counts the sockets a pinned factory creates (each one is a full TCP + TLS handshake). */
    private static final class Counting extends SSLSocketFactory {
        private final SSLSocketFactory d;
        Counting(SSLSocketFactory d) { this.d = d; }
        private static java.net.Socket n(java.net.Socket s) { socketsOpened.incrementAndGet(); return s; }
        @Override public String[] getDefaultCipherSuites() { return d.getDefaultCipherSuites(); }
        @Override public String[] getSupportedCipherSuites() { return d.getSupportedCipherSuites(); }
        @Override public java.net.Socket createSocket() throws IOException { return n(d.createSocket()); }
        @Override public java.net.Socket createSocket(java.net.Socket s, String h, int p, boolean a) throws IOException { return n(d.createSocket(s, h, p, a)); }
        @Override public java.net.Socket createSocket(String h, int p) throws IOException { return n(d.createSocket(h, p)); }
        @Override public java.net.Socket createSocket(String h, int p, java.net.InetAddress la, int lp) throws IOException { return n(d.createSocket(h, p, la, lp)); }
        @Override public java.net.Socket createSocket(java.net.InetAddress h, int p) throws IOException { return n(d.createSocket(h, p)); }
        @Override public java.net.Socket createSocket(java.net.InetAddress h, int p, java.net.InetAddress la, int lp) throws IOException { return n(d.createSocket(h, p, la, lp)); }
    }
}
