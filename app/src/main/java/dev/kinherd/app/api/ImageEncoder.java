// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import android.graphics.Bitmap;

import java.io.IOException;

/** Encodes a same-device caller's pixels for forwarding to a peer gateway (JPEG, quality 95 on Android). */
public interface ImageEncoder {
    byte[] jpeg(Bitmap bitmap) throws IOException;
}
