// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import android.graphics.Bitmap;
import android.graphics.BitmapFactory;

import java.io.IOException;

/**
 * Android {@link BitmapFactory} decoder. Reads the bounds first and down-samples by powers of two so a huge photo
 * cannot exhaust memory (models only need a few hundred pixels).
 */
public final class BitmapImageDecoder implements ImageDecoder {
    @Override public Bitmap decode(byte[] b, int maxSide) throws IOException {
        BitmapFactory.Options o = new BitmapFactory.Options();
        o.inJustDecodeBounds = true;
        BitmapFactory.decodeByteArray(b, 0, b.length, o);
        if (o.outWidth <= 0 || o.outHeight <= 0) throw new IOException("not a decodable image (JPEG, PNG, WebP, GIF, BMP or HEIF expected)");
        int ss = 1;
        while (Math.max(o.outWidth, o.outHeight) / (ss * 2) >= maxSide) ss *= 2;
        BitmapFactory.Options d = new BitmapFactory.Options();
        d.inSampleSize = ss;
        d.inPreferredConfig = Bitmap.Config.ARGB_8888;
        Bitmap bmp = BitmapFactory.decodeByteArray(b, 0, b.length, d);
        if (bmp == null) throw new IOException("image could not be decoded");
        return bmp;
    }
}
