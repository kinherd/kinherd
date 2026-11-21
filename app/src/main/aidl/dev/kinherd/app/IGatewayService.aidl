// SPDX-License-Identifier: Apache-2.0

// Same-device gateway API. Keep this file identical in :app and :client (same package and name).
// Callers need the signature permission dev.kinherd.app.permission.USE_GATEWAY. Append new methods at the end
// only, so older clients keep working.
package dev.kinherd.app;

import android.os.SharedMemory;

interface IGatewayService {
    /** Same JSON as GET /v1/models. */
    String listModels();

    /**
     * Runs a model on width x height ARGB_8888 pixels: the raw bytes Bitmap.copyPixelsToBuffer writes (row-major,
     * 4 bytes per pixel, stride width*4), at most 4096 x 4096. Returns the same JSON as POST /v1/models/{id}/run,
     * or the API's {"error":{"code","message"}} object.
     */
    String run(String modelId, in SharedMemory pixels, int width, int height);
}
