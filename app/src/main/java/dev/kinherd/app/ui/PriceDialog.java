// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.app.Dialog;
import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.widget.EditText;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.appcompat.app.AlertDialog;
import androidx.fragment.app.DialogFragment;
import androidx.fragment.app.Fragment;

import com.google.android.material.dialog.MaterialAlertDialogBuilder;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.google.android.material.textfield.TextInputLayout;

import dev.kinherd.app.R;

/**
 * "Edit price" for one model on this device: price per request in credits, marketplace visibility and enabled,
 * saved with {@code PUT /v1/listings} under the node key (the hub lets a node change its own listings). A
 * DialogFragment so it survives rotation. What the hub refuses stays under the field; any other outcome goes to the host
 * as fragment result {@link #RESULT} ({@link #ERROR}: null on success, or a constant of {@link MarketRepository}).
 */
public final class PriceDialog extends DialogFragment {
    static final String RESULT = "price-saved", ERROR = "error";
    private static final String MODEL = "model", TITLE = "title", PRICE = "price", MARKET = "market", ENABLED = "enabled",
            SUGGESTED = "suggested", LOW = "low", HIGH = "high", MIN = "min", MAX = "max", SOURCE = "source", FEE = "fee";

    static void show(Fragment host, String model, String title, Market.Listing l, double feePercent) {
        PriceDialog d = new PriceDialog();
        Bundle a = new Bundle();
        a.putString(MODEL, model); a.putString(TITLE, title);
        a.putLong(PRICE, l.price); a.putBoolean(MARKET, l.market()); a.putBoolean(ENABLED, l.enabled);
        a.putLong(SUGGESTED, l.suggested); a.putLong(LOW, l.low); a.putLong(HIGH, l.high); a.putDouble(FEE, feePercent);
        a.putLong(MIN, l.min); a.putLong(MAX, l.max); a.putString(SOURCE, l.latencySource);
        d.setArguments(a);
        d.show(host.getChildFragmentManager(), RESULT);
    }

    @NonNull @Override public Dialog onCreateDialog(@Nullable Bundle saved) {
        Bundle a = requireArguments();
        Market.Listing l = new Market.Listing();
        l.price = a.getLong(PRICE);
        l.suggested = a.getLong(SUGGESTED); l.low = a.getLong(LOW); l.high = a.getLong(HIGH);
        l.min = a.getLong(MIN); l.max = a.getLong(MAX); l.latencySource = a.getString(SOURCE);
        Market.PriceForm form = new Market.PriceForm(l, a.getString(TITLE));
        View v = LayoutInflater.from(requireContext()).inflate(R.layout.dialog_price, null, false);
        TextInputLayout layout = v.findViewById(R.id.price_layout);
        EditText price = v.findViewById(R.id.price_input);
        MaterialSwitch market = v.findViewById(R.id.market_switch), enabled = v.findViewById(R.id.enabled_switch);
        if (saved == null) {
            price.setText(form.price);
            market.setChecked(a.getBoolean(MARKET));
            enabled.setChecked(a.getBoolean(ENABLED));
        }
        layout.setHint(text(form.hint));
        if (form.helper != null) layout.setHelperText(text(form.helper));
        layout.setEnabled(!form.fixed);
        enabled.setText(text(form.enabled));
        TextView fee = v.findViewById(R.id.fee_text);
        fee.setText(getString(R.string.market_edit_fee, Market.percent(a.getDouble(FEE))));
        Ui.visible(fee, a.getDouble(FEE) > 0);

        AlertDialog d = new MaterialAlertDialogBuilder(requireContext(), R.style.ThemeOverlay_Gateway_Dialog)
                .setIcon(R.drawable.ic_payments)
                .setTitle(text(form.title))
                .setView(v)
                .setNegativeButton(R.string.action_cancel, null)
                .setPositiveButton(R.string.action_save, null)
                .create();
        d.setOnShowListener(x -> d.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(y -> {
            long micro = form.parse(price.getText().toString());
            if (micro < 0) { layout.setError(text(form.invalid)); return; }
            layout.setError(null);
            d.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(false);
            String model = a.getString(MODEL);
            MarketRepository.get().update(model, micro, market.isChecked() ? "market" : "private", enabled.isChecked(), err -> {
                v.post(() -> {
                    if (!isAdded()) return;
                    if (err != null && !err.equals(MarketRepository.FORBIDDEN) && !err.equals(MarketRepository.FIXED_PRICES)) {
                        layout.setError(getString(R.string.settings_failed, err));
                        d.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
                        return;
                    }
                    Bundle r = new Bundle();
                    r.putString(ERROR, err);
                    getParentFragmentManager().setFragmentResult(RESULT, r);
                    dismissAllowingStateLoss();
                });
            });
        }));
        return d;
    }

    private String text(Market.Text t) { return getString(t.id, t.args); }
}
