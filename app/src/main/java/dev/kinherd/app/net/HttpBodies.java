// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.net;

import java.io.IOException;
import java.nio.charset.StandardCharsets;

import okhttp3.ResponseBody;
import okio.BufferedSource;

/**
 * Bounded reads of OkHttp response bodies from the hub / peers. {@link ResponseBody#string()} reads everything,
 * and {@code contentLength()} is -1 for chunked answers, so a length check alone does not cap memory: this reads
 * at most {@code max + 1} bytes and refuses anything larger, whatever the headers say.
 */
public final class HttpBodies {
    private HttpBodies() {}

    /** Hub JSON answers (listings, recipes, pairing): generous for real data, small next to a 2 GB TV's heap. */
    public static final long MAX_JSON = 1 << 20;

    /** The body as UTF-8, or an {@link IOException} when it is longer than {@code max} bytes. */
    public static String utf8(ResponseBody body, long max) throws IOException {
        if (body == null) return "";
        if (body.contentLength() > max) throw new IOException("answer larger than " + max + " bytes");
        BufferedSource s = body.source();
        s.request(max + 1); // buffers up to max + 1 bytes (fewer at end of stream)
        if (s.getBuffer().size() > max) throw new IOException("answer larger than " + max + " bytes");
        return s.getBuffer().readString(StandardCharsets.UTF_8);
    }
}
