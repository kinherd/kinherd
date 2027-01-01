// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import java.io.IOException;
import java.io.InputStream;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.regex.Pattern;

/**
 * The SHA-256 pin of a GGUF model, checked before llama.cpp sees the file (as the Linux node pins its models,
 * docs/LLM.md "Pinning"). {@link LlamaEngine} hashes the file through the same open descriptor it then loads from, so
 * a path swapped after the check is never loaded.
 */
public final class GgufPin {
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");
    private GgufPin() {}

    /** Throws unless {@code sha256} is a lowercase hex SHA-256. */
    public static void checkFormat(String sha256) throws LlamaException {
        if (sha256 == null || !HEX64.matcher(sha256).matches())
            throw new LlamaException(500, "unavailable", "model pin: sha256 must be 64 lowercase hex characters");
    }

    /** Hashes {@code in} to the end and throws unless it is {@code sha256}. Does not close {@code in}. */
    public static void verify(InputStream in, String sha256) throws LlamaException {
        checkFormat(sha256);
        String got;
        try { got = sha256Hex(in); }
        catch (IOException e) { throw new LlamaException(500, "unavailable", "cannot read the model file: " + e.getMessage()); }
        if (!got.equals(sha256))
            throw new LlamaException(500, "unavailable", "model sha256 mismatch: pinned " + sha256.substring(0, 12) + "…, file " + got.substring(0, 12) + "…");
    }

    static String sha256Hex(InputStream in) throws IOException {
        MessageDigest md;
        try { md = MessageDigest.getInstance("SHA-256"); } catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
        byte[] buf = new byte[1 << 20];
        for (int n; (n = in.read(buf)) > 0; ) {
            if (Thread.currentThread().isInterrupted()) throw new java.io.InterruptedIOException("stopped"); // a model is gigabytes
            md.update(buf, 0, n);
        }
        StringBuilder sb = new StringBuilder(64);
        for (byte x : md.digest()) sb.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
        return sb.toString();
    }
}
