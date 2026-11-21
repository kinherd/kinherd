// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.io.ByteArrayInputStream;
import java.net.InetAddress;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.cert.Certificate;
import java.security.cert.CertificateException;
import java.security.cert.CertificateFactory;
import java.security.cert.X509Certificate;
import java.util.Arrays;
import java.util.Collection;
import java.util.List;
import java.util.Locale;

import javax.net.ssl.HostnameVerifier;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLSession;
import javax.net.ssl.SSLSocketFactory;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

/**
 * Trusts exactly one self-signed gateway certificate: the server's leaf must be byte-identical to the pinned one
 * (no CA, no system trust store), and the host must match one of its subject alternative names (an IP address
 * compared numerically, or an exact DNS name; no wildcards, no DNS lookups).
 */
final class PinnedCert {
    final X509Certificate cert;
    private final byte[] der;

    PinnedCert(String pem) throws CertificateException {
        if (pem == null || !pem.contains("BEGIN CERTIFICATE")) throw new CertificateException("certPem must be a PEM certificate");
        cert = (X509Certificate) CertificateFactory.getInstance("X.509")
                .generateCertificate(new ByteArrayInputStream(pem.trim().getBytes(StandardCharsets.US_ASCII)));
        der = cert.getEncoded();
    }

    /** Throws unless {@code chain[0]} is the pinned certificate. */
    void check(X509Certificate[] chain) throws CertificateException {
        if (chain == null || chain.length == 0) throw new CertificateException("server sent no certificate");
        if (!Arrays.equals(chain[0].getEncoded(), der)) throw new CertificateException("server certificate is not the pinned gateway certificate");
    }

    /** True when {@code host} is listed in the pinned certificate's subject alternative names. */
    boolean matchesHost(String host) {
        if (host == null || host.isEmpty()) return false;
        String h = host.startsWith("[") && host.endsWith("]") ? host.substring(1, host.length() - 1) : host;
        boolean ip = h.indexOf(':') >= 0 || h.matches("[0-9.]+");
        Collection<List<?>> sans;
        try { sans = cert.getSubjectAlternativeNames(); } catch (CertificateException e) { return false; }
        if (sans == null) return false;
        byte[] want = null;
        if (ip) {
            try { want = InetAddress.getByName(h).getAddress(); } catch (Exception e) { return false; } // literal: no lookup
        }
        for (List<?> san : sans) {
            if (san.size() < 2 || !(san.get(0) instanceof Integer) || !(san.get(1) instanceof String)) continue;
            int type = (Integer) san.get(0);
            String v = (String) san.get(1);
            if (ip && type == 7) {
                try { if (Arrays.equals(want, InetAddress.getByName(v).getAddress())) return true; } catch (Exception ignored) {}
            } else if (!ip && type == 2 && v.toLowerCase(Locale.ROOT).equals(h.toLowerCase(Locale.ROOT))) {
                return true;
            }
        }
        return false;
    }

    X509TrustManager trustManager() {
        return new X509TrustManager() {
            @Override public void checkClientTrusted(X509Certificate[] chain, String authType) throws CertificateException {
                throw new CertificateException("client certificates are not accepted");
            }
            @Override public void checkServerTrusted(X509Certificate[] chain, String authType) throws CertificateException { check(chain); }
            @Override public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[]{cert}; }
        };
    }

    SSLSocketFactory socketFactory() throws GeneralSecurityException {
        SSLContext ctx = SSLContext.getInstance("TLS");
        ctx.init(null, new TrustManager[]{trustManager()}, null);
        return ctx.getSocketFactory();
    }

    /** Host must be in the SAN and the session must be using the pinned certificate. */
    HostnameVerifier hostnameVerifier() {
        return (String host, SSLSession session) -> {
            try {
                Certificate[] peer = session.getPeerCertificates();
                return peer.length > 0 && Arrays.equals(peer[0].getEncoded(), der) && matchesHost(host);
            } catch (Exception e) {
                return false;
            }
        };
    }
}
