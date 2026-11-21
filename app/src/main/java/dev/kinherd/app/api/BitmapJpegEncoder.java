// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import android.graphics.Bitmap;

import java.io.ByteArrayOutputStream;
import java.io.IOException;

/** {@link Bitmap#compress} at JPEG quality 95, the same quality the client library sends over the LAN. */
public final class BitmapJpegEncoder implements ImageEncoder {
    public static final int QUALITY = 95;

    @Override public byte[] jpeg(Bitmap b) throws IOException {
        ByteArrayOutputStream out = new ByteArrayOutputStream(256 * 1024);
        if (!b.compress(Bitmap.CompressFormat.JPEG, QUALITY, out)) throw new IOException("JPEG encoding failed");
        return out.toByteArray();
    }
}
