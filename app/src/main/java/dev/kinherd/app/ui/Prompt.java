// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.Collections;
import java.util.List;

/**
 * A decision the gateway needs from the person at the screen: confirm a pairing that an intent or a provisioning
 * file asked for, confirm a provisioned pairing reset, or trust a publisher key by its fingerprint. Queued
 * process-wide (rotation-safe) and shown one at a time; deliberately not persisted, so after process death nothing
 * is pre-approved and the request has to be made again. The one exception is the question itself for TRUST_KEY:
 * the offered key (not an answer) is kept in {@code OfferedPublisherKeys} so the prompt is asked again after a restart.
 */
public final class Prompt {
    public enum Kind { CONFIRM_PAIR, CONFIRM_RESET, TRUST_KEY }

    /** Why a confirmation appears. */
    public enum Reason { INTENT, FILE }

    public final long id;
    public final Kind kind;
    public final Reason reason;
    /** CONFIRM_PAIR: the hub's base URL; CONFIRM_RESET: the hub to pair with afterwards, or null. */
    public final String hub;
    public final String hubCertSha256;
    public final List<String> publishers;
    public final boolean deviceFlow;
    /** TRUST_KEY: the key id and its full fingerprint. */
    public final String keyId, keyFingerprint;
    /** The action's own data (payload, source); opaque to the UI. */
    public final transient Object handle;

    public Prompt(long id, Kind kind, Reason reason, String hub, String hubCertSha256, List<String> publishers, boolean deviceFlow,
                  String keyId, String keyFingerprint, Object handle) {
        this.id = id; this.kind = kind; this.reason = reason; this.hub = hub; this.hubCertSha256 = hubCertSha256;
        this.publishers = publishers == null ? Collections.emptyList() : Collections.unmodifiableList(publishers);
        this.deviceFlow = deviceFlow; this.keyId = keyId; this.keyFingerprint = keyFingerprint; this.handle = handle;
    }
}
