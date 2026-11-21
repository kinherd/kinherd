// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Context;
import android.text.TextPaint;
import android.util.AttributeSet;
import android.util.TypedValue;
import android.view.View;

import androidx.appcompat.widget.AppCompatTextView;

/**
 * One line of text that shrinks (never grows) to fit its width: the device-flow user code and approval URL, which
 * should stay on one line at any screen width and font scale. The text size from the layout / text appearance is
 * the maximum; it scales down linearly (letter spacing is in ems, so it scales along). Text that would need less
 * than {@link #FLOOR} of that size is shown at full size and wraps instead. Use with a non-wrap_content width.
 */
public final class FitTextView extends AppCompatTextView {
    private float maxPx = -1;
    private final TextPaint probe = new TextPaint();

    public FitTextView(Context c) { this(c, null); }

    public FitTextView(Context c, AttributeSet a) {
        super(c, a);
        setMaxLines(1);
        setHorizontallyScrolling(false);
    }

    @Override public void setTextAppearance(int resId) {
        super.setTextAppearance(resId);
        maxPx = -1;
    }

    @Override protected void onMeasure(int widthSpec, int heightSpec) {
        if (maxPx < 0) maxPx = getTextSize();
        int avail = MeasureSpec.getSize(widthSpec) - getCompoundPaddingLeft() - getCompoundPaddingRight();
        CharSequence t = getText();
        if (MeasureSpec.getMode(widthSpec) != MeasureSpec.UNSPECIFIED && avail > 0 && t.length() > 0) {
            float size = fit(t, avail);
            boolean wrap = size < maxPx * FLOOR; // too long to shrink readably (a long URL): full size, wrapped
            if (wrap) size = maxPx;
            if (getMaxLines() != (wrap ? Integer.MAX_VALUE : 1)) setMaxLines(wrap ? Integer.MAX_VALUE : 1);
            if (Math.abs(size - getTextSize()) > 0.5f) super.setTextSize(TypedValue.COMPLEX_UNIT_PX, size);
        }
        super.onMeasure(widthSpec, heightSpec);
    }

    /** Smallest size, as a fraction of the maximum, it shrinks to before wrapping instead. */
    private static final float FLOOR = 0.55f;

    @Override public void setTextSize(int unit, float size) {
        super.setTextSize(unit, size);
        maxPx = getTextSize();
    }

    private float fit(CharSequence t, int avail) {
        probe.set(getPaint());
        probe.setTextSize(maxPx);
        float w = probe.measureText(t, 0, t.length());
        return w <= avail ? maxPx : maxPx * avail / w * 0.98f;
    }

    /** Re-fit after the text changes (a new code) without a layout pass left over from the old one. */
    @Override protected void onTextChanged(CharSequence text, int start, int before, int after) {
        super.onTextChanged(text, start, before, after);
        if (getLayoutParams() != null && getVisibility() != View.GONE) requestLayout();
    }
}
