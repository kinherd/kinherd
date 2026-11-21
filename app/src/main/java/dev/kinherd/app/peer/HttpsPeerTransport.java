// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.cert.CertificateException;
import java.security.cert.X509Certificate;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;

import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLSocketFactory;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

/**
 * HTTPS to a peer that trusts exactly one certificate: the leaf whose DER SHA-256 equals {@link Peer#certSha256}. No
 * CAs, no system trust store. The pin identifies the peer, so the host name is not checked separately (peers are
 * addressed by IP and their self-signed certificates may not carry a SAN for every address).
 *
 * <p>Egress: connections are opened through {@link #bindTo}, which the service points at the Wi-Fi / Ethernet
 * {@code Network} the gateway serves on ({@code Network::openConnection}), so node traffic never leaves through
 * another interface (mobile data, a VPN) even when that is the device's default network.
 */
public final class HttpsPeerTransport implements PeerTransport {
    private static final int MAX_ANSWER = 8 * 1024 * 1024;
    private final Map<String, SSLSocketFactory> factories = new ConcurrentHashMap<>();

    /** Opens a connection for a URL; the Android glue supplies {@code Network::openConnection}. */
    public interface Opener {
        java.net.URLConnection open(URL url) throws IOException;
    }

    private static final Opener DEFAULT = URL::openConnection;
    private volatile Opener opener = DEFAULT;

    /** Sends all following requests through {@code o}; null = the process default network. */
    public void bindTo(Opener o) { opener = o == null ? DEFAULT : o; }

    /** True while bound to a specific network. */
    public boolean bound() { return opener != DEFAULT; }

    /** Trust manager accepting only a leaf certificate with this SHA-256. */
    public static X509TrustManager pinned(String sha256) {
        return new X509TrustManager() {
            @Override public void checkClientTrusted(X509Certificate[] c, String a) throws CertificateException {
                throw new CertificateException("no client certificates");
            }
            @Override public void checkServerTrusted(X509Certificate[] chain, String a) throws CertificateException {
                if (chain == null || chain.length == 0) throw new CertificateException("peer sent no certificate");
                if (!Fingerprint.sha256Hex(chain[0].getEncoded()).equals(sha256))
                    throw new CertificateException("peer certificate does not match the pinned certSha256");
            }
            @Override public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[0]; }
        };
    }

    private SSLSocketFactory factory(Peer p) throws IOException {
        SSLSocketFactory f = factories.get(p.certSha256);
        if (f != null) return f;
        try {
            SSLContext ctx = SSLContext.getInstance("TLS");
            ctx.init(null, new TrustManager[]{pinned(p.certSha256)}, null);
            f = ctx.getSocketFactory();
        } catch (GeneralSecurityException e) {
            throw new IOException("TLS setup failed: " + e.getMessage(), e);
        }
        factories.put(p.certSha256, f);
        return f;
    }

    @Override public Response send(Peer p, String method, String path, Map<String, String> headers, byte[] body, int timeoutMs) throws IOException {
        java.net.URLConnection uc = opener.open(new URL(p.url + path));
        if (!(uc instanceof HttpsURLConnection)) throw new IOException("not an HTTPS connection: " + p.url);
        HttpsURLConnection c = (HttpsURLConnection) uc;
        try {
            c.setSSLSocketFactory(factory(p));
            c.setHostnameVerifier((h, s) -> true); // identity is the certificate pin, checked in the handshake
            c.setConnectTimeout(Math.min(timeoutMs, 3_000));
            c.setReadTimeout(timeoutMs);
            c.setUseCaches(false);
            c.setInstanceFollowRedirects(false);
            c.setRequestMethod(method);
            c.setRequestProperty("Authorization", "Bearer " + p.token);
            if (headers != null) for (Map.Entry<String, String> h : headers.entrySet()) c.setRequestProperty(h.getKey(), h.getValue());
            if (body != null) {
                c.setDoOutput(true);
                c.setFixedLengthStreamingMode(body.length);
                try (OutputStream out = c.getOutputStream()) { out.write(body); }
            }
            int status = c.getResponseCode();
            InputStream in = status >= 400 ? c.getErrorStream() : c.getInputStream();
            String text = null;
            if (in != null) {
                try (InputStream i = in) {
                    ByteArrayOutputStream out = new ByteArrayOutputStream();
                    byte[] buf = new byte[16 * 1024];
                    int n;
                    while ((n = i.read(buf)) > 0) {
                        out.write(buf, 0, n);
                        if (out.size() > MAX_ANSWER) throw new IOException("peer answer larger than 8 MB");
                    }
                    text = new String(out.toByteArray(), StandardCharsets.UTF_8);
                }
            }
            return new Response(status, text, c.getHeaderField("Retry-After"));
        } finally {
            c.disconnect();
        }
    }
}
