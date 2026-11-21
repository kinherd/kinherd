// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import dev.kinherd.app.model.ModelManifest.Preprocess;

import java.util.ArrayList;
import java.util.List;

/**
 * Which part of a {@code w × h} photo is drawn where in the {@code s × s} model tile, per preprocessing mode.
 * Pure arithmetic (Android's Rect/RectF are built from it), identical to the MVP's ClipEncoder for clip-two-view.
 */
public final class ViewGeometry {
    /** Source rectangle in photo pixels and destination rectangle in tile pixels. */
    public static final class View {
        public final int srcL, srcT, srcR, srcB;
        public final float dstL, dstT, dstR, dstB;
        /** True when the tile must be filled with the padding colour first (letterbox). */
        public final boolean padded;

        View(int sl, int st, int sr, int sb, float dl, float dt, float dr, float db, boolean padded) {
            srcL = sl; srcT = st; srcR = sr; srcB = sb; dstL = dl; dstT = dt; dstR = dr; dstB = db; this.padded = padded;
        }
    }

    private ViewGeometry() {}

    public static List<View> views(Preprocess p, int w, int h, int s) {
        List<View> v = new ArrayList<>(2);
        int side = Math.min(w, h);
        View crop = new View((w - side) / 2, (h - side) / 2, (w + side) / 2, (h + side) / 2, 0, 0, s, s, false);
        switch (p) {
            case CLIP_TWO_VIEW: {
                int big = Math.max(w, h);
                float sc = s / (float) big, dw = w * sc, dh = h * sc;
                v.add(new View(0, 0, w, h, (s - dw) / 2, (s - dh) / 2, (s + dw) / 2, (s + dh) / 2, true));
                v.add(crop);
                break;
            }
            case CENTER_CROP: v.add(crop); break;
            case RESIZE: v.add(new View(0, 0, w, h, 0, 0, s, s, false)); break;
        }
        return v;
    }
}
