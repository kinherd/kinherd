// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.app.UiModeManager;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.res.ColorStateList;
import android.content.res.Configuration;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.AttrRes;
import androidx.annotation.ColorRes;
import androidx.annotation.DrawableRes;
import androidx.core.content.ContextCompat;
import androidx.core.graphics.Insets;
import androidx.core.view.ViewCompat;
import androidx.core.view.WindowInsetsCompat;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.card.MaterialCardView;
import com.google.android.material.chip.Chip;
import com.google.android.material.color.MaterialColors;

import dev.kinherd.app.R;

/** View helpers shared by the screens: insets, TV focus treatment, cards, label/value rows, tone colors. */
public final class Ui {
    private Ui() {}

    public static boolean isTv(Context c) {
        UiModeManager um = c.getSystemService(UiModeManager.class);
        return um != null && um.getCurrentModeType() == Configuration.UI_MODE_TYPE_TELEVISION;
    }

    /**
     * Edge-to-edge: {@code top} (the toolbar, or the first view) takes the status bar / cutout inset, {@code bottom}
     * (the scrolling content) the navigation bar and keyboard, {@code root} the side insets (landscape, cutouts), so
     * nothing hides behind system bars in either orientation.
     */
    public static void applyInsets(View root, View top, View bottom) {
        int topPad = top == null ? 0 : top.getPaddingTop(), bottomPad = bottom == null ? 0 : bottom.getPaddingBottom();
        int left = root.getPaddingLeft(), right = root.getPaddingRight();
        ViewCompat.setOnApplyWindowInsetsListener(root, (v, wi) -> {
            Insets bars = wi.getInsets(WindowInsetsCompat.Type.systemBars() | WindowInsetsCompat.Type.displayCutout());
            Insets ime = wi.getInsets(WindowInsetsCompat.Type.ime());
            v.setPadding(left + bars.left, v.getPaddingTop(), right + bars.right, v.getPaddingBottom());
            if (top != null) top.setPadding(top.getPaddingLeft(), topPad + bars.top, top.getPaddingRight(), top.getPaddingBottom());
            if (bottom != null) bottom.setPadding(bottom.getPaddingLeft(), bottom.getPaddingTop(), bottom.getPaddingRight(),
                    bottomPad + Math.max(bars.bottom, ime.bottom));
            return WindowInsetsCompat.CONSUMED;
        });
        ViewCompat.requestApplyInsets(root);
    }

    /**
     * D-pad focus on TV: focused cards lift slightly and get a thick primary outline (the outline color itself comes
     * from @color/card_stroke on every device, for keyboards too).
     */
    public static void focusable(View v) {
        if (!isTv(v.getContext())) return;
        float scale = v.getResources().getInteger(R.integer.focus_scale_percent) / 100f;
        int thin = v.getResources().getDimensionPixelSize(R.dimen.card_stroke);
        v.setOnFocusChangeListener((x, has) -> {
            x.animate().scaleX(has ? scale : 1f).scaleY(has ? scale : 1f).translationZ(has ? 8f : 0f).setDuration(150).start();
            if (x instanceof MaterialCardView) ((MaterialCardView) x).setStrokeWidth(has ? thin * 2 : thin);
        });
    }

    public static int color(View v, @AttrRes int attr) { return MaterialColors.getColor(v, attr); }

    public static int res(Context c, @ColorRes int id) { return ContextCompat.getColor(c, id); }

    /** Container / on-container colors for a tone. */
    public static int[] toneColors(View v, UiState.Tone t) {
        Context c = v.getContext();
        switch (t) {
            case GOOD: return new int[]{res(c, R.color.role_success_container), res(c, R.color.role_on_success_container)};
            case WARN: return new int[]{res(c, R.color.role_warning_container), res(c, R.color.role_on_warning_container)};
            case ERROR: return new int[]{color(v, com.google.android.material.R.attr.colorErrorContainer), color(v, com.google.android.material.R.attr.colorOnErrorContainer)};
            case BUSY: return new int[]{color(v, com.google.android.material.R.attr.colorPrimaryContainer), color(v, com.google.android.material.R.attr.colorOnPrimaryContainer)};
            case INFO: return new int[]{color(v, com.google.android.material.R.attr.colorSecondaryContainer), color(v, com.google.android.material.R.attr.colorOnSecondaryContainer)};
            default: return new int[]{color(v, com.google.android.material.R.attr.colorSurfaceContainerHighest), color(v, com.google.android.material.R.attr.colorOnSurfaceVariant)};
        }
    }

    /** A non-interactive status chip in a tone, with an optional icon. */
    public static void chip(Chip chip, CharSequence text, UiState.Tone tone, @DrawableRes int icon) {
        int[] c = toneColors(chip, tone);
        chip.setText(text);
        chip.setChipBackgroundColor(ColorStateList.valueOf(c[0]));
        chip.setTextColor(c[1]);
        chip.setChipStrokeWidth(0f);
        chip.setClickable(false);
        chip.setFocusable(false);
        if (icon != 0) {
            chip.setChipIconResource(icon);
            chip.setChipIconTint(ColorStateList.valueOf(c[1]));
            chip.setChipIconVisible(true);
        } else {
            chip.setChipIconVisible(false);
        }
        chip.setVisibility(View.VISIBLE);
    }

    /** A status pill (TextView on bg_pill) in a tone, with an optional leading icon; wraps instead of ellipsizing. */
    public static void pill(TextView t, CharSequence text, UiState.Tone tone, @DrawableRes int icon) {
        int[] c = toneColors(t, tone);
        t.setText(text);
        t.setTextColor(c[1]);
        t.setBackgroundTintList(ColorStateList.valueOf(c[0]));
        android.graphics.drawable.Drawable d = icon == 0 ? null : ContextCompat.getDrawable(t.getContext(), icon);
        if (d != null) {
            d = d.mutate();
            int px = Math.round(18 * t.getResources().getDisplayMetrics().density);
            d.setBounds(0, 0, px, px);
            d.setTint(c[1]);
        }
        t.setCompoundDrawablesRelative(d, null, null, null);
        t.setVisibility(View.VISIBLE);
    }

    public static Chip newChip(ViewGroup parent) {
        Chip c = new Chip(parent.getContext(), null, com.google.android.material.R.attr.chipStyle);
        c.setEnsureMinTouchTargetSize(false);
        return c;
    }

    // ---- generic card (card_rows.xml) ----

    /** Sets a card_rows card's header. */
    public static void card(View card, @DrawableRes int icon, CharSequence title) {
        ((ImageView) card.findViewById(R.id.card_icon)).setImageResource(icon);
        ((TextView) card.findViewById(R.id.card_title)).setText(title);
    }

    public static void cardBody(View card, CharSequence body) {
        TextView t = card.findViewById(R.id.card_body);
        t.setText(body);
        t.setVisibility(body == null || body.length() == 0 ? View.GONE : View.VISIBLE);
    }

    public static Chip cardChip(View card) { return card.findViewById(R.id.card_chip); }

    /** Label / value rows, reusing existing row views (keeps focus and avoids relayout flicker). */
    public static final class Rows {
        private final LinearLayout box;
        private int n;

        public Rows(View card) { box = card.findViewById(R.id.card_rows); n = 0; }

        public Rows add(CharSequence label, CharSequence value) {
            if (value == null || value.length() == 0) return this;
            View row;
            if (n < box.getChildCount() && box.getChildAt(n).getId() == R.id.kv_row) row = box.getChildAt(n);
            else {
                row = LayoutInflater.from(box.getContext()).inflate(R.layout.item_kv, box, false);
                row.setId(R.id.kv_row);
                box.addView(row, n);
            }
            ((TextView) row.findViewById(R.id.kv_label)).setText(label);
            ((TextView) row.findViewById(R.id.kv_value)).setText(value);
            row.setVisibility(View.VISIBLE);
            n++;
            return this;
        }

        /** A full-width line of text (bullets, notes). */
        public Rows line(CharSequence text) {
            if (text == null || text.length() == 0) return this;
            TextView t;
            if (n < box.getChildCount() && box.getChildAt(n).getId() == R.id.kv_line) t = (TextView) box.getChildAt(n);
            else {
                t = new TextView(box.getContext());
                t.setId(R.id.kv_line);
                t.setTextAppearance(com.google.android.material.R.style.TextAppearance_Material3_BodyMedium);
                int ts = box.getResources().getDimensionPixelSize(R.dimen.space_half);
                t.setPadding(0, ts, 0, ts);
                box.addView(t, n);
            }
            t.setTextAppearance(resolveStyle(box, com.google.android.material.R.attr.textAppearanceBodyMedium));
            t.setTextColor(color(box, com.google.android.material.R.attr.colorOnSurfaceVariant));
            t.setText(text);
            t.setVisibility(View.VISIBLE);
            n++;
            return this;
        }

        /** Removes rows beyond those added since construction. */
        public void done() {
            while (box.getChildCount() > n) box.removeViewAt(box.getChildCount() - 1);
            box.setVisibility(n == 0 ? View.GONE : View.VISIBLE);
        }
    }

    static int resolveStyle(View v, @AttrRes int attr) {
        android.util.TypedValue tv = new android.util.TypedValue();
        v.getContext().getTheme().resolveAttribute(attr, tv, true);
        return tv.resourceId;
    }

    /** Card action buttons (vertical stack); rebuilt only when the set of actions changes. */
    public static MaterialButton action(View card, int id, int styleAttrOrLayout, CharSequence text, @DrawableRes int icon, View.OnClickListener l) {
        LinearLayout box = card.findViewById(R.id.card_actions);
        MaterialButton b = box.findViewById(id);
        if (b == null) {
            b = (MaterialButton) LayoutInflater.from(card.getContext()).inflate(styleAttrOrLayout, box, false);
            b.setId(id);
            box.addView(b);
        }
        b.setText(text);
        if (icon != 0) b.setIconResource(icon);
        b.setOnClickListener(l);
        b.setVisibility(View.VISIBLE);
        box.setVisibility(View.VISIBLE);
        return b;
    }

    public static void hideAction(View card, int id) {
        LinearLayout box = card.findViewById(R.id.card_actions);
        View b = box.findViewById(id);
        if (b != null) b.setVisibility(View.GONE);
        boolean any = false;
        for (int i = 0; i < box.getChildCount(); i++) any |= box.getChildAt(i).getVisibility() == View.VISIBLE;
        box.setVisibility(any ? View.VISIBLE : View.GONE);
    }

    public static void copy(Context c, String label, String text) {
        ClipboardManager cm = c.getSystemService(ClipboardManager.class);
        if (cm != null) cm.setPrimaryClip(ClipData.newPlainText(label, text));
    }

    public static void visible(View v, boolean on) { if (v != null) v.setVisibility(on ? View.VISIBLE : View.GONE); }
}
