// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Handler;
import android.os.HandlerThread;
import android.os.Looper;

import androidx.lifecycle.LiveData;

/**
 * The UI's single state holder: a {@link LiveData} of {@link UiState}. While anything observes it, a background
 * thread re-reads the gateway's in-memory status ({@link StatusSource}; no disk or network on the main thread) and
 * posts a new state only when something visible changed ({@link UiState#digest}). Pairing progress is pushed
 * immediately through {@link PairingProgress} listeners; {@link #refresh} asks for an immediate re-read after a
 * user action. With no observers (app in the background) nothing runs.
 */
public final class GatewayMonitor extends LiveData<UiState> {
    /** Re-read period while observed. Cheap: it copies a few in-memory status objects. */
    static final long PERIOD_MS = 1000;

    private static volatile GatewayMonitor instance;

    private final Handler worker;
    private final Runnable tick = this::tick;
    private final PairingProgress.Listener pairingListener = p -> refresh();
    private volatile StatusSource source;
    private volatile boolean active;
    private String lastDigest;

    private GatewayMonitor() {
        HandlerThread t = new HandlerThread("ui-status");
        t.start();
        worker = new Handler(t.getLooper());
    }

    public static GatewayMonitor get() {
        GatewayMonitor m = instance;
        if (m == null) synchronized (GatewayMonitor.class) {
            if (instance == null) instance = new GatewayMonitor();
            m = instance;
        }
        return m;
    }

    /** Sets where the facts come from (the real gateway, or the debug preview's fake). */
    public void install(StatusSource s) {
        source = s;
        refresh();
    }

    /** Re-reads now (off the main thread) instead of at the next tick. */
    public void refresh() {
        worker.removeCallbacks(tick);
        worker.post(tick);
    }

    @Override protected void onActive() {
        active = true;
        PairingProgress.addListener(pairingListener);
        refresh();
    }

    @Override protected void onInactive() {
        active = false;
        PairingProgress.removeListener(pairingListener);
        worker.removeCallbacks(tick);
    }

    private void tick() {
        worker.removeCallbacks(tick); // one chain of ticks, however often refresh() was called
        StatusSource s = source;
        if (s != null) {
            try {
                GatewayInput in = s.collect();
                PairingProgress p = PairingProgress.current();
                // Approved on the hub: the pairing flow is over, whatever the progress says.
                if ((p.phase == PairingProgress.Phase.PAIRED_PENDING || p.phase == PairingProgress.Phase.PAIRED) && GatewayPresenter.approved(in)) {
                    PairingProgress.publish(PairingProgress.IDLE);
                    p = PairingProgress.IDLE;
                }
                UiState st = GatewayPresenter.present(in, p);
                if (!st.digest.equals(lastDigest)) {
                    lastDigest = st.digest;
                    postValue(st);
                }
            } catch (Throwable t) {
                android.util.Log.w("aigw-ui", "status read failed", t);
            }
        }
        if (active) worker.postDelayed(tick, PERIOD_MS);
    }

    /** True when called on the main thread (for assertions in debug code). */
    static boolean onMain() { return Looper.myLooper() == Looper.getMainLooper(); }
}
