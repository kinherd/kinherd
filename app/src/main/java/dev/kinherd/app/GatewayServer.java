// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import dev.kinherd.app.api.ApiError;
import dev.kinherd.app.api.ApiRequest;
import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.api.GatewayApi;

import java.util.Map;

import fi.iki.elonen.NanoHTTPD;

/**
 * Thin NanoHTTPD (HTTPS) adapter: converts sessions to {@link ApiRequest}, delegates to {@link GatewayApi}, and
 * converts the answer back. Error responses to POSTs close the connection, because the body may not have been read.
 * Answers are never gzipped ({@link #useGzipWhenAccepted}).
 */
final class GatewayServer extends NanoHTTPD {
    private final java.util.function.Function<ApiRequest, ApiResponse> handler;

    GatewayServer(String bindIp, int port, GatewayApi api) { this(bindIp, port, api::handle); }

    /** Any handler, e.g. the direct listener's {@code GatewayApi.handleDirect}. */
    GatewayServer(String bindIp, int port, java.util.function.Function<ApiRequest, ApiResponse> handler) {
        super(bindIp, port);
        this.handler = handler;
    }

    /** Unread request body the server still reads (and discards) after an early error, so the client gets the answer. */
    static final long MAX_DRAIN_BYTES = 64L * 1024 * 1024;

    /**
     * Never gzip. NanoHTTPD 2.3.1 compresses {@code text/*} and {@code * /json} answers when the client accepts gzip
     * (Android's HttpURLConnection always does) with a {@code GZIPOutputStream} it only {@code finish()}es, never
     * closes, so every answer leaked a native {@code Deflater} (CloseGuard: "A resource failed to call end."), and
     * the answer went out chunked instead of with a Content-Length. Our answers are small JSON.
     */
    @Override protected boolean useGzipWhenAccepted(Response r) { return false; }

    /** Headers and body are separate writes: the second does not wait for the client's acknowledgement of the first. */
    @Override protected ClientHandler createClientHandler(java.net.Socket s, java.io.InputStream in) {
        try { s.setTcpNoDelay(true); } catch (java.net.SocketException ignored) {} // slower, not broken
        return super.createClientHandler(s, in);
    }

    @Override public Response serve(IHTTPSession s) {
        ApiResponse r;
        CountingInput body = new CountingInput(s.getInputStream());
        try {
            r = handler.apply(new ApiRequest(s.getMethod().name(), s.getUri(), s.getHeaders(), s.getRemoteIpAddress(), body));
        } catch (Throwable t) {
            r = ApiError.INTERNAL.response(t.getClass().getSimpleName());
        }
        Response out = newFixedLengthResponse(status(r.status), r.contentType, r.body);
        for (Map.Entry<String, String> h : r.headers().entrySet()) out.addHeader(h.getKey(), h.getValue());
        out.addHeader("Cache-Control", "no-store");
        if (r.status >= 400 && Method.POST.equals(s.getMethod())) {
            // An error may be answered before the body was read (bad ticket, wrong token, unknown model, too large).
            // Closing a socket with unread bytes makes TCP send a reset, and the client, still uploading, sees
            // "Connection reset" instead of this answer. So read what is left of a declared body first (bounded),
            // then close, because the stream position may not be at a request boundary.
            drain(body, s.getHeaders().get("content-length"));
            out.closeConnection(true);
        }
        return out;
    }

    /** Reads and discards the rest of a body of {@code contentLength} bytes; gives up beyond {@link #MAX_DRAIN_BYTES} or on any error. */
    static void drain(CountingInput in, String contentLength) {
        long len;
        try { len = contentLength == null ? -1 : Long.parseLong(contentLength.trim()); } catch (NumberFormatException e) { return; }
        long left = len - in.count;
        if (len < 0 || left <= 0 || left > MAX_DRAIN_BYTES) return;
        byte[] buf = new byte[16 * 1024];
        try {
            while (left > 0) {
                int n = in.read(buf, 0, (int) Math.min(buf.length, left));
                if (n < 0) return;
                left -= n;
            }
        } catch (java.io.IOException ignored) {
            // client gone or read timeout: nothing more to do
        }
    }

    /** Counts the bytes the handler consumed, so {@link #drain} knows how much of the body is left. */
    static final class CountingInput extends java.io.FilterInputStream {
        long count;
        CountingInput(java.io.InputStream in) { super(in); }
        @Override public int read() throws java.io.IOException { int b = super.read(); if (b >= 0) count++; return b; }
        @Override public int read(byte[] b, int off, int len) throws java.io.IOException {
            int n = super.read(b, off, len);
            if (n > 0) count += n;
            return n;
        }
        @Override public long skip(long n) throws java.io.IOException { long k = super.skip(n); count += k; return k; }
        @Override public boolean markSupported() { return false; }
    }

    private static Response.IStatus status(int code) {
        for (Response.Status st : Response.Status.values()) if (st.getRequestStatus() == code) return st;
        return new Response.IStatus() {
            @Override public String getDescription() { return code + " " + (code == 429 ? "Too Many Requests" : "Error"); }
            @Override public int getRequestStatus() { return code; }
        };
    }
}
