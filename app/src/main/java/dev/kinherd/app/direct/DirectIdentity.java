// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import dev.kinherd.app.peer.Fingerprint;

import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.net.InetAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.security.GeneralSecurityException;
import java.security.KeyPair;
import java.security.KeyStore;
import java.security.SecureRandom;
import java.security.cert.Certificate;
import java.security.cert.CertificateFactory;
import java.security.cert.X509Certificate;
import java.util.Collection;
import java.util.Date;
import java.util.HashSet;
import java.util.List;
import java.util.Set;

/**
 * The direct listener's own TLS identity, separate from {@code gateway.p12}: an EC P-256 key and a self-signed
 * certificate ({@link SelfSignedCert}) in {@code direct.p12} in app-internal storage, with a random password in
 * {@code direct.p12.pw} next to it (both readable only by the app). Created on first start and re-created whenever the
 * node's name or LAN address set no longer matches the certificate (CN and subjectAltName). The hub learns the
 * certificate's SHA-256 from the node's hello / heartbeat and hands it to clients as the pin.
 */
public final class DirectIdentity {
    public static final String ALIAS = "direct";
    static final long VALIDITY_MS = 10L * 365 * 24 * 3600_000L;

    public final KeyStore keyStore;
    public final char[] password;
    public final X509Certificate cert;
    /** Lower-case hex SHA-256 of the certificate's DER. */
    public final String certSha256;
    /** True when this call generated a new key and certificate. */
    public final boolean created;

    private DirectIdentity(KeyStore ks, char[] pw, X509Certificate cert, boolean created) throws GeneralSecurityException {
        this.keyStore = ks; this.password = pw; this.cert = cert; this.created = created;
        this.certSha256 = Fingerprint.sha256Hex(cert.getEncoded());
    }

    /** Loads {@code dir/direct.p12}, or makes a new one when it is missing, unreadable, or for another name / address set. */
    public static synchronized DirectIdentity load(File dir, String cn, List<String> ipv4) throws IOException, GeneralSecurityException {
        File p12 = new File(dir, "direct.p12"), pwf = new File(dir, "direct.p12.pw");
        if (p12.isFile() && pwf.isFile()) {
            try {
                char[] pw = new String(Files.readAllBytes(pwf.toPath()), StandardCharsets.US_ASCII).trim().toCharArray();
                KeyStore ks = KeyStore.getInstance("PKCS12");
                try (FileInputStream in = new FileInputStream(p12)) { ks.load(in, pw); }
                Certificate c = ks.getCertificate(ALIAS);
                if (c instanceof X509Certificate && ks.isKeyEntry(ALIAS) && matches((X509Certificate) c, cn, ipv4)) {
                    ((X509Certificate) c).checkValidity(new Date(System.currentTimeMillis() + 24 * 3600_000L));
                    return new DirectIdentity(ks, pw, (X509Certificate) c, false);
                }
            } catch (IOException | GeneralSecurityException | RuntimeException ignored) {
                // fall through: a damaged, expiring or outdated identity is replaced
            }
        }
        if (!dir.isDirectory() && !dir.mkdirs()) throw new IOException("cannot create " + dir);
        KeyPair kp = SelfSignedCert.newKey();
        long now = System.currentTimeMillis();
        byte[] der = SelfSignedCert.create(kp, cn, ipv4, new Date(now - 24 * 3600_000L), new Date(now + VALIDITY_MS));
        X509Certificate cert = (X509Certificate) CertificateFactory.getInstance("X.509").generateCertificate(new ByteArrayInputStream(der));
        byte[] rnd = new byte[24];
        new SecureRandom().nextBytes(rnd);
        StringBuilder sb = new StringBuilder();
        for (byte b : rnd) sb.append(String.format("%02x", b & 0xff));
        char[] pw = sb.toString().toCharArray();
        KeyStore ks = KeyStore.getInstance("PKCS12");
        ks.load(null, null);
        ks.setKeyEntry(ALIAS, kp.getPrivate(), pw, new Certificate[]{cert});
        File tmp = new File(dir, "direct.p12.tmp"), pwTmp = new File(dir, "direct.p12.pw.tmp");
        try (FileOutputStream out = new FileOutputStream(tmp)) { ks.store(out, pw); }
        try (FileOutputStream out = new FileOutputStream(pwTmp)) { out.write(sb.toString().getBytes(StandardCharsets.US_ASCII)); }
        if (!pwTmp.renameTo(pwf) || !tmp.renameTo(p12)) throw new IOException("cannot write " + p12);
        return new DirectIdentity(ks, pw, cert, true);
    }

    /** CN is {@code cn} and the iPAddress SANs are exactly {@code ipv4}. */
    static boolean matches(X509Certificate c, String cn, List<String> ipv4) {
        if (!java.util.Arrays.equals(c.getSubjectX500Principal().getEncoded(), SelfSignedCert.name(cn))) return false;
        Set<String> want = new HashSet<>(), have = new HashSet<>();
        try {
            for (String ip : ipv4) want.add(InetAddress.getByName(ip).getHostAddress());
            Collection<List<?>> sans = c.getSubjectAlternativeNames();
            if (sans != null) for (List<?> s : sans)
                if (s.size() >= 2 && Integer.valueOf(7).equals(s.get(0)) && s.get(1) instanceof String)
                    have.add(InetAddress.getByName((String) s.get(1)).getHostAddress());
        } catch (Exception e) { return false; }
        return want.equals(have);
    }
}
