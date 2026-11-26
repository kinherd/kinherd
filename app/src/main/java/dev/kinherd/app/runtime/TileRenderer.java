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
 * each view. Bilinear filtering and the CLIP mean padding colour match the MVP. The returned arrays are reused by the
 * next call (the runner packs them before rendering again). Not thread-safe (one per runner).
 */
final class TileRenderer {
    static final int PAD = Color.rgb(122, 116, 104); // CLIP mean colour
    private static final Paint FILTER = new Paint(Paint.FILTER_BITMAP_FLAG);

    private final int size;
    private final Preprocess preprocess;
    private Bitmap tile;
    /** Pixel arrays handed out by {@link #render}, one per view, reused by the next call. */
    private final List<int[]> pixels = new ArrayList<>(2);

    TileRenderer(int size, Preprocess preprocess) { this.size = size; this.preprocess = preprocess; }

    List<int[]> render(Bitmap src) {
        if (tile == null) tile = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888);
        List<ViewGeometry.View> views = ViewGeometry.views(preprocess, src.getWidth(), src.getHeight(), size);
        while (pixels.size() < views.size()) pixels.add(new int[size * size]);
        List<int[]> out = new ArrayList<>(views.size());
        Canvas cv = new Canvas(tile);
        for (int i = 0; i < views.size(); i++) {
            ViewGeometry.View v = views.get(i);
            cv.drawColor(PAD);
            cv.drawBitmap(src, new Rect(v.srcL, v.srcT, v.srcR, v.srcB), new RectF(v.dstL, v.dstT, v.dstR, v.dstB), FILTER);
            int[] px = pixels.get(i);
            tile.getPixels(px, 0, size, 0, 0, size, size);
            out.add(px);
        }
        return out;
    }

    void release() {
        if (tile != null) { tile.recycle(); tile = null; }
        pixels.clear();
    }
}
