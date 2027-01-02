// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Intent;
import android.content.res.ColorStateList;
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
import com.google.android.material.button.MaterialButton;
import com.google.android.material.card.MaterialCardView;
import com.google.android.material.chip.Chip;
import com.google.android.material.chip.ChipGroup;
import com.google.android.material.snackbar.Snackbar;

import java.util.ArrayList;
import java.util.List;

import dev.kinherd.app.update.AppUpdate;

import dev.kinherd.app.AppUpdater;
import dev.kinherd.app.BuildConfig;
import dev.kinherd.app.GatewayActions;
import dev.kinherd.app.R;

/**
 * (5) Dashboard: status banner, hub connection, models (tap / OK for details), recipes, direct LAN listener,
 * device facts, nearby gateways and start-up notes. Updates live from {@link GatewayMonitor}; views are reused
 * across updates so D-pad focus stays where it is.
 */
public final class HomeFragment extends BaseFragment {
    private View banner, update, offer, connection, protections, models, chat, recipes, direct, jobs, device, peers, notes;
    private final List<String> modelIds = new ArrayList<>();
    private final List<String> recipeIds = new ArrayList<>();

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.fragment_home, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        banner = v.findViewById(R.id.banner);
        update = v.findViewById(R.id.card_update);
        offer = v.findViewById(R.id.card_offer);
        connection = v.findViewById(R.id.card_connection);
        models = v.findViewById(R.id.card_models);
        recipes = v.findViewById(R.id.card_recipes);
        direct = v.findViewById(R.id.card_direct);
        chat = v.findViewById(R.id.card_chat);
        jobs = v.findViewById(R.id.card_jobs);
        protections = v.findViewById(R.id.card_protections);
        device = v.findViewById(R.id.card_device);
        peers = v.findViewById(R.id.card_peers);
        notes = v.findViewById(R.id.card_notes);
        modelIds.clear();
        recipeIds.clear();
        super.onViewCreated(v, saved);
        MaterialToolbar tb = v.findViewById(R.id.toolbar);
        tb.setOnMenuItemClickListener(i -> { if (i.getItemId() == R.id.action_settings) { nav().openSettings(); return true; } return false; });
        Ui.card(offer, R.drawable.ic_neurology, "");
        offer.findViewById(R.id.card_title).setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);
        Ui.action(offer, R.id.action_primary, R.layout.button_tonal, getString(R.string.offer_get), 0, null); // first, also when it shows later than "Not now"
        Ui.hideAction(offer, R.id.action_primary);
        Ui.card(connection, R.drawable.ic_hub, getString(R.string.card_connection));
        Ui.card(models, R.drawable.ic_neurology, getString(R.string.section_models));
        // Models are a section of their own cards, not cards inside a card.
        MaterialCardView mc = (MaterialCardView) models;
        mc.setCardBackgroundColor(android.graphics.Color.TRANSPARENT);
        mc.setStrokeWidth(0);
        mc.setContentPadding(0, mc.getContentPaddingTop(), 0, 0);
        Ui.card(recipes, R.drawable.ic_tune, getString(R.string.card_recipes));
        Ui.card(direct, R.drawable.ic_lan, getString(R.string.card_direct));
        Ui.card(chat, R.drawable.ic_psychology, getString(R.string.card_chat));
        Ui.card(jobs, R.drawable.ic_schedule, getString(R.string.card_jobs));
        Ui.card(protections, R.drawable.ic_shield, getString(R.string.card_protections));
        protections.setOnClickListener(x -> nav().openSettings());
        Ui.card(device, R.drawable.ic_smartphone, getString(R.string.card_device));
        Ui.card(peers, R.drawable.ic_router, getString(R.string.card_peers));
        Ui.card(notes, R.drawable.ic_info, getString(R.string.card_notes));
        Ui.card(update, R.drawable.ic_sync, "");
        Ui.visible(update, false);
        AppUpdater.get(requireContext()).state().observe(getViewLifecycleOwner(), this::bindUpdate);
        ConfirmDialog.onReset(this);
        ConfirmDialog.onAutoApply(this, whileShown(err -> snack(err == null ? getString(R.string.recipes_auto_enabled) : getString(R.string.settings_failed, err))));
        MarketRepository.get().observe(getViewLifecycleOwner(), m -> {
            refreshDone();
            if (last == null || getView() == null) return;
            bindModels(last); // price chips
            bindChat(last.chat); // who can use them
        });
    }

    @Override protected boolean pullToRefresh() { return true; }

    private UiState last;

    @Override protected void render(UiState s) {
        last = s;
        bindBanner(s);
        bindOffer(s);
        bindConnection(s.connection);
        bindModels(s);
        bindChat(s.chat);
        bindRecipes(s);
        bindProtections(s.protections);
        bindDirect(s.direct);
        bindJobs(s);
        bindDevice(s.device);
        bindPeers(s);
        bindNotes(s);
    }

    private void bindBanner(UiState s) {
        int[] c = Ui.toneColors(banner, s.tone);
        ((MaterialCardView) banner).setCardBackgroundColor(c[0]);
        TextView title = banner.findViewById(R.id.banner_title), detail = banner.findViewById(R.id.banner_detail);
        String t = Texts.bannerTitle(requireContext(), s);
        if (!t.contentEquals(title.getText())) title.setText(t); // a live region: set again, it would be read out again
        title.setTextColor(c[1]);
        String d = Texts.bannerDetail(requireContext(), s);
        detail.setText(d);
        detail.setTextColor(c[1]);
        Ui.visible(detail, d != null && !d.isEmpty());
        ImageView icon = banner.findViewById(R.id.banner_icon);
        icon.setImageResource(Texts.bannerIcon(s.banner));
        icon.setImageTintList(ColorStateList.valueOf(c[1]));
        View progress = banner.findViewById(R.id.banner_progress);
        boolean busy = s.tone == UiState.Tone.BUSY || s.banner == UiState.Banner.RECONNECTING;
        Ui.visible(progress, busy);
        Ui.visible(icon, !busy || s.banner == UiState.Banner.RECONNECTING);
        MaterialButton action = banner.findViewById(R.id.banner_action);
        if (s.banner == UiState.Banner.PAUSED) {
            action.setText(R.string.home_resume);
            action.setIconResource(R.drawable.ic_play_circle);
            action.setOnClickListener(x -> GatewayActions.setServing(requireContext(), true));
            action.setVisibility(View.VISIBLE);
        } else if (s.banner == UiState.Banner.TOKEN_REJECTED) {
            action.setText(R.string.home_reset_pairing);
            action.setIconResource(R.drawable.ic_restart_alt);
            action.setOnClickListener(x -> ConfirmDialog.resetPairing(this));
            action.setVisibility(View.VISIBLE);
        } else {
            action.setVisibility(View.GONE);
        }
        banner.setContentDescription(Texts.bannerDescription(requireContext(), s));
    }

    /** The model question after a pairing, with the same Apply as the Recipes card. */
    private void bindOffer(UiState s) {
        ModelOffer o = s.offer;
        Ui.visible(offer, o != null);
        if (o == null) return;
        boolean none = o.kind == ModelOffer.Kind.NONE_YET;
        TextView title = offer.findViewById(R.id.card_title);
        String t = getString(none ? R.string.offer_none_title : R.string.offer_title);
        if (!t.contentEquals(title.getText())) title.setText(t); // a live region: set again, it would be read out again
        Ui.cardBody(offer, Texts.offerBody(requireContext(), o));
        Ui.Rows rows = new Ui.Rows(offer);
        for (String p : o.prerequisites) rows.line(getString(R.string.recipe_prerequisite, p));
        if (!none) for (String r : Texts.offerRules(requireContext(), s.protections)) rows.line(r);
        rows.done();
        if (o.kind == ModelOffer.Kind.READY) {
            Ui.action(offer, R.id.action_primary, R.layout.button_tonal, getString(R.string.offer_get), 0,
                    x -> GatewayActions.getOfferedModel(requireContext(), o.recipeId))
                    .setContentDescription(getString(R.string.offer_get_description, o.names()));
        } else Ui.hideAction(offer, R.id.action_primary);
        Ui.action(offer, R.id.action_secondary, R.layout.button_text, getString(none ? R.string.action_ok : R.string.offer_not_now), 0,
                x -> GatewayActions.declineOfferedModel(requireContext()));
    }

    private void bindConnection(UiState.Connection k) {
        Ui.visible(connection, k != null);
        if (k == null) return;
        Ui.chip(Ui.cardChip(connection), Texts.linkState(requireContext(), k), Texts.linkTone(k.state), 0);
        String problem = Texts.linkProblem(requireContext(), k.problem);
        String jobs = getString(R.string.jobs_summary, Formatters.count(k.served), Formatters.count(k.failed))
                + (k.inFlight > 0 ? getString(R.string.separator_dot) + getString(R.string.jobs_in_flight, k.inFlight) : "");
        new Ui.Rows(connection)
                .add(getString(R.string.row_hub), k.hubName)
                .add(getString(R.string.row_address), k.hubHost)
                .add(getString(R.string.row_node_name), k.nodeName)
                .add(getString(R.string.row_connected_for), k.state == UiState.LinkState.CONNECTED && k.connectedMinutes > 0 ? Formatters.duration(k.connectedMinutes * 60) : null)
                .add(getString(R.string.row_jobs), jobs)
                .add(getString(R.string.row_problem), problem)
                .done();
    }

    private void bindModels(UiState s) {
        LinearLayout box = models.findViewById(R.id.card_rows);
        List<String> ids = new ArrayList<>();
        for (UiState.ModelRow m : s.models) ids.add(m.id);
        if (!ids.equals(modelIds)) { // rebuild only when the set changes (keeps focus on updates)
            modelIds.clear();
            modelIds.addAll(ids);
            box.removeAllViews();
            for (UiState.ModelRow m : s.models) {
                View row = LayoutInflater.from(requireContext()).inflate(R.layout.item_model, box, false);
                String id = m.id;
                row.setOnClickListener(x -> nav().openModel(id));
                Ui.focusable(row);
                box.addView(row);
            }
        }
        box.setVisibility(View.VISIBLE);
        for (int i = 0; i < s.models.size(); i++) bindModel(box.getChildAt(i), s.models.get(i));
        if (s.models.isEmpty()) {
            boolean running = s.banner != UiState.Banner.PAUSED && s.banner != UiState.Banner.STARTING && s.banner != UiState.Banner.START_FAILED;
            Ui.cardBody(models, running && GatewayPresenter.onlyChatModels(s) ? getString(R.string.models_only_chat)
                    : running ? getString(R.string.models_empty_title) + "\n"
                    + getString(GatewayPresenter.chooseRecipes(s) ? R.string.models_empty_choose : R.string.models_empty_body)
                    : getString(R.string.models_not_running));
        } else {
            Ui.cardBody(models, null);
        }
    }

    private void bindModel(View row, UiState.ModelRow m) {
        ((TextView) row.findViewById(R.id.model_title)).setText(m.title);
        StringBuilder sub = new StringBuilder(getString(R.string.model_version, m.version));
        String dot = getString(R.string.separator_dot);
        sub.append(dot).append(m.p50 != null ? getString(R.string.model_p50, m.p50) : getString(R.string.model_no_latency));
        sub.append(dot).append(getString(R.string.model_jobs, Formatters.count(m.jobs)));
        ((TextView) row.findViewById(R.id.model_subtitle)).setText(sub);
        ChipGroup chips = row.findViewById(R.id.model_chips);
        while (chips.getChildCount() < 4) chips.addView(Ui.newChip(chips));
        Ui.chip((Chip) chips.getChildAt(0), Texts.modelState(requireContext(), m.state), Texts.modelTone(m.state),
                m.state == UiState.ModelState.ERROR ? R.drawable.ic_error : 0);
        String accel = Texts.accelerator(requireContext(), m.accelerator);
        Chip a = (Chip) chips.getChildAt(1);
        if (accel != null) Ui.chip(a, accel, UiState.Tone.INFO, R.drawable.ic_memory); else a.setVisibility(View.GONE);
        String price = bindPriceChips((Chip) chips.getChildAt(2), (Chip) chips.getChildAt(3),
                Market.card(MarketRepository.get().getValue(), m.id, System.currentTimeMillis()));
        row.setContentDescription(getString(R.string.model_open, m.title) + ". " + Texts.modelState(requireContext(), m.state)
                + (accel == null ? "" : ", " + accel) + (price == null ? "" : ", " + price) + ". " + sub);
    }

    /**
     * The model row's compact marketplace chips: "12 credits" (+ "+0.31 today" when it earned today), "Private"
     * or "Paused". Two short chips rather than one long one, so they wrap instead of being cut at large font sizes.
     * Returns their text (for the row's description) or null.
     */
    private String bindPriceChips(Chip chip, Chip earned, Market.Card c) {
        Market.Chip k = Market.chip(c);
        earned.setVisibility(View.GONE);
        if (k == Market.Chip.NONE) { chip.setVisibility(View.GONE); return null; }
        String text;
        if (k == Market.Chip.PAUSED) text = getString(R.string.market_chip_paused);
        else if (k == Market.Chip.PRIVATE) text = getString(R.string.market_chip_private);
        else { Market.Text p = c.shortPrice(); text = getString(p.id, p.args); }
        Ui.chip(chip, text, k == Market.Chip.MARKET ? UiState.Tone.GOOD : k == Market.Chip.PAUSED ? UiState.Tone.WARN : UiState.Tone.NEUTRAL,
                k == Market.Chip.MARKET ? R.drawable.ic_payments : k == Market.Chip.PAUSED ? R.drawable.ic_pause_circle : R.drawable.ic_lock);
        if (c.today.net > 0) {
            String e = getString(R.string.market_chip_earned_today, Market.amount(c.today.net));
            Ui.chip(earned, e, UiState.Tone.GOOD, 0);
            text += ", " + e;
        }
        return text;
    }

    private void bindRecipes(UiState s) {
        Ui.visible(recipes, s.recipesVisible);
        if (!s.recipesVisible) return;
        LinearLayout box = recipes.findViewById(R.id.card_rows);
        List<String> ids = new ArrayList<>();
        for (UiState.RecipeRow r : s.recipes) ids.add(r.id);
        if (!ids.equals(recipeIds)) {
            recipeIds.clear();
            recipeIds.addAll(ids);
            box.removeAllViews();
            for (UiState.RecipeRow r : s.recipes) box.addView(LayoutInflater.from(requireContext()).inflate(R.layout.item_recipe, box, false));
        }
        box.setVisibility(s.recipes.isEmpty() ? View.GONE : View.VISIBLE);
        for (int i = 0; i < s.recipes.size(); i++) bindRecipe(box.getChildAt(i), s.recipes.get(i));
        StringBuilder body = new StringBuilder();
        int keys = s.settings.keysPending; // nothing signed is accepted until a publisher key is trusted
        if (keys > 0) body.append(getResources().getQuantityString(R.plurals.keys_waiting, keys, keys)).append('\n');
        boolean choose = GatewayPresenter.chooseRecipes(s); // automatic recipes off (a first pairing): the owner chooses
        Chip chip = Ui.cardChip(recipes);
        if (choose) {
            body.append(getString(R.string.recipes_choose_title)).append('\n')
                    .append(getString(s.recipes.isEmpty() ? R.string.recipes_choose_none : R.string.recipes_choose_body));
            if (chip != null) Ui.chip(chip, getString(R.string.recipes_choose_chip), UiState.Tone.WARN, 0);
        } else {
            body.append(s.recipes.isEmpty() ? getString(R.string.recipes_empty) : getString(R.string.recipes_explainer));
            if (chip != null) chip.setVisibility(View.GONE);
        }
        if (s.otherRecipes > 0) body.append('\n').append(getString(R.string.recipes_other, s.otherRecipes));
        if (s.recipeError != null) body.append('\n').append(s.recipeError);
        Ui.cardBody(recipes, body);
        if (s.showEnableAutoApply) Ui.action(recipes, R.id.action_primary, R.layout.button_tonal, getString(R.string.recipes_enable_auto), R.drawable.ic_bolt,
                x -> ConfirmDialog.confirmAutoApply(this));
        else Ui.hideAction(recipes, R.id.action_primary);
        Ui.action(recipes, R.id.action_secondary, R.layout.button_text, getString(R.string.recipes_check), R.drawable.ic_refresh,
                x -> GatewayActions.refreshRecipes(requireContext()));
        keysAction(recipes, keys);
    }

    /** "Review publisher keys": opens the fingerprint prompt again for each pending key (never trusts by itself). */
    private void keysAction(View card, int pending) {
        if (pending > 0) Ui.action(card, R.id.action_tertiary, R.layout.button_tonal, getString(R.string.keys_review), R.drawable.ic_key,
                x -> GatewayActions.reviewPublisherKeys(requireContext(), false));
        else Ui.hideAction(card, R.id.action_tertiary);
    }

    private void bindRecipe(View row, UiState.RecipeRow r) {
        ((TextView) row.findViewById(R.id.recipe_title)).setText(r.title);
        ((TextView) row.findViewById(R.id.recipe_subtitle)).setText(r.author == null || r.author.isEmpty()
                ? getString(R.string.recipe_version, r.version) : getString(R.string.recipe_by, r.version, r.author));
        Ui.chip(row.findViewById(R.id.recipe_chip), Texts.recipeChip(requireContext(), r.chip), Texts.recipeTone(r.chip),
                r.chip == UiState.RecipeChip.APPLIED ? R.drawable.ic_check_circle : 0);
        StringBuilder d = new StringBuilder();
        String plain = Texts.recipeProblem(requireContext(), r);
        if (plain != null) d.append(plain);
        if (r.detail != null) d.append(d.length() == 0 ? "" : "\n").append(plain == null ? r.detail : getString(R.string.details_prefix, r.detail));
        for (String p : r.prerequisites) d.append(d.length() == 0 ? "" : "\n").append(getString(R.string.recipe_prerequisite, p));
        for (String k : r.knownIssues) d.append(d.length() == 0 ? "" : "\n").append(getString(R.string.recipe_known_issue, k));
        TextView dt = row.findViewById(R.id.recipe_detail);
        dt.setText(d);
        Ui.visible(dt, d.length() > 0);
        MaterialButton apply = row.findViewById(R.id.recipe_apply);
        Ui.visible(apply, r.canApply);
        apply.setContentDescription(getString(R.string.recipe_apply_description, r.title));
        String id = r.id;
        apply.setOnClickListener(x -> GatewayActions.applyRecipe(requireContext(), id));
    }

    private void bindProtections(UiState.ProtectionsCard p) {
        Ui.visible(protections, p != null);
        if (p == null) return;
        Ui.chip(Ui.cardChip(protections), getString(p.serving ? R.string.protections_serving : R.string.protections_paused),
                p.serving ? UiState.Tone.GOOD : UiState.Tone.WARN, 0);
        Ui.cardBody(protections, p.serving ? null : getString(R.string.protections_explainer));
        new Ui.Rows(protections)
                .add(getString(R.string.row_paused_because), p.serving ? null : Texts.pauseReasons(requireContext(), p))
                .add(getString(R.string.row_resumes_in), !p.serving && p.resumeMinutes > 0 ? Formatters.duration(p.resumeMinutes * 60) : null)
                .add(getString(R.string.row_rules), Texts.protectionRules(requireContext(), p))
                .done();
    }

    /** Chat models (llama.cpp, phone build): each model's state, context, last tok/s and who can use it, and the on-device endpoint. */
    private void bindChat(UiState.ChatCard k) {
        Ui.visible(chat, k != null);
        if (k == null) return;
        boolean loaded = false;
        for (UiState.ChatRow r : k.rows) loaded |= r.state == UiState.ChatState.LOADED;
        Ui.chip(Ui.cardChip(chat), getString(k.engineOn ? R.string.value_on : R.string.value_off),
                !k.engineOn ? UiState.Tone.NEUTRAL : loaded && k.endpoint != UiState.EndpointState.PORT_IN_USE ? UiState.Tone.GOOD : UiState.Tone.WARN, 0);
        Ui.cardBody(chat, k.engineOn ? null : getString(R.string.chat_explainer_off));
        Ui.Rows rows = new Ui.Rows(chat);
        for (UiState.ChatRow r : k.rows) {
            Market.Text users = !k.engineOn ? null : Market.chatUsers(r.signed, Market.card(MarketRepository.get().getValue(), r.id, System.currentTimeMillis()));
            rows.add(r.id, Texts.chatRow(requireContext(), r))
                    .add(getString(R.string.market_row_visibility), users == null ? null : getString(users.id, users.args));
        }
        rows.add(getString(R.string.row_chat_endpoint), Texts.chatEndpoint(requireContext(), k)).done();
    }

    private void bindDirect(UiState.DirectCard d) {
        Ui.visible(direct, d != null);
        if (d == null) return;
        Ui.chip(Ui.cardChip(direct), getString(d.enabled ? R.string.value_on : R.string.value_off),
                d.enabled && d.serving ? UiState.Tone.GOOD : UiState.Tone.NEUTRAL, 0);
        String state = !d.enabled ? getString(R.string.direct_disabled) : d.serving ? getString(R.string.direct_serving)
                : d.error != null ? Texts.directError(requireContext(), d.error) : getString(R.string.direct_idle);
        Ui.cardBody(direct, d.enabled ? null : getString(R.string.direct_explainer));
        new Ui.Rows(direct)
                .add(getString(R.string.row_status), state)
                .add(getString(R.string.row_endpoint), d.serving ? d.endpoint : null)
                .add(getString(R.string.row_port), d.enabled && !d.serving ? String.valueOf(d.port) : null)
                .add(getString(R.string.row_ticket_keys), d.enabled ? d.ticketKeys == 0 ? getString(R.string.direct_no_keys) : String.valueOf(d.ticketKeys) : null)
                .add(getString(R.string.row_direct_jobs), d.enabled && d.counted ? directJobs(d) : null)
                .done();
    }

    /** Recent jobs with "Local ✓ / Not on your network" each (docs/SERVER.md, "Local only and the path indicator"). */
    private void bindJobs(UiState s) {
        Ui.visible(jobs, !s.jobs.isEmpty());
        if (s.jobs.isEmpty()) return;
        int cloud = 0;
        for (UiState.JobRow j : s.jobs) if (j.path == UiState.JobPath.CLOUD) cloud++;
        UiState.JobPath all = GatewayPresenter.overall(s.jobs);
        if (all == UiState.JobPath.UNKNOWN) Ui.visible(Ui.cardChip(jobs), false); // each row says what is known
        else Ui.chip(Ui.cardChip(jobs), all == UiState.JobPath.LOCAL ? getString(R.string.jobs_all_local) : getString(R.string.jobs_some_cloud, cloud),
                all == UiState.JobPath.LOCAL ? UiState.Tone.GOOD : UiState.Tone.WARN, 0);
        Ui.cardBody(jobs, getString(R.string.jobs_explainer));
        java.text.DateFormat time = android.text.format.DateFormat.getTimeFormat(requireContext());
        Ui.Rows rows = new Ui.Rows(jobs);
        String dot = getString(R.string.separator_dot);
        for (UiState.JobRow j : s.jobs) {
            String where = getString(j.path == UiState.JobPath.LOCAL ? R.string.job_local : j.path == UiState.JobPath.CLOUD ? R.string.job_cloud
                    : R.string.job_unknown);
            String value = where + (j.detail == null ? "" : dot + j.detail)
                    + dot + (j.ok ? Formatters.latency(j.ms) : getString(R.string.job_failed, j.status));
            rows.add((j.model == null ? "?" : j.model) + dot + time.format(new java.util.Date(j.atMs)), value);
        }
        rows.done();
    }

    /** "12 direct (1%) · 1.3k via hub" since start; without a hub link just the direct count. */
    private String directJobs(UiState.DirectCard d) {
        if (d.relayed < 0) return getString(R.string.direct_jobs_only, Formatters.count(d.served));
        String share = Formatters.share(d.served, d.served + d.relayed);
        return share == null ? getString(R.string.direct_jobs_none)
                : getString(R.string.direct_jobs_split, Formatters.count(d.served), share, Formatters.count(d.relayed));
    }

    private void bindDevice(UiState.DeviceCard d) {
        ((ImageView) device.findViewById(R.id.card_icon)).setImageResource(d.television ? R.drawable.ic_tv : R.drawable.ic_smartphone);
        ((TextView) device.findViewById(R.id.card_title)).setText(d.title == null || d.title.isEmpty() ? getString(R.string.card_device) : d.title);
        String battery = !d.hasBattery ? getString(R.string.battery_none)
                : getString(d.charging ? R.string.battery_charging : R.string.battery_discharging, d.batteryPct);
        new Ui.Rows(device)
                .add(getString(R.string.row_chip), d.soc)
                .add(getString(R.string.row_memory), d.ram)
                .add(getString(R.string.row_battery), battery)
                .add(getString(R.string.row_system), d.os)
                .add(getString(R.string.row_runtime), Texts.runtime(requireContext(), d.runtime))
                .done();
        Intent i = new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS);
        boolean canOpen = i.resolveActivity(requireContext().getPackageManager()) != null;
        if (d.suggestExemption && canOpen) {
            Ui.cardBody(device, getString(R.string.keep_awake_hint, getString(R.string.brand_name)));
            Ui.action(device, R.id.action_primary, R.layout.button_tonal, getString(R.string.keep_awake_button), R.drawable.ic_battery_full,
                    x -> startActivity(i));
        } else {
            Ui.cardBody(device, null);
            Ui.hideAction(device, R.id.action_primary);
        }
    }

    private void bindPeers(UiState s) {
        Ui.visible(peers, !s.peers.isEmpty());
        Ui.Rows rows = new Ui.Rows(peers);
        for (UiState.PeerRow p : s.peers)
            rows.add(p.name, Formatters.host(p.url) + getString(R.string.separator_dot)
                    + getString(p.discovered ? R.string.peer_discovered : p.up ? R.string.peer_up : R.string.peer_down));
        rows.done();
    }

    private void bindNotes(UiState s) {
        int keys = s.recipesVisible ? 0 : s.settings.keysPending; // the Recipes card says it when it is shown
        Ui.visible(notes, !s.notes.isEmpty() || keys > 0);
        Ui.Rows rows = new Ui.Rows(notes);
        if (keys > 0) rows.line("• " + getResources().getQuantityString(R.plurals.keys_waiting, keys, keys));
        for (String n : s.notes) rows.line("• " + n);
        rows.done();
        keysAction(notes, keys);
    }

    /** "Update available" from the hub (AppUpdater): version, notes, size, signer; the user starts the install. */
    private void bindUpdate(AppUpdater.State st) {
        if (update == null || st == null) return;
        AppUpdate.Offer o = st.offer;
        boolean show = o != null && st.phase != AppUpdater.Phase.IDLE && st.phase != AppUpdater.Phase.CHECKING;
        Ui.visible(update, show);
        if (!show) return;
        ((TextView) update.findViewById(R.id.card_title)).setText(getString(R.string.update_title, o.version));
        Ui.cardBody(update, o.notes);
        Ui.Rows rows = new Ui.Rows(update);
        rows.add(getString(R.string.update_size), String.format(java.util.Locale.ROOT, "%.1f MB", o.size / 1048576.0))
                .add(getString(R.string.update_signed), o.keyId)
                .add(getString(R.string.update_from), BuildConfig.VERSION_NAME + " (" + BuildConfig.VERSION_CODE + ") → " + o.versionCode);
        switch (st.phase) {
            case DOWNLOADING:
                rows.line(getString(R.string.update_downloading, (int) (st.done >> 20), (int) Math.max(1, o.size >> 20)));
                break;
            case INSTALLING:
                rows.line(getString(R.string.update_verifying));
                break;
            case NEEDS_PERMISSION:
                rows.line(getString(R.string.update_permission));
                break;
            case ERROR:
                rows.line(getString(R.string.update_failed, st.message));
                break;
            default:
                rows.line(getString(R.string.update_note));
        }
        rows.done();
        boolean busy = st.phase == AppUpdater.Phase.DOWNLOADING || st.phase == AppUpdater.Phase.INSTALLING;
        if (busy) Ui.hideAction(update, R.id.action_primary);
        else Ui.action(update, R.id.action_primary, R.layout.button_tonal,
                getString(st.phase == AppUpdater.Phase.NEEDS_PERMISSION ? R.string.update_permission_button
                        : st.phase == AppUpdater.Phase.ERROR ? R.string.update_retry : R.string.update_install),
                R.drawable.ic_sync, x -> AppUpdater.get(requireContext()).install(requireActivity()));
    }

    private void snack(String msg) {
        if (getView() != null) Snackbar.make(getView(), msg, Snackbar.LENGTH_SHORT).show();
    }
}
