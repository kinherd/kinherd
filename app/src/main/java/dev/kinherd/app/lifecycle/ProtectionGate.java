// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

import org.json.JSONObject;

/**
 * The live owner-protection state of a node: the rules, the last decision, and a listener for serve / pause changes
 * (the service sends a heartbeat at once, so the hub stops or starts routing within a second). Thread-safe.
 */
public final class ProtectionGate {
    public interface Listener { void changed(ProtectionGate g); }

    private OwnerProtections.Rules rules;
    private OwnerProtections.Decision decision = OwnerProtections.Decision.STARTING;
    private OwnerProtections.Sample sample;
    private volatile Listener listener;

    public ProtectionGate(OwnerProtections.Rules rules) { this.rules = rules; }

    /**
     * The process-wide gate the hub link and the direct listener consult. It starts with the phone defaults and
     * "checking the device" (paused) until the service sets the owner's rules and feeds the first sample.
     */
    public static final ProtectionGate NODE = new ProtectionGate(OwnerProtections.defaults(false, true));

    public void setListener(Listener l) { listener = l; }

    public synchronized OwnerProtections.Rules rules() { return rules; }

    public synchronized OwnerProtections.Decision decision() { return decision; }

    public synchronized boolean serving() { return decision.serving; }

    /** The last sample, or null before the first. */
    public synchronized OwnerProtections.Sample sample() { return sample; }

    /** Applies a new sample; true (and the listener fires) when the decision changed. */
    public boolean update(OwnerProtections.Sample s, long nowMs) {
        boolean changed;
        synchronized (this) {
            sample = s;
            OwnerProtections.Decision d = OwnerProtections.decide(rules, s, nowMs);
            changed = !d.equals(decision);
            decision = d;
            notifyAll();
        }
        if (changed) fire();
        return changed;
    }

    /**
     * Background work the owner did not ask for (automatic benchmarks) runs only while the node serves. Waits up to
     * {@code maxWaitMs} for the first decision after start ("checking the device"), then returns null when the work
     * may run, or the pause reason.
     */
    public synchronized String backgroundWorkBlocked(long maxWaitMs) throws InterruptedException {
        long end = System.currentTimeMillis() + maxWaitMs;
        while (decision == OwnerProtections.Decision.STARTING) {
            long left = end - System.currentTimeMillis();
            if (left <= 0) break;
            wait(left);
        }
        return decision.serving ? null : decision.reason();
    }

    /** New rules from settings; re-decides with the last sample (or stays "checking" before the first). */
    public void setRules(OwnerProtections.Rules r, long nowMs) {
        OwnerProtections.Sample s;
        synchronized (this) {
            if (r.equals(rules)) return;
            rules = r;
            s = sample;
        }
        if (s == null || !update(s, nowMs)) fire(); // the rules are part of what the hub sees: always report
    }

    /** {@code "protections"} for hello / heartbeat. */
    public synchronized JSONObject json() { return OwnerProtections.protocolJson(rules, decision); }

    private void fire() {
        Listener l = listener;
        if (l != null) try { l.changed(this); } catch (RuntimeException ignored) {}
    }
}
