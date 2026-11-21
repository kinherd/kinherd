// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import java.io.InputStream;
import java.util.Collections;
import java.util.Map;

/** Transport-independent HTTP request (built by the NanoHTTPD adapter, or directly in tests). Header names are lower-case. */
public final class ApiRequest {
    public final String method, path, remoteIp;
    private final Map<String, String> headers;
    public final InputStream body;

    public ApiRequest(String method, String path, Map<String, String> headers, String remoteIp, InputStream body) {
        this.method = method; this.path = path; this.remoteIp = remoteIp; this.body = body;
        this.headers = headers == null ? Collections.emptyMap() : headers;
    }

    public String header(String lowerCaseName) { return headers.get(lowerCaseName); }
}
