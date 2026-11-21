// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.Rect;
import android.graphics.RectF;

import dev.kinherd.app.model.ModelManifest.Preprocess;

import java.util.ArrayList;
import java.util.List;

/**
 * Draws the preprocessing views of a photo into a reusable {@code size × size} ARGB tile and returns the pixels of
 * each view. Bilinear filtering and the CLIP mean padding colour match the MVP. Not thread-safe (one per runner).
 */
final class TileRenderer {
    static final int PAD = Color.rgb(122, 116, 104); // CLIP mean colour
    private static final Paint FILTER = new Paint(Paint.FILTER_BITMAP_FLAG);

    private final int size;
    private final Preprocess preprocess;
    private Bitmap tile;

    TileRenderer(int size, Preprocess preprocess) { this.size = size; this.preprocess = preprocess; }

    List<int[]> render(Bitmap src) {
        if (tile == null) tile = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888);
        List<int[]> out = new ArrayList<>(2);
        Canvas cv = new Canvas(tile);
        for (ViewGeometry.View v : ViewGeometry.views(preprocess, src.getWidth(), src.getHeight(), size)) {
            cv.drawColor(PAD);
            cv.drawBitmap(src, new Rect(v.srcL, v.srcT, v.srcR, v.srcB), new RectF(v.dstL, v.dstT, v.dstR, v.dstB), FILTER);
            int[] px = new int[size * size];
            tile.getPixels(px, 0, size, 0, 0, size, size);
            out.add(px);
        }
        return out;
    }

    void release() { if (tile != null) { tile.recycle(); tile = null; } }
}
