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
 * DialogFragment so it survives rotation; the outcome goes to the host as fragment result {@link #RESULT}
 * ({@link #ERROR}: null on success, "FORBIDDEN", or the hub's reason).
 */
public final class PriceDialog extends DialogFragment {
    static final String RESULT = "price-saved", ERROR = "error";
    private static final String MODEL = "model", TITLE = "title", PRICE = "price", MARKET = "market", ENABLED = "enabled",
            SUGGESTED = "suggested", LOW = "low", HIGH = "high", FEE = "fee";

    static void show(Fragment host, String model, String title, Market.Listing l, double feePercent) {
        PriceDialog d = new PriceDialog();
        Bundle a = new Bundle();
        a.putString(MODEL, model); a.putString(TITLE, title);
        a.putLong(PRICE, l.price); a.putBoolean(MARKET, l.market()); a.putBoolean(ENABLED, l.enabled);
        a.putLong(SUGGESTED, l.suggested); a.putLong(LOW, l.low); a.putLong(HIGH, l.high); a.putDouble(FEE, feePercent);
        d.setArguments(a);
        d.show(host.getChildFragmentManager(), RESULT);
    }

    @NonNull @Override public Dialog onCreateDialog(@Nullable Bundle saved) {
        Bundle a = requireArguments();
        View v = LayoutInflater.from(requireContext()).inflate(R.layout.dialog_price, null, false);
        TextInputLayout layout = v.findViewById(R.id.price_layout);
        EditText price = v.findViewById(R.id.price_input);
        MaterialSwitch market = v.findViewById(R.id.market_switch), enabled = v.findViewById(R.id.enabled_switch);
        if (saved == null) {
            price.setText(Market.amount(a.getLong(PRICE)));
            market.setChecked(a.getBoolean(MARKET));
            enabled.setChecked(a.getBoolean(ENABLED));
        }
        long sug = a.getLong(SUGGESTED);
        if (sug >= 0) layout.setHelperText(getString(R.string.market_edit_suggested, Market.amount(sug),
                Market.amount(Math.max(0, a.getLong(LOW))), Market.amount(Math.max(0, a.getLong(HIGH)))));
        TextView fee = v.findViewById(R.id.fee_text);
        fee.setText(getString(R.string.market_edit_fee, Market.percent(a.getDouble(FEE))));
        Ui.visible(fee, a.getDouble(FEE) > 0);

        AlertDialog d = new MaterialAlertDialogBuilder(requireContext(), R.style.ThemeOverlay_Gateway_Dialog)
                .setIcon(R.drawable.ic_payments)
                .setTitle(getString(R.string.market_edit_title, a.getString(TITLE)))
                .setView(v)
                .setNegativeButton(R.string.action_cancel, null)
                .setPositiveButton(R.string.action_save, null)
                .create();
        d.setOnShowListener(x -> d.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(y -> {
            long micro = Market.parseCredits(price.getText().toString());
            if (micro < 0) { layout.setError(getString(R.string.market_edit_invalid)); return; }
            layout.setError(null);
            d.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(false);
            String model = a.getString(MODEL);
            MarketRepository.get().update(model, micro, market.isChecked() ? "market" : "private", enabled.isChecked(), err -> {
                Bundle r = new Bundle();
                r.putString(ERROR, err);
                v.post(() -> {
                    if (!isAdded()) return;
                    getParentFragmentManager().setFragmentResult(RESULT, r);
                    dismissAllowingStateLoss();
                });
            });
        }));
        return d;
    }
}
