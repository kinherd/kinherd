// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.Objects;
import java.util.concurrent.CopyOnWriteArrayList;

/**
 * Structured progress of the pairing in flight, for the pairing screens (the free-text {@code NodePairing.status} line
 * stays for logs). Immutable values in a process-wide holder: {@code NodePairing} publishes, the UI observes. Lost on
 * process death on purpose: a pairing thread does not survive it either, and the screens then fall back to what the
 * pairing vault and the hub link say.
 */
public final class PairingProgress {
    public enum Phase {
        /** Nothing in flight. */
        IDLE,
        /** Redeeming a pairing code with the hub. */
        CONTACTING,
        /** Device flow: asking the hub for a user code. */
        REQUESTING_CODE,
        /** Device flow: showing the user code, polling the hub. */
        SHOWING_CODE,
        /** Paired; the hub approved (or needs no approval). */
        PAIRED,
        /** Paired; the hub admin still has to approve the node. */
        PAIRED_PENDING,
        FAILED
    }

    public final Phase phase;
    public final boolean deviceFlow;
    public final String hub, hubName, userCode, verificationUrl, verificationUrlComplete, error;
    public final long expiresAtMs;
    public final int intervalSec;

    private PairingProgress(Phase phase, boolean deviceFlow, String hub, String hubName, String userCode, String verificationUrl,
                            String verificationUrlComplete, long expiresAtMs, int intervalSec, String error) {
        this.phase = phase; this.deviceFlow = deviceFlow; this.hub = hub; this.hubName = hubName; this.userCode = userCode;
        this.verificationUrl = verificationUrl; this.verificationUrlComplete = verificationUrlComplete; this.expiresAtMs = expiresAtMs;
        this.intervalSec = intervalSec; this.error = error;
    }

    public static final PairingProgress IDLE = new PairingProgress(Phase.IDLE, false, null, null, null, null, null, 0, 0, null);

    public static PairingProgress contacting(String hub, boolean deviceFlow) {
        return new PairingProgress(deviceFlow ? Phase.REQUESTING_CODE : Phase.CONTACTING, deviceFlow, hub, null, null, null, null, 0, 0, null);
    }

    public PairingProgress showingCode(String userCode, String url, String urlComplete, long expiresAtMs, int intervalSec) {
        return new PairingProgress(Phase.SHOWING_CODE, true, hub, null, userCode, url, urlComplete, expiresAtMs, intervalSec, null);
    }

    public PairingProgress polling(int intervalSec) {
        return phase != Phase.SHOWING_CODE ? this : new PairingProgress(phase, true, hub, null, userCode, verificationUrl,
                verificationUrlComplete, expiresAtMs, intervalSec, null);
    }

    public PairingProgress paired(String hubName, boolean pending) {
        return new PairingProgress(pending ? Phase.PAIRED_PENDING : Phase.PAIRED, deviceFlow, hub, hubName, null, null, null, 0, 0, null);
    }

    public PairingProgress failed(String why) {
        return new PairingProgress(Phase.FAILED, deviceFlow, hub, null, null, null, null, 0, 0, why);
    }

    /** True while a pairing request is running (a cancel makes sense). */
    public boolean inFlight() { return phase == Phase.CONTACTING || phase == Phase.REQUESTING_CODE || phase == Phase.SHOWING_CODE; }

    @Override public boolean equals(Object o) {
        if (!(o instanceof PairingProgress)) return false;
        PairingProgress p = (PairingProgress) o;
        return phase == p.phase && deviceFlow == p.deviceFlow && expiresAtMs == p.expiresAtMs && intervalSec == p.intervalSec
                && Objects.equals(hub, p.hub) && Objects.equals(hubName, p.hubName) && Objects.equals(userCode, p.userCode)
                && Objects.equals(verificationUrl, p.verificationUrl) && Objects.equals(verificationUrlComplete, p.verificationUrlComplete)
                && Objects.equals(error, p.error);
    }

    @Override public int hashCode() { return Objects.hash(phase, hub, userCode, error, expiresAtMs, intervalSec); }

    // ---- process-wide holder ----

    public interface Listener { void changed(PairingProgress p); }

    private static volatile PairingProgress current = IDLE;
    private static final CopyOnWriteArrayList<Listener> listeners = new CopyOnWriteArrayList<>();

    public static PairingProgress current() { return current; }

    /** Publishes a new value (any thread); listeners run on the calling thread. */
    public static void publish(PairingProgress p) {
        PairingProgress v = p == null ? IDLE : p;
        synchronized (PairingProgress.class) {
            if (v.equals(current)) return;
            current = v;
        }
        for (Listener l : listeners) l.changed(v);
    }

    public static void addListener(Listener l) { listeners.addIfAbsent(l); }

    public static void removeListener(Listener l) { listeners.remove(l); }
}
