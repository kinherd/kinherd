// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.widget.LinearLayout;

import dev.kinherd.app.R;

/** Two columns on TV (wide, read from a distance), one on phones: returns the containers to add cards to. */
final class Columns {
    private Columns() {}

    static LinearLayout[] split(LinearLayout content, boolean twoColumns) {
        if (!twoColumns) return new LinearLayout[]{content, content};
        content.setOrientation(LinearLayout.HORIZONTAL);
        content.setBaselineAligned(false);
        LinearLayout a = column(content), b = column(content);
        ((LinearLayout.LayoutParams) a.getLayoutParams()).setMarginEnd(content.getResources().getDimensionPixelSize(R.dimen.space_3));
        return new LinearLayout[]{a, b};
    }

    private static LinearLayout column(LinearLayout parent) {
        LinearLayout c = new LinearLayout(parent.getContext());
        c.setOrientation(LinearLayout.VERTICAL);
        parent.addView(c, new LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        return c;
    }
}
