// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Bundle;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.widget.LinearLayout;
import android.widget.TextView;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;

import com.google.android.material.appbar.MaterialToolbar;
import com.google.android.material.snackbar.Snackbar;

import dev.kinherd.app.R;

/**
 * (6) One model: state and accelerator, measured latency, signature and package hash, recipe settings, known
 * issues from the recipes, and what the hub holds for it: whether this device takes jobs for it and, on a hub with a
 * marketplace, its listing (price, visibility, today's sales).
 */
public final class ModelDetailFragment extends BaseFragment {
    private static final String ID = "modelId";
    private View header, problem, perf, integrity, tweaks, issues, market, missing;
    /** The model's display name while it exists (null: not installed, no card about its jobs). */
    private String title;

    public static ModelDetailFragment of(String modelId) {
        ModelDetailFragment f = new ModelDetailFragment();
        Bundle a = new Bundle();
        a.putString(ID, modelId);
        f.setArguments(a);
        return f;
    }

    @Override public View onCreateView(@NonNull LayoutInflater inf, @Nullable ViewGroup parent, @Nullable Bundle saved) {
        return inf.inflate(R.layout.view_screen, parent, false);
    }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        LinearLayout content = v.findViewById(R.id.content);
        LinearLayout[] col = Columns.split(content, tv());
        LayoutInflater inf = LayoutInflater.from(requireContext());
        header = add(inf, col[0], R.layout.card_rows);
        problem = add(inf, col[0], R.layout.view_problem);
        // Jobs and marketplace: right under the model on phones, top of the second column on TV.
        market = add(inf, tv() ? col[1] : col[0], R.layout.card_rows);
        perf = add(inf, col[0], R.layout.card_rows);
        integrity = add(inf, col[0], R.layout.card_rows);
        tweaks = add(inf, col[1], R.layout.card_rows);
        issues = add(inf, col[1], R.layout.card_rows);
        missing = add(inf, col[0], R.layout.card_rows);
        super.onViewCreated(v, saved);
        MaterialToolbar tb = v.findViewById(R.id.toolbar);
        tb.setNavigationIcon(R.drawable.ic_arrow_back);
        tb.setNavigationOnClickListener(x -> nav().back());
        Ui.card(perf, R.drawable.ic_speed, getString(R.string.section_performance));
        Ui.card(integrity, R.drawable.ic_verified_user, getString(R.string.section_integrity));
        Ui.card(tweaks, R.drawable.ic_tune, getString(R.string.section_tweaks));
        Ui.card(issues, R.drawable.ic_bug_report, getString(R.string.section_known_issues));
        market.setVisibility(View.GONE);
        MarketRepository.get().observe(getViewLifecycleOwner(), st -> { if (getView() != null) { renderMarket(); refreshDone(); } });
        getChildFragmentManager().setFragmentResultListener(PriceDialog.RESULT, getViewLifecycleOwner(), (k, b) -> saved(b.getString(PriceDialog.ERROR)));
        Ui.card(missing, R.drawable.ic_info, getString(R.string.model_detail_missing_title));
        Ui.cardBody(missing, getString(R.string.model_detail_missing_body));
        // Cards are read-only; make them focusable on TV so the D-pad can scroll through all of them.
        if (tv()) for (View c : new View[]{header, perf, integrity, tweaks, issues}) { c.setFocusable(true); Ui.focusable(c); }
    }

    @Override protected boolean pullToRefresh() { return true; }

    /** The outcome of a change on the hub: null, "FORBIDDEN" or the hub's reason. */
    private void saved(String err) {
        Snackbar.make(requireView(), err == null ? getString(R.string.market_saved) : "FORBIDDEN".equals(err)
                ? getString(R.string.market_save_forbidden) : getString(R.string.settings_failed, err), Snackbar.LENGTH_LONG).show();
    }

    /**
     * The card about this device × model on the hub, from {@link MarketRepository}: on / off on a hub without a
     * marketplace, else the listing and today's sales.
     */
    private void renderMarket() {
        String id = requireArguments().getString(ID);
        Market.State st = MarketRepository.get().getValue();
        Market.Card c = Market.card(st, id, System.currentTimeMillis());
        boolean show = title != null && c.kind != Market.Card.Kind.HIDDEN;
        Ui.visible(market, show);
        if (!show) return;
        String dashboard = c.hubBase == null ? null : c.hubBase + "/admin";
        Ui.card(market, c.marketplace ? R.drawable.ic_payments : R.drawable.ic_play_circle,
                getString(c.marketplace ? R.string.section_marketplace : R.string.section_model_jobs));
        Ui.Rows rows = new Ui.Rows(market);
        CharSequence body = null;
        String stale = !c.stale ? null : c.ageMinutes > 0 ? getString(R.string.market_stale, Formatters.duration(c.ageMinutes * 60)) : getString(R.string.market_stale_now);
        Ui.hideAction(market, R.id.action_primary);
        switch (c.kind) {
            case LOADING:
                Ui.cardChip(market).setVisibility(View.GONE);
                body = getString(R.string.market_loading);
                break;
            case FORBIDDEN:
                Ui.cardChip(market).setVisibility(View.GONE);
                body = getString(R.string.market_forbidden, dashboard);
                break;
            case UNAVAILABLE:
                boolean offline = st != null && st.status == Market.Status.OFFLINE;
                if (offline) Ui.chip(Ui.cardChip(market), getString(R.string.market_chip_offline), UiState.Tone.NEUTRAL, R.drawable.ic_cloud_off);
                else Ui.cardChip(market).setVisibility(View.GONE);
                body = getString(offline ? R.string.market_offline : R.string.market_unavailable);
                break;
            case SWITCH: {
                boolean on = c.listing.enabled;
                Ui.chip(Ui.cardChip(market), getString(on ? R.string.value_on : R.string.value_off), on ? UiState.Tone.GOOD : UiState.Tone.WARN,
                        on ? 0 : R.drawable.ic_pause_circle);
                body = stale != null ? stale : getString(on ? R.string.model_jobs_on : R.string.market_paused_body);
                Ui.action(market, R.id.action_primary, R.layout.button_tonal, getString(on ? R.string.model_jobs_turn_off : R.string.model_jobs_turn_on),
                        on ? R.drawable.ic_pause_circle : R.drawable.ic_play_circle,
                        x -> MarketRepository.get().update(id, -1, null, !on, whileShown(this::saved)));
                break;
            }
            default: { // LISTED
                Market.Listing l = c.listing;
                Market.Chip k = Market.chip(c);
                Ui.chip(Ui.cardChip(market), getString(k == Market.Chip.PAUSED ? R.string.market_chip_paused
                                : k == Market.Chip.MARKET ? R.string.market_chip_market : R.string.market_chip_private),
                        k == Market.Chip.PAUSED ? UiState.Tone.WARN : k == Market.Chip.MARKET ? UiState.Tone.GOOD : UiState.Tone.NEUTRAL,
                        k == Market.Chip.MARKET ? R.drawable.ic_payments : k == Market.Chip.PAUSED ? R.drawable.ic_pause_circle : R.drawable.ic_lock);
                String price = c.free() ? getString(R.string.market_free) : getString(R.string.market_price_value, Market.amount(l.price))
                        + (l.perSecond > 0 ? "\n" + getString(R.string.market_price_per_second, Market.amount(l.perSecond)) : "");
                String fee = Market.percent(st == null ? 0 : st.feePercent);
                rows.add(getString(R.string.market_row_price), price)
                        .add(getString(R.string.market_row_visibility), getString(l.market() ? R.string.market_visibility_market : R.string.market_visibility_private))
                        .add(getString(R.string.market_row_sold_today), l.market() || c.today.requests > 0 ? c.today.unverified > 0
                                ? getString(R.string.market_sold_unverified, Formatters.count(c.today.requests), Formatters.count(c.today.unverified))
                                : getString(R.string.market_sold, Formatters.count(c.today.requests)) : null)
                        .add(getString(R.string.market_row_earned_today), l.market() || c.today.net > 0 ? getString(R.string.market_earned, Market.amount(c.today.net), fee) : null)
                        .add(getString(R.string.market_row_suggested), l.suggested > 0 ? getString(R.string.market_suggested_range,
                                Market.amount(l.suggested), Market.amount(Math.max(0, l.low)), Market.amount(Math.max(0, l.high))) : null);
                body = stale != null ? stale : !l.enabled ? getString(R.string.market_paused_body) : l.market() ? null : getString(R.string.market_private_body);
                Ui.action(market, R.id.action_primary, R.layout.button_tonal, getString(R.string.market_edit), R.drawable.ic_payments,
                        x -> PriceDialog.show(this, id, title, l, st == null ? 0 : st.feePercent));
            }
        }
        rows.done();
        Ui.cardBody(market, body);
        if (tv()) Ui.action(market, R.id.action_secondary, R.layout.button_text, getString(R.string.market_refresh), R.drawable.ic_refresh,
                x -> MarketRepository.get().refresh(true));
        else if (c.kind == Market.Card.Kind.SWITCH) Ui.hideAction(market, R.id.action_secondary);
        else if (dashboard != null) Ui.action(market, R.id.action_secondary, R.layout.button_text, getString(R.string.market_open_dashboard),
                R.drawable.ic_share, x -> openDashboard(dashboard));
    }

    private void openDashboard(String url) {
        android.content.Intent i = new android.content.Intent(android.content.Intent.ACTION_VIEW, android.net.Uri.parse(url));
        try { startActivity(i); }
        catch (android.content.ActivityNotFoundException e) { Snackbar.make(requireView(), getString(R.string.market_dashboard_hint, url), Snackbar.LENGTH_LONG).show(); }
    }

    private static View add(LayoutInflater inf, ViewGroup parent, int layout) {
        View v = inf.inflate(layout, parent, false);
        parent.addView(v);
        return v;
    }

    @Override protected void render(UiState s) {
        UiState.ModelRow m = s.model(requireArguments().getString(ID));
        MaterialToolbar tb = requireView().findViewById(R.id.toolbar);
        boolean found = m != null;
        for (View c : new View[]{header, perf, integrity, tweaks, issues}) Ui.visible(c, found);
        title = found ? m.title : null;
        renderMarket();
        Ui.visible(missing, !found);
        if (!found) { tb.setTitle(R.string.model_detail_missing_title); problem.setVisibility(View.GONE); return; }
        tb.setTitle(m.title);
        String accel = Texts.accelerator(requireContext(), m.accelerator);

        Ui.card(header, R.drawable.ic_neurology, m.title);
        Ui.chip(Ui.cardChip(header), Texts.modelState(requireContext(), m.state), Texts.modelTone(m.state), 0);
        new Ui.Rows(header)
                .add(getString(R.string.row_model), m.id + " " + getString(R.string.model_version, m.version))
                .add(getString(R.string.row_task), m.task)
                .add(getString(R.string.row_input), m.input)
                .add(getString(R.string.row_output), m.output)
                .add(getString(R.string.row_model_memory), m.memoryMB > 0 ? Formatters.memory(m.memoryMB) : null)
                .done();

        if (m.error != null) {
            ((TextView) problem.findViewById(R.id.problem_title)).setText(R.string.model_error_title);
            ((TextView) problem.findViewById(R.id.problem_text)).setText(m.error);
            problem.setVisibility(View.VISIBLE);
        } else {
            problem.setVisibility(View.GONE);
        }

        new Ui.Rows(perf)
                .add(getString(R.string.row_accelerator), accel == null ? m.backend : m.backend == null ? accel : accel + " (" + m.backend + ")")
                .add(getString(R.string.row_latency), m.p50 == null ? getString(R.string.model_no_latency) : getString(R.string.latency_value, m.p50, m.p90))
                .add(getString(R.string.row_samples), m.samples > 0 ? String.valueOf(m.samples) : null)
                .add(getString(R.string.row_jobs), Formatters.count(m.jobs))
                .add(getString(R.string.row_failures), m.failures > 0 ? Formatters.count(m.failures) : null)
                .add(getString(R.string.row_loads), m.loads > 0 ? String.valueOf(m.loads) : null)
                .add(getString(R.string.row_queue), m.queue > 0 ? String.valueOf(m.queue) : null)
                .add(getString(R.string.row_skipped), m.skipped.isEmpty() ? null : String.join(", ", m.skipped))
                .done();

        new Ui.Rows(integrity)
                .add(getString(R.string.row_signed_by), m.signed && m.signedBy != null ? m.signedBy : getString(R.string.row_unsigned))
                .add(getString(R.string.row_sha256), m.sha256Short)
                .done();
        if (m.sha256 != null && !m.sha256.isEmpty()) {
            String full = m.sha256;
            Ui.action(integrity, R.id.action_primary, R.layout.button_text, getString(R.string.action_copy), R.drawable.ic_content_copy, x -> {
                Ui.copy(requireContext(), getString(R.string.row_sha256), full);
                Snackbar.make(requireView(), R.string.copied, Snackbar.LENGTH_SHORT).show();
            }).setContentDescription(getString(R.string.action_copy) + " " + getString(R.string.row_sha256));
        }

        Ui.Rows t = new Ui.Rows(tweaks);
        for (String[] kv : m.tweaks) t.add(Texts.tweakLabel(requireContext(), kv[0]), Texts.onOff(requireContext(), kv[1]));
        if (!m.tweaks.isEmpty()) t.add(getString(R.string.tweak_source), m.tweakSource != null ? m.tweakSource
                : m.recipeTitles.isEmpty() ? null : String.join(", ", m.recipeTitles));
        t.done();
        Ui.cardBody(tweaks, m.tweaks.isEmpty() ? getString(R.string.tweaks_none) : null);

        Ui.Rows i = new Ui.Rows(issues);
        for (String k : m.knownIssues) i.line("• " + k);
        i.done();
        Ui.cardBody(issues, m.knownIssues.isEmpty() ? getString(R.string.known_issues_none) : null);
    }
}
