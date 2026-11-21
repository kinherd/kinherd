// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Intent;
import android.net.Uri;
import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.LinearLayout;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import com.google.android.material.appbar.MaterialToolbar;

import dev.kinherd.app.R;

/** Open-source licences of the components in the APK (res/values/licences.xml). */
public final class LicencesFragment extends BaseFragment {
    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.view_screen, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        LinearLayout content = v.findViewById(R.id.content);
        LayoutInflater inf = LayoutInflater.from(requireContext());
        View intro = inf.inflate(R.layout.card_rows, content, false);
        Ui.card(intro, R.drawable.ic_description, getString(R.string.licences_title));
        Ui.cardBody(intro, getString(R.string.licences_intro, getString(R.string.brand_name)));
        new Ui.Rows(intro).done();
        content.addView(intro);
        for (String item : getResources().getStringArray(R.array.licences)) {
            String[] p = item.split("\\|");
            View c = inf.inflate(R.layout.card_rows, content, false);
            Ui.card(c, R.drawable.ic_deployed_code, p[0]);
            Ui.cardBody(c, p[1] + (p.length > 2 ? "\n" + p[2] : ""));
            new Ui.Rows(c).done();
            if (p.length > 2) {
                Intent open = new Intent(Intent.ACTION_VIEW, Uri.parse(p[2]));
                if (open.resolveActivity(requireContext().getPackageManager()) != null) {
                    c.setClickable(true);
                    c.setFocusable(true);
                    c.setOnClickListener(x -> startActivity(open));
                } else if (tv()) c.setFocusable(true); // D-pad scrolling
                Ui.focusable(c);
            }
            content.addView(c);
        }
        super.onViewCreated(v, saved);
        MaterialToolbar tb = v.findViewById(R.id.toolbar);
        tb.setTitle(R.string.licences_title);
        tb.setNavigationIcon(R.drawable.ic_arrow_back);
        tb.setNavigationOnClickListener(x -> nav().back());
    }

    @Override protected void render(UiState s) {}
}
