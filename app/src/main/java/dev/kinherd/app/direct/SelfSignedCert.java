// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import java.io.ByteArrayOutputStream;
import java.net.InetAddress;
import java.net.UnknownHostException;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.spec.ECGenParameterSpec;
import java.text.SimpleDateFormat;
import java.util.Date;
import java.util.List;
import java.util.Locale;
import java.util.TimeZone;

/**
 * A minimal X.509 v3 certificate writer for the node's direct listener: EC P-256 key, ecdsa-with-SHA256, subject =
 * issuer = {@code CN=<node name>}, subjectAltName = the node's LAN IPv4 address(es), extended key usage serverAuth.
 * Hand-written DER (the app only carries BouncyCastle's Ed25519 classes, and Android has no public certificate
 * builder); signing uses the platform's JCA {@code SHA256withECDSA}. Clients pin the certificate's SHA-256, so its
 * fields matter only for tools that display them.
 */
public final class SelfSignedCert {
    private SelfSignedCert() {}

    private static final byte[] OID_EC_SHA256 = {0x2a, (byte) 0x86, 0x48, (byte) 0xce, 0x3d, 0x04, 0x03, 0x02}; // 1.2.840.10045.4.3.2
    private static final byte[] OID_CN = {0x55, 0x04, 0x03};                                                  // 2.5.4.3
    private static final byte[] OID_SAN = {0x55, 0x1d, 0x11};                                                 // 2.5.29.17
    private static final byte[] OID_EKU = {0x55, 0x1d, 0x25};                                                 // 2.5.29.37
    private static final byte[] OID_SERVER_AUTH = {0x2b, 0x06, 0x01, 0x05, 0x05, 0x07, 0x03, 0x01};           // 1.3.6.1.5.5.7.3.1

    /** A new EC P-256 key pair. */
    public static KeyPair newKey() throws GeneralSecurityException {
        KeyPairGenerator g = KeyPairGenerator.getInstance("EC");
        g.initialize(new ECGenParameterSpec("secp256r1"), new SecureRandom());
        return g.generateKeyPair();
    }

    /** DER of a self-signed certificate for {@code key}, valid from {@code notBefore} to {@code notAfter}. */
    public static byte[] create(KeyPair key, String cn, List<String> ipv4, Date notBefore, Date notAfter) throws GeneralSecurityException {
        byte[] serial = new byte[16];
        new SecureRandom().nextBytes(serial);
        serial[0] &= 0x7f;
        serial[0] |= 0x01; // positive, no leading zero byte
        byte[] alg = seq(oid(OID_EC_SHA256));
        byte[] name = name(cn);
        ByteArrayOutputStream sans = new ByteArrayOutputStream();
        for (String ip : ipv4) {
            try {
                if (!ip.matches("[0-9.]+")) throw new UnknownHostException(ip); // literal IPv4 only: never a DNS lookup
                byte[] san = tlv(0x87, InetAddress.getByName(ip).getAddress());  // [7] iPAddress
                sans.write(san, 0, san.length);
            } catch (UnknownHostException e) { throw new GeneralSecurityException("bad address " + ip); }
        }
        byte[] exts = seq(
                seq(oid(OID_SAN), tlv(0x04, seq(sans.toByteArray()))),
                seq(oid(OID_EKU), tlv(0x04, seq(oid(OID_SERVER_AUTH)))));
        byte[] tbs = seq(
                tlv(0xa0, tlv(0x02, new byte[]{2})),                  // version v3
                tlv(0x02, serial),
                alg,
                name,                                                  // issuer
                seq(time(notBefore), time(notAfter)),
                name,                                                  // subject
                key.getPublic().getEncoded(),                          // SubjectPublicKeyInfo
                tlv(0xa3, exts));
        Signature s = Signature.getInstance("SHA256withECDSA");
        s.initSign(key.getPrivate());
        s.update(tbs);
        byte[] sig = s.sign();
        byte[] bits = new byte[sig.length + 1];
        System.arraycopy(sig, 0, bits, 1, sig.length);
        return seq(tbs, alg, tlv(0x03, bits));
    }

    /** DER of the Name {@code CN=<cn>} (UTF8String), as used for subject and issuer. */
    static byte[] name(String cn) { return seq(set(seq(oid(OID_CN), tlv(0x0c, cn.getBytes(StandardCharsets.UTF_8))))); }

    private static byte[] time(Date d) {
        boolean utc = d.getTime() < 2524608000000L; // 2050-01-01: UTCTime before, GeneralizedTime from then on (RFC 5280)
        SimpleDateFormat f = new SimpleDateFormat(utc ? "yyMMddHHmmss'Z'" : "yyyyMMddHHmmss'Z'", Locale.ROOT);
        f.setTimeZone(TimeZone.getTimeZone("UTC"));
        return tlv(utc ? 0x17 : 0x18, f.format(d).getBytes(StandardCharsets.US_ASCII));
    }

    private static byte[] oid(byte[] body) { return tlv(0x06, body); }

    private static byte[] seq(byte[]... parts) { return tlv(0x30, cat(parts)); }

    private static byte[] set(byte[]... parts) { return tlv(0x31, cat(parts)); }

    private static byte[] cat(byte[]... parts) {
        ByteArrayOutputStream o = new ByteArrayOutputStream();
        for (byte[] p : parts) o.write(p, 0, p.length);
        return o.toByteArray();
    }

    static byte[] tlv(int tag, byte[] body) {
        ByteArrayOutputStream o = new ByteArrayOutputStream(body.length + 6);
        o.write(tag);
        int n = body.length;
        if (n < 0x80) o.write(n);
        else if (n < 0x100) { o.write(0x81); o.write(n); }
        else if (n < 0x10000) { o.write(0x82); o.write(n >> 8); o.write(n); }
        else { o.write(0x83); o.write(n >> 16); o.write(n >> 8); o.write(n); }
        o.write(body, 0, n);
        return o.toByteArray();
    }
}
