// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.net;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.io.IOException;

import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;
import okio.Buffer;
import okio.BufferedSource;

public class HttpBodiesTest {
    /** A body whose length is unknown (-1) or misreported, like a chunked answer. */
    private static ResponseBody body(String text, long declaredLength) {
        Buffer b = new Buffer().writeUtf8(text);
        return new ResponseBody() {
            @Override public MediaType contentType() { return null; }
            @Override public long contentLength() { return declaredLength; }
            @Override public BufferedSource source() { return b; }
        };
    }

    private static void assertRefused(ResponseBody b, long max) {
        try {
            HttpBodies.utf8(b, max);
            fail("read an oversized body");
        } catch (IOException e) {
            assertTrue(e.getMessage(), e.getMessage().contains("larger than"));
        }
    }

    @Test public void readsUpToTheLimit() throws IOException {
        assertEquals("{\"ok\":true}", HttpBodies.utf8(body("{\"ok\":true}", -1), 64));
        assertEquals("12345", HttpBodies.utf8(body("12345", 5), 5)); // exactly max
        assertEquals("héllo", HttpBodies.utf8(body("héllo", -1), 16));
        assertEquals("", HttpBodies.utf8(null, 10));
    }

    @Test public void unknownLengthOversizedIsRefused() {
        assertRefused(body("x".repeat(1000), -1), 999);
    }

    @Test public void understatedLengthIsRefused() {
        assertRefused(body("x".repeat(1000), 10), 100);
    }

    @Test public void declaredOversizedIsRefusedBeforeReading() {
        assertRefused(body("small", 1L << 40), 100);
    }

    @Test public void chunkedAnswerFromAServerIsCapped() throws Exception {
        try (MockWebServer hub = new MockWebServer()) {
            hub.enqueue(new MockResponse.Builder().code(200).chunkedBody("y".repeat(200_000), 4096).build());
            hub.enqueue(new MockResponse.Builder().code(200).chunkedBody("{\"listings\":[]}", 4).build());
            hub.start();
            OkHttpClient http = new OkHttpClient();
            try (Response r = http.newCall(new Request.Builder().url(hub.url("/v1/listings")).build()).execute()) {
                assertEquals(-1, r.body().contentLength());
                assertRefused(r.body(), 100_000);
            }
            try (Response r = http.newCall(new Request.Builder().url(hub.url("/v1/listings")).build()).execute()) {
                assertEquals("{\"listings\":[]}", HttpBodies.utf8(r.body(), HttpBodies.MAX_JSON));
            }
        }
    }
}
