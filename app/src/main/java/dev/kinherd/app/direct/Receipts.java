// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import dev.kinherd.app.trust.Ed25519;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Base64;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Buyer-signed use receipts of priced direct tickets (docs/DIRECT.md §5, <i>Receipts</i>):
 * {@code X-Use-Receipt: <seq> "." base64url-nopad(Ed25519-sign(receipt key, UTF-8(jti "." seq "." sha256hex(body))))},
 * verified with the ticket's {@code rpk} over the body the node actually received.
 */
public final class Receipts {
    private Receipts() {}

    private static final Pattern HEADER = Pattern.compile("([1-9][0-9]{0,8})\\.([A-Za-z0-9_-]{86})");

    /** A parsed {@code X-Use-Receipt}. */
    public static final class Receipt {
        public final int seq;
        final byte[] sig;
        Receipt(int seq, byte[] sig) { this.seq = seq; this.sig = sig; }
    }

    /** Parses the header; throws {@link TicketVerifier.Rejected#receipt} when missing or malformed. */
    public static Receipt parse(String header) throws TicketVerifier.Rejected {
        if (header == null || header.isEmpty()) throw TicketVerifier.Rejected.receipt("X-Use-Receipt required for this ticket");
        Matcher m = HEADER.matcher(header.trim());
        if (!m.matches()) throw TicketVerifier.Rejected.receipt("malformed X-Use-Receipt");
        byte[] sig;
        try { sig = Base64.getUrlDecoder().decode(m.group(2)); } catch (IllegalArgumentException e) { throw TicketVerifier.Rejected.receipt("malformed X-Use-Receipt"); }
        if (sig.length != Ed25519.SIGNATURE_SIZE) throw TicketVerifier.Rejected.receipt("malformed X-Use-Receipt");
        return new Receipt(Integer.parseInt(m.group(1)), sig);
    }

    /** Throws unless {@code r} is {@code rpk}'s signature of {@code jti.seq.bodySha256Hex}. */
    public static void verify(byte[] rpk, String jti, Receipt r, String bodySha256Hex) throws TicketVerifier.Rejected {
        byte[] msg = (jti + "." + r.seq + "." + bodySha256Hex).getBytes(StandardCharsets.UTF_8);
        if (!Ed25519.verify(rpk, msg, r.sig)) throw TicketVerifier.Rejected.receipt("receipt signature does not match this ticket, use and body");
    }

    /** Lower-case hex SHA-256. */
    public static String sha256Hex(byte[] b) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(b == null ? new byte[0] : b);
            StringBuilder sb = new StringBuilder(64);
            for (byte x : d) sb.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
            return sb.toString();
        } catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
    }
}
