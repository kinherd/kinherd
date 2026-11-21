// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Context;
import android.util.AttributeSet;
import android.widget.LinearLayout;

import dev.kinherd.app.R;

/** A LinearLayout capped at {@code @dimen/content_max_width}, so content stays readable on tablets and TVs. */
public class MaxWidthLinearLayout extends LinearLayout {
    private final int maxWidth;

    public MaxWidthLinearLayout(Context c, AttributeSet a) {
        super(c, a);
        maxWidth = c.getResources().getDimensionPixelSize(R.dimen.content_max_width);
    }

    @Override protected void onMeasure(int widthSpec, int heightSpec) {
        int w = MeasureSpec.getSize(widthSpec);
        if (w > maxWidth) widthSpec = MeasureSpec.makeMeasureSpec(maxWidth, MeasureSpec.getMode(widthSpec) == MeasureSpec.UNSPECIFIED
                ? MeasureSpec.AT_MOST : MeasureSpec.getMode(widthSpec));
        super.onMeasure(widthSpec, heightSpec);
    }
}
