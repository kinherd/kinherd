// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;


import dev.kinherd.app.R;

/** (4) Paired, waiting for the hub admin's approval: what to compare on the hub, live link state, and a way out. */
public final class WaitingFragment extends BaseFragment {
    private TextView body;
    private TextView status;
    private View deviceCard;

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.fragment_waiting, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        body = v.findViewById(R.id.waiting_body);
        status = v.findViewById(R.id.waiting_status);
        deviceCard = v.findViewById(R.id.device_card);
        super.onViewCreated(v, saved);
        Ui.card(deviceCard, R.drawable.ic_fingerprint, getString(R.string.waiting_this_device));
        View reset = v.findViewById(R.id.reset_button);
        reset.setOnClickListener(x -> ConfirmDialog.resetPairing(this));
        ConfirmDialog.onReset(this);
        if (saved == null) reset.requestFocus();
    }

    @Override protected void render(UiState s) {
        UiState.Connection c = s.connection;
        String hub = c != null ? Texts.hubLabel(requireContext(), c.hubName, c.hubHost)
                : Texts.hubLabel(requireContext(), s.pairing.hubName, Formatters.host(s.pairing.hub));
        body.setText(getString(R.string.waiting_body, hub));
        boolean connected = c != null && (c.state == UiState.LinkState.PENDING || c.state == UiState.LinkState.CONNECTED);
        Ui.pill(status, getString(connected ? R.string.waiting_connected : R.string.waiting_connecting),
                connected ? UiState.Tone.WARN : UiState.Tone.BUSY, connected ? R.drawable.ic_hourglass_empty : R.drawable.ic_sync);
        UiState.DeviceCard d = s.device;
        new Ui.Rows(deviceCard)
                .add(getString(R.string.row_node_name), c == null ? null : c.nodeName)
                .add(getString(R.string.row_hub), c == null ? null : d == null ? null : c.hubHost)
                .add(getString(R.string.card_device), d.title)
                .add(getString(R.string.row_chip), d.soc)
                .add(getString(R.string.row_system), d.os)
                .add(getString(R.string.row_memory), d.ram)
                .add(getString(R.string.row_abi), d.abi)
                .done();
    }
}
