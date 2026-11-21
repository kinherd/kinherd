// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageView;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import dev.kinherd.app.R;

/** (1) Onboarding: what this device will do, the privacy promise, and the one action: pair. */
public final class WelcomeFragment extends BaseFragment {
    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.fragment_welcome, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        super.onViewCreated(v, saved);
        ViewGroup features = v.findViewById(R.id.features);
        feature(features, R.drawable.ic_neurology, R.string.welcome_feature_run_title, R.string.welcome_feature_run_body);
        feature(features, R.drawable.ic_privacy_tip, R.string.welcome_feature_privacy_title, R.string.welcome_feature_privacy_body);
        feature(features, R.drawable.ic_verified_user, R.string.welcome_feature_signed_title, R.string.welcome_feature_signed_body);
        View pair = v.findViewById(R.id.pair_button);
        pair.setOnClickListener(x -> nav().openPair());
        if (saved == null) pair.requestFocus(); // TV: the D-pad starts on the only action
    }

    private static void feature(ViewGroup box, int icon, int title, int body) {
        View f = LayoutInflater.from(box.getContext()).inflate(R.layout.item_feature, box, false);
        ((ImageView) f.findViewById(R.id.feature_icon)).setImageResource(icon);
        ((TextView) f.findViewById(R.id.feature_title)).setText(title);
        ((TextView) f.findViewById(R.id.feature_body)).setText(body);
        box.addView(f);
    }

    @Override protected void render(UiState s) {}
}
