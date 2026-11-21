// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.app.Dialog;
import android.content.DialogInterface;
import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.DialogFragment;

import com.google.android.material.dialog.MaterialAlertDialogBuilder;

import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * (3) Confirmations the gateway needs from the person at the screen: pair with a hub an app / adb / a provisioning
 * file asked for (hub, certificate pin, publisher keys, warning), reset a provisioned pairing, trust a publisher
 * key by fingerprint. Buttons map 1:1 to {@link GatewayActions#answer}; dismissing records nothing, as before.
 * A dialog restored after process death finds no queued prompt and closes itself: nothing is ever pre-approved.
 */
public final class PromptDialog extends DialogFragment {
    public static final String TAG = "prompt";
    private static final String ID = "id";
    private boolean answered;

    public static PromptDialog of(long id) {
        PromptDialog d = new PromptDialog();
        Bundle a = new Bundle();
        a.putLong(ID, id);
        d.setArguments(a);
        return d;
    }

    public long promptId() { return requireArguments().getLong(ID); }

    @NonNull @Override public Dialog onCreateDialog(@Nullable Bundle saved) {
        Prompt p = GatewayActions.promptById(promptId());
        MaterialAlertDialogBuilder b = new MaterialAlertDialogBuilder(requireContext());
        if (p == null) { answered = true; return b.create(); } // gone (process death); closed in onStart
        View v = LayoutInflater.from(requireContext()).inflate(R.layout.dialog_prompt, null, false);
        TextView intro = v.findViewById(R.id.prompt_intro);
        View rowsCard = v.findViewById(R.id.prompt_rows);
        TextView warning = v.findViewById(R.id.prompt_warning);
        Ui.Rows rows = new Ui.Rows(rowsCard);
        switch (p.kind) {
            case CONFIRM_PAIR:
                b.setIcon(R.drawable.ic_shield).setTitle(getString(R.string.confirm_pair_title, Formatters.host(p.hub)));
                intro.setText(p.reason == Prompt.Reason.FILE ? R.string.confirm_pair_reason_file : R.string.confirm_pair_reason_intent);
                rows.add(getString(R.string.confirm_pair_hub), p.hub)
                        .add(getString(R.string.confirm_pair_cert), p.hubCertSha256 == null ? getString(R.string.confirm_pair_cert_none) : Formatters.groupHex(p.hubCertSha256))
                        .add(getString(R.string.confirm_pair_keys), p.publishers.isEmpty() ? getString(R.string.confirm_pair_keys_none) : String.join(", ", p.publishers));
                if (p.deviceFlow) rows.line(getString(R.string.confirm_pair_device_flow));
                warning.setText(R.string.confirm_pair_warning);
                b.setPositiveButton(R.string.confirm_pair_accept, (d, w) -> answer(true)).setNegativeButton(R.string.action_cancel, (d, w) -> answer(false));
                break;
            case CONFIRM_RESET:
                b.setIcon(R.drawable.ic_restart_alt).setTitle(R.string.confirm_reset_title);
                intro.setText(p.hub == null ? getString(R.string.confirm_reset_body)
                        : getString(R.string.confirm_reset_body) + "\n\n" + getString(R.string.confirm_reset_then, p.hub));
                warning.setText(R.string.confirm_pair_warning);
                b.setPositiveButton(R.string.confirm_reset_accept, (d, w) -> answer(true)).setNegativeButton(R.string.confirm_reset_keep, (d, w) -> answer(false));
                break;
            case TRUST_KEY:
                b.setIcon(R.drawable.ic_key).setTitle(R.string.trust_key_title);
                intro.setText(R.string.trust_key_body);
                rows.add(getString(R.string.trust_key_id), p.keyId).add(getString(R.string.trust_key_fingerprint), p.keyFingerprint);
                Ui.visible(warning, false);
                b.setPositiveButton(R.string.trust_key_accept, (d, w) -> answer(true)).setNegativeButton(R.string.trust_key_ignore, (d, w) -> answer(false));
                break;
        }
        rows.done();
        b.setView(v);
        return b.create();
    }

    @Override public void onStart() {
        super.onStart();
        if (GatewayActions.promptById(promptId()) == null) dismissAllowingStateLoss();
    }

    private void answer(boolean yes) {
        answered = true;
        GatewayActions.answer(requireContext(), promptId(), yes);
    }

    @Override public void onCancel(@NonNull DialogInterface d) {
        super.onCancel(d);
        if (!answered) { answered = true; GatewayActions.answer(requireContext(), promptId(), null); }
    }
}
