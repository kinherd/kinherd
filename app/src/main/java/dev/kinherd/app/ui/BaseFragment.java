// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.view.View;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import androidx.swiperefreshlayout.widget.SwipeRefreshLayout;

import com.google.android.material.appbar.MaterialToolbar;

import java.util.function.Consumer;

import dev.kinherd.app.R;

/**
 * A screen: applies edge-to-edge insets to its toolbar / scroll content and renders every {@link UiState} the
 * {@link GatewayMonitor} publishes while the view is alive (state survives rotation: the monitor re-delivers the
 * latest value to the new view).
 */
public abstract class BaseFragment extends Fragment {
    private static final Handler MAIN = new Handler(Looper.getMainLooper());

    protected Navigator nav() { return (Navigator) requireActivity(); }

    protected boolean tv() { return Ui.isTv(requireContext()); }

    @Override public void onViewCreated(@NonNull View v, @Nullable Bundle saved) {
        super.onViewCreated(v, saved);
        if (v.getBackground() == null) v.setBackgroundColor(Ui.color(v, com.google.android.material.R.attr.colorSurface)); // opaque during transitions
        View top = v.findViewById(R.id.toolbar);
        View content = v.findViewById(R.id.content);
        Ui.applyInsets(v, top != null ? top : content, content);
        if (top instanceof MaterialToolbar && ((MaterialToolbar) top).getNavigationIcon() != null)
            ((MaterialToolbar) top).setNavigationOnClickListener(x -> nav().back());
        GatewayMonitor.get().observe(getViewLifecycleOwner(), s -> { if (s != null && getView() != null) render(s); });
        SwipeRefreshLayout pull = v.findViewById(R.id.refresh);
        if (pull != null) {
            boolean on = !tv() && pullToRefresh(); // TVs have no touch: screens offer a Refresh button instead
            pull.setEnabled(on);
            if (on) {
                pull.setColorSchemeColors(Ui.color(v, androidx.appcompat.R.attr.colorPrimary));
                pull.setOnRefreshListener(() -> {
                    GatewayMonitor.get().refresh();
                    MarketRepository.get().refresh(true);
                    pull.postDelayed(this::refreshDone, REFRESH_TIMEOUT_MS); // offline: don't spin forever
                });
            }
        }
    }

    /** For a result that comes later: {@code then} runs on the main thread, and only while this screen has its view. */
    protected final <T> ScreenCallback<T> whileShown(Consumer<T> then) {
        return new ScreenCallback<>(MAIN::post, () -> isAdded() && getView() != null, then);
    }

    private static final long REFRESH_TIMEOUT_MS = 15_000;

    /** Screens with fetched data (dashboard, model detail) offer pull-to-refresh on phones. */
    protected boolean pullToRefresh() { return false; }

    /** Stops the pull-to-refresh spinner (fresh data arrived, or the timeout passed). */
    protected void refreshDone() {
        View v = getView();
        SwipeRefreshLayout pull = v == null ? null : v.findViewById(R.id.refresh);
        if (pull != null) pull.setRefreshing(false);
    }

    /** Called on the main thread with each new state. */
    protected abstract void render(UiState s);
}
