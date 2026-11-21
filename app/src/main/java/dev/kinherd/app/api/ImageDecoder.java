// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import android.graphics.Bitmap;

import java.io.IOException;

/** Decodes request bytes into an image no larger than {@code maxSide} on its long edge. */
public interface ImageDecoder {
    /** @throws IOException when the bytes are not a supported image */
    Bitmap decode(byte[] bytes, int maxSide) throws IOException;
}
