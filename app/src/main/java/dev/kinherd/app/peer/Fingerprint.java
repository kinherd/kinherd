// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;

/** Lower-case hex SHA-256, the form used for {@code certSha256}: {@code openssl x509 -in gateway.crt -outform DER | shasum -a 256}. */
public final class Fingerprint {
    private Fingerprint() {}

    public static String sha256Hex(byte[] der) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(der);
            StringBuilder sb = new StringBuilder(64);
            for (byte b : d) sb.append(Character.forDigit((b >> 4) & 0xf, 16)).append(Character.forDigit(b & 0xf, 16));
            return sb.toString();
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }
}
