// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.app.Dialog;
import android.os.Bundle;
import android.text.InputType;
import android.view.LayoutInflater;
import android.view.View;
import android.widget.EditText;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.appcompat.app.AlertDialog;
import androidx.fragment.app.DialogFragment;
import androidx.fragment.app.Fragment;

import com.google.android.material.dialog.MaterialAlertDialogBuilder;
import com.google.android.material.snackbar.Snackbar;
import com.google.android.material.textfield.TextInputLayout;

import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * Simple confirmations (and the port editor) as DialogFragments, so they survive rotation; the answer comes back
 * through the Fragment Result API to whichever instance of the host fragment is alive.
 */
public final class ConfirmDialog extends DialogFragment {
    static final String RESET = "confirm-reset", PORT = "edit-port", AUTO = "confirm-auto";
    private static final String KEY = "key", TITLE = "title", BODY = "body", OK = "ok", DESTRUCTIVE = "destructive", ICON = "icon", VALUE = "value",
            FORGET_KEYS = "forgetKeys";

    static ConfirmDialog of(String key, int title, int body, int ok, int icon, boolean destructive) {
        ConfirmDialog d = new ConfirmDialog();
        Bundle a = new Bundle();
        a.putString(KEY, key); a.putInt(TITLE, title); a.putInt(BODY, body); a.putInt(OK, ok); a.putInt(ICON, icon); a.putBoolean(DESTRUCTIVE, destructive);
        d.setArguments(a);
        return d;
    }

    /** Destructive "Reset pairing?" confirmation; pair with {@link #onReset} in the host's onViewCreated. */
    public static void resetPairing(Fragment host) {
        of(RESET, R.string.reset_title, R.string.reset_body, R.string.reset_accept, R.drawable.ic_restart_alt, true)
                .show(host.getChildFragmentManager(), RESET);
    }

    static void onReset(Fragment host) {
        host.getChildFragmentManager().setFragmentResultListener(RESET, host.getViewLifecycleOwner(), (k, b) -> {
            View root = host.getView();
            boolean forget = b.getBoolean(FORGET_KEYS);
            GatewayActions.resetPairing(host.requireContext(), forget, () -> {
                if (root != null && root.isAttachedToWindow())
                    Snackbar.make(root, forget ? R.string.reset_done_keys : R.string.reset_done, Snackbar.LENGTH_SHORT).show();
            });
        });
    }

    /**
     * "Apply recipes automatically?": turning it on is confirmed (switching it off needs no confirmation). Pair with
     * {@link #onAutoApply} in the host's onViewCreated.
     */
    static void confirmAutoApply(Fragment host) {
        of(AUTO, R.string.auto_confirm_title, R.string.auto_confirm_body, R.string.auto_confirm_accept, R.drawable.ic_bolt, false)
                .show(host.getChildFragmentManager(), AUTO);
    }

    static void onAutoApply(Fragment host, java.util.function.Consumer<String> done) {
        host.getChildFragmentManager().setFragmentResultListener(AUTO, host.getViewLifecycleOwner(),
                (k, b) -> GatewayActions.setAutoApply(host.requireContext(), true, done));
    }

    /** Port editor: result bundle has "value" (int). */
    static void editPort(Fragment host, int current) {
        ConfirmDialog d = of(PORT, R.string.settings_direct_port, 0, R.string.action_ok, R.drawable.ic_lan, false);
        d.requireArguments().putInt(VALUE, current);
        d.show(host.getChildFragmentManager(), PORT);
    }

    @NonNull @Override public Dialog onCreateDialog(@Nullable Bundle saved) {
        Bundle a = requireArguments();
        boolean destructive = a.getBoolean(DESTRUCTIVE);
        MaterialAlertDialogBuilder b = new MaterialAlertDialogBuilder(requireContext(),
                destructive ? R.style.ThemeOverlay_Gateway_Dialog_Destructive : R.style.ThemeOverlay_Gateway_Dialog)
                .setTitle(a.getInt(TITLE)).setNegativeButton(R.string.action_cancel, null);
        if (a.getInt(ICON) != 0) b.setIcon(a.getInt(ICON));
        if (a.getInt(BODY) != 0) b.setMessage(a.getInt(BODY));
        if (PORT.equals(a.getString(KEY))) {
            View v = LayoutInflater.from(requireContext()).inflate(R.layout.dialog_port, null, false);
            TextInputLayout l = v.findViewById(R.id.port_layout);
            EditText e = v.findViewById(R.id.port_input);
            e.setInputType(InputType.TYPE_CLASS_NUMBER);
            if (saved == null) e.setText(String.valueOf(a.getInt(VALUE)));
            b.setView(v).setPositiveButton(a.getInt(OK), null);
            AlertDialog d = b.create();
            d.setOnShowListener(x -> d.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener(y -> {
                int port;
                try { port = Integer.parseInt(e.getText().toString().trim()); } catch (NumberFormatException ex) { port = -1; }
                if (port < 1024 || port > 65535) { l.setError(getString(R.string.settings_direct_port_invalid)); return; }
                Bundle r = new Bundle();
                r.putInt(VALUE, port);
                getParentFragmentManager().setFragmentResult(PORT, r);
                dismiss();
            }));
            return d;
        }
        b.setPositiveButton(a.getInt(OK), (d, w) -> getParentFragmentManager().setFragmentResult(a.getString(KEY), new Bundle()));
        if (RESET.equals(a.getString(KEY))) b.setNeutralButton(R.string.reset_forget_keys, (d, w) -> { // also drop the old hub's keys
            Bundle r = new Bundle();
            r.putBoolean(FORGET_KEYS, true);
            getParentFragmentManager().setFragmentResult(RESET, r);
        });
        return b.create();
    }

    static int value(Bundle result) { return result.getInt(VALUE); }
}
