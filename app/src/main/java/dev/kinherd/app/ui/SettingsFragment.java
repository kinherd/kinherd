// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Intent;
import android.os.Bundle;
import android.provider.Settings;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import com.google.android.material.appbar.MaterialToolbar;
import com.google.android.material.card.MaterialCardView;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.google.android.material.snackbar.Snackbar;

import dev.kinherd.app.AppUpdater;
import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * (7) Settings: pause serving, stay awake on battery, battery optimisation, direct connections and port, automatic
 * recipes, publisher keys offered by the hub, reset pairing (destructive confirmation), share diagnostics, version,
 * licences. Each row is a single D-pad target; switches flip on OK / tap of the whole row.
 */
public final class SettingsFragment extends BaseFragment {
    private View protSection, protCharging, protScreen, protIdle, protThermal, protMetered, protDefaults;
    private View serve, keepAwake, chatEngine, battery, directRow, port, autoApply, pairedWith, offeredKeys, reset, share, version;
    private UiState.SettingsState last;

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.view_screen, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        LinearLayout content = v.findViewById(R.id.content);
        LinearLayout[] col = Columns.split(content, tv());
        LinearLayout s1 = section(col[0], R.string.settings_section_serving);
        serve = row(s1, R.drawable.ic_play_circle, R.string.settings_serve, true);
        keepAwake = row(s1, R.drawable.ic_bolt, R.string.settings_keep_awake, true);
        chatEngine = row(s1, R.drawable.ic_neurology, R.string.settings_chat_engine, true);
        battery = row(s1, R.drawable.ic_battery_full, R.string.settings_battery, false);
        LinearLayout sp = section(col[0], R.string.settings_section_protections);
        protSection = sp;
        protCharging = row(sp, R.drawable.ic_battery_charging_full, R.string.settings_prot_charging, true);
        protScreen = row(sp, R.drawable.ic_smartphone, R.string.settings_prot_screen, true);
        protIdle = row(sp, R.drawable.ic_schedule, R.string.settings_prot_idle, false);
        protThermal = row(sp, R.drawable.ic_sensors, R.string.settings_prot_thermal, false);
        protMetered = row(sp, R.drawable.ic_wifi, R.string.settings_prot_metered, true);
        protDefaults = row(sp, R.drawable.ic_restart_alt, R.string.settings_prot_defaults, false);
        LinearLayout s2 = section(col[0], R.string.settings_section_direct);
        directRow = row(s2, R.drawable.ic_lan, R.string.settings_direct, true);
        port = row(s2, R.drawable.ic_router, R.string.settings_direct_port, false);
        LinearLayout s3 = section(col[0], R.string.settings_section_recipes);
        autoApply = row(s3, R.drawable.ic_tune, R.string.settings_auto_apply, true);
        LinearLayout s4 = section(col[1], R.string.settings_section_pairing);
        pairedWith = row(s4, R.drawable.ic_hub, R.string.settings_paired_with, false);
        offeredKeys = row(s4, R.drawable.ic_key, R.string.settings_offered_keys, false);
        reset = row(s4, R.drawable.ic_restart_alt, R.string.settings_reset, false);
        LinearLayout s5 = section(col[1], R.string.settings_section_support);
        share = row(s5, R.drawable.ic_share, R.string.settings_share, false);
        LinearLayout s6 = section(col[1], R.string.settings_section_about);
        version = row(s6, R.drawable.ic_info, R.string.settings_version, false);
        View licences = row(s6, R.drawable.ic_description, R.string.settings_licences, false);
        super.onViewCreated(v, saved);
        MaterialToolbar tb = v.findViewById(R.id.toolbar);
        tb.setTitle(R.string.settings_title);
        tb.setNavigationIcon(R.drawable.ic_arrow_back);
        tb.setNavigationOnClickListener(x -> nav().back());

        summary(serve, getString(R.string.settings_serve_summary));
        summary(keepAwake, getString(R.string.settings_keep_awake_summary));
        summary(chatEngine, getString(R.string.settings_chat_engine_summary));
        summary(directRow, getString(R.string.settings_direct_summary));
        summary(autoApply, getString(R.string.settings_auto_apply_summary));
        summary(reset, getString(R.string.settings_reset_summary));
        summary(share, getString(R.string.settings_share_summary));
        TextView resetTitle = reset.findViewById(R.id.setting_title);
        resetTitle.setTextColor(Ui.color(reset, com.google.android.material.R.attr.colorError));
        ((ImageView) reset.findViewById(R.id.setting_icon)).setImageTintList(android.content.res.ColorStateList.valueOf(Ui.color(reset, com.google.android.material.R.attr.colorError)));

        summary(protCharging, getString(R.string.settings_prot_charging_summary));
        summary(protScreen, getString(R.string.settings_prot_screen_summary));
        summary(protMetered, getString(R.string.settings_prot_metered_summary));
        protCharging.setOnClickListener(x -> GatewayActions.setProtections(requireContext(), rules().withCharging(!rules().requireCharging)));
        protScreen.setOnClickListener(x -> GatewayActions.setProtections(requireContext(), rules().withScreenOff(!rules().requireScreenOff)));
        protIdle.setOnClickListener(x -> { if (rules().requireScreenOff) GatewayActions.setProtections(requireContext(), rules().nextIdle()); });
        protThermal.setOnClickListener(x -> GatewayActions.setProtections(requireContext(), rules().nextThermal()));
        protMetered.setOnClickListener(x -> GatewayActions.setProtections(requireContext(), rules().withMetered(!rules().allowMetered)));
        protDefaults.setOnClickListener(x -> { GatewayActions.resetProtections(requireContext()); snack(getString(R.string.settings_saved)); });
        serve.setOnClickListener(x -> { if (last != null) GatewayActions.setServing(requireContext(), !last.servingEnabled); });
        keepAwake.setOnClickListener(x -> { if (editable()) GatewayActions.setConfig(requireContext(), "keepAwake", !last.keepAwake, whileShown(this::saved)); });
        // the owner's switch (a recipe cannot set chatEngine): loads the installed chat packages, or unloads them
        chatEngine.setOnClickListener(x -> { if (editable()) GatewayActions.setConfig(requireContext(), "chatEngine", !last.chatEngine, whileShown(this::saved)); });
        battery.setOnClickListener(x -> {
            Intent i = new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS);
            if (i.resolveActivity(requireContext().getPackageManager()) != null) startActivity(i);
        });
        directRow.setOnClickListener(x -> { if (editable()) GatewayActions.setConfig(requireContext(), "direct", !last.directEnabled, whileShown(this::saved)); });
        port.setOnClickListener(x -> { if (editable()) ConfirmDialog.editPort(this, last.directPort); });
        getChildFragmentManager().setFragmentResultListener(ConfirmDialog.PORT, getViewLifecycleOwner(),
                (k, b) -> GatewayActions.setConfig(requireContext(), "directPort", ConfirmDialog.value(b), whileShown(this::saved)));
        autoApply.setOnClickListener(x -> {
            if (!editable()) return;
            if (last.autoApply) GatewayActions.setAutoApply(requireContext(), false, whileShown(this::saved)); // off: no confirmation needed
            else ConfirmDialog.confirmAutoApply(this);
        });
        ConfirmDialog.onAutoApply(this, whileShown(this::saved));
        pairedWith.setOnClickListener(x -> { if (last != null && !last.paired) nav().openPair(); });
        // the fingerprint prompt again for every offered key (pending and ignored): trusting stays the person's decision
        offeredKeys.setOnClickListener(x -> {
            if (last != null && last.canAskHubForKeys) GatewayActions.askHubForPublisherKeys(requireContext(), whileShown(this::askedHub));
            else GatewayActions.reviewPublisherKeys(requireContext(), true);
        });
        reset.setOnClickListener(x -> ConfirmDialog.resetPairing(this));
        ConfirmDialog.onReset(this);
        share.setOnClickListener(x -> GatewayActions.diagnostics(requireContext(), whileShown(text -> {
            Intent send = new Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, text)
                    .putExtra(Intent.EXTRA_SUBJECT, getString(R.string.settings_share_subject, getString(R.string.brand_name)));
            startActivity(Intent.createChooser(send, getString(R.string.settings_share_chooser)));
        })));
        licences.setOnClickListener(x -> nav().openLicences());
        // "Version": checks the hub for an app update now (the automatic check runs at most once a day)
        version.setOnClickListener(x -> { checking = true; snack(getString(R.string.update_checking)); AppUpdater.get(requireContext()).check(); });
        AppUpdater.get(requireContext()).state().observe(getViewLifecycleOwner(), this::updateChecked);
        if (saved == null) serve.requestFocus();
    }

    private dev.kinherd.app.lifecycle.OwnerProtections.Rules rules() { return GatewayActions.protections(requireContext()); }

    private void bindProtections(UiState.ProtectionsCard p) {
        View card = (View) protSection.getParent();
        Ui.visible(card, p != null);
        int idx = ((ViewGroup) card.getParent()).indexOfChild(card);
        if (idx > 0) Ui.visible(((ViewGroup) card.getParent()).getChildAt(idx - 1), p != null); // the section header
        if (p == null) return;
        toggle(protCharging, p.requireCharging, true);
        Ui.visible(protCharging, p.hasBattery);
        toggle(protScreen, p.requireScreenOff, true);
        summary(protIdle, p.idleMinutes == 0 ? getString(R.string.settings_prot_idle_none) : getString(R.string.settings_prot_idle_value, p.idleMinutes));
        protIdle.setEnabled(p.requireScreenOff);
        protIdle.setAlpha(p.requireScreenOff ? 1f : 0.6f);
        summary(protThermal, p.pauseAtThermal == null ? getString(R.string.settings_prot_thermal_off)
                : getString(R.string.settings_prot_thermal_value, p.pauseAtThermal));
        toggle(protMetered, p.allowMetered, true);
    }

    private boolean editable() {
        if (last == null) return false;
        if (!last.canEditConfig) { snack(getString(R.string.settings_needs_pairing)); return false; }
        return true;
    }

    /** Asking the hub again from Settings: the prompts appear by themselves; say why when none does. */
    private void askedHub(dev.kinherd.app.pair.PublisherRecovery.Result r) {
        switch (r) {
            case OFFERED: break;
            case NONE_OFFERED: snack(getString(R.string.keys_ask_none)); break;
            case PENDING_APPROVAL: snack(getString(R.string.keys_ask_pending)); break;
            case OFFLINE: snack(getString(R.string.keys_ask_offline)); break;
            case REFUSED: snack(getString(R.string.keys_ask_refused)); break;
            default: snack(getString(R.string.keys_ask_skipped)); break;
        }
    }

    private void saved(String err) { snack(err == null ? getString(R.string.settings_saved) : getString(R.string.settings_failed, err)); }

    private boolean checking;

    /** The outcome of a check started from the Version row; an offer shows on the home screen's update card. */
    private void updateChecked(AppUpdater.State st) {
        if (!checking || st.phase == AppUpdater.Phase.CHECKING) return;
        checking = false;
        if (st.offer != null) snack(getString(R.string.update_found, st.offer.version));
        else if (st.noReleases) snack(getString(R.string.update_none_here));
        else snack(st.message == null ? getString(R.string.update_none) : getString(R.string.update_check_failed, st.message));
    }

    private void snack(String m) { if (getView() != null) Snackbar.make(getView(), m, Snackbar.LENGTH_LONG).show(); }

    private LinearLayout section(LinearLayout parent, int title) {
        LayoutInflater inf = LayoutInflater.from(requireContext());
        TextView h = (TextView) inf.inflate(R.layout.item_section_header, parent, false);
        h.setText(title);
        parent.addView(h);
        MaterialCardView card = new MaterialCardView(requireContext());
        card.setContentPadding(0, 0, 0, 0);
        LinearLayout box = new LinearLayout(requireContext());
        box.setOrientation(LinearLayout.VERTICAL);
        card.addView(box);
        parent.addView(card);
        return box;
    }

    private View row(LinearLayout box, int icon, int title, boolean toggle) {
        View r = LayoutInflater.from(requireContext()).inflate(R.layout.item_setting, box, false);
        ((ImageView) r.findViewById(R.id.setting_icon)).setImageResource(icon);
        ((TextView) r.findViewById(R.id.setting_title)).setText(title);
        Ui.visible(r.findViewById(R.id.setting_switch), toggle);
        box.addView(r);
        return r;
    }

    private static void summary(View row, CharSequence s) {
        TextView t = row.findViewById(R.id.setting_summary);
        t.setText(s);
        Ui.visible(t, s != null && s.length() > 0);
    }

    private static void toggle(View row, boolean on, boolean enabled) {
        MaterialSwitch sw = row.findViewById(R.id.setting_switch);
        sw.setChecked(on);
        sw.setEnabled(enabled);
        row.setAlpha(enabled ? 1f : 0.6f);
        // the row is the control: announce it as a switch with its state
        row.setAccessibilityDelegate(new View.AccessibilityDelegate() {
            @Override public void onInitializeAccessibilityNodeInfo(View host, android.view.accessibility.AccessibilityNodeInfo info) {
                super.onInitializeAccessibilityNodeInfo(host, info);
                info.setClassName(android.widget.Switch.class.getName());
                info.setCheckable(true);
                info.setChecked(on);
            }
        });
    }

    @Override protected void render(UiState s) {
        UiState.SettingsState st = s.settings;
        last = st;
        toggle(serve, st.servingEnabled, true);
        bindProtections(st.protections);
        toggle(keepAwake, st.keepAwake, st.canEditConfig);
        Ui.visible(keepAwake, st.hasBattery);
        toggle(chatEngine, st.chatEngine, st.canEditConfig);
        Ui.visible(chatEngine, st.chatEngineAvailable);
        Ui.visible(battery, st.hasBattery);
        summary(battery, getString(st.exempt ? R.string.settings_battery_exempt : R.string.settings_battery_restricted));
        toggle(directRow, st.directEnabled, st.canEditConfig);
        summary(port, String.valueOf(st.directPort));
        port.setEnabled(st.directEnabled);
        port.setAlpha(st.directEnabled ? 1f : 0.6f);
        toggle(autoApply, st.autoApply, st.canEditConfig);
        summary(pairedWith, st.paired ? (st.hubName != null ? st.hubName + (st.hubHost == null ? "" : getString(R.string.separator_dot) + st.hubHost) : st.hubHost)
                : getString(R.string.settings_not_paired));
        Ui.visible(offeredKeys, st.keysPending + st.keysIgnored > 0 || st.canAskHubForKeys);
        summary(offeredKeys, st.canAskHubForKeys ? getString(R.string.settings_offered_keys_ask)
                : Texts.offeredKeys(requireContext(), st.keysPending, st.keysIgnored));
        Ui.visible(reset, st.paired || st.canEditConfig);
        String v = st.appVersion + (st.runtime == null ? "" : getString(R.string.separator_dot) + Texts.runtime(requireContext(), st.runtime));
        summary(version, v + getString(R.string.separator_dot) + getString(R.string.settings_version_check));
    }
}
