// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/** Output of one model run: an embedding or ranked labels, plus which model, backend, gateway and path produced it. */
public final class Result {
    /** One classifier label and its score. */
    public static final class Label {
        public final String label;
        public final float score;

        public Label(String label, float score) { this.label = label; this.score = score; }

        @Override public String toString() { return label + "=" + score; }
    }

    private final float[] embedding;
    private final List<Label> labels;
    private final String modelId, modelVersion, backend, servedBy, via, gateway;
    private final Path path;
    private final long ms;
    private long routeMs = -1, callMs = -1;
    private Double price, charged;
    private String reason, pathDetail;

    Result(float[] embedding, List<Label> labels, String modelId, String modelVersion, String backend, String servedBy, String via,
           Path path, String gateway, long ms) {
        this.embedding = embedding; this.labels = labels == null ? null : Collections.unmodifiableList(new ArrayList<>(labels));
        this.modelId = modelId; this.modelVersion = modelVersion; this.backend = backend; this.servedBy = servedBy; this.via = via;
        this.path = path; this.gateway = gateway; this.ms = ms;
    }

    /** For {@link Fallback} implementations: an embedding computed by the app itself. */
    public static Result ofEmbedding(String modelId, String modelVersion, float[] embedding, String backend) {
        return new Result(embedding.clone(), null, modelId, modelVersion, backend, "app", null, Path.FALLBACK, "fallback", 0);
    }

    /** For {@link Fallback} implementations: labels computed by the app itself. */
    public static Result ofLabels(String modelId, String modelVersion, List<Label> labels, String backend) {
        return new Result(null, labels, modelId, modelVersion, backend, "app", null, Path.FALLBACK, "fallback", 0);
    }

    /** Copy of this result attributed to {@code path} / {@code gateway} (used for fallback results). */
    Result on(Path p, String g, long elapsedMs) {
        Result r = new Result(embedding, labels, modelId, modelVersion, backend, servedBy, via, p, g, ms > 0 ? ms : elapsedMs);
        r.reason = reason; r.pathDetail = pathDetail;
        return r;
    }

    private Result copy() {
        Result r = new Result(embedding, labels, modelId, modelVersion, backend, servedBy, via, path, gateway, ms);
        r.routeMs = routeMs; r.callMs = callMs; r.price = price; r.charged = charged; r.reason = reason; r.pathDetail = pathDetail;
        return r;
    }

    /** Copy with the direct path's client-side timings. */
    Result timed(long routeMs, long callMs) {
        Result r = copy();
        r.routeMs = routeMs;
        r.callMs = callMs;
        return r;
    }

    /** Copy with the price per use (credits), when known. */
    Result priced(Double price) {
        if (price == null) return this;
        Result r = copy();
        r.price = price;
        return r;
    }

    /** Copy with the marketplace fields of a relayed answer. */
    Result market(Double price, Double charged) {
        Result r = copy();
        if (price != null) r.price = price;
        r.charged = charged;
        return r;
    }

    /** Copy with how the request was served ({@link #pathDetail()}); null or empty leaves it as it is. */
    Result servedOn(String detail) {
        if (detail == null || detail.isEmpty() || detail.equals(pathDetail)) return this;
        Result r = copy();
        r.pathDetail = detail.length() > 32 ? detail.substring(0, 32) : detail;
        return r;
    }

    /** Path details that never left the owner's LAN (docs/SERVER.md, "Local only and the path indicator"). */
    public static final String PATH_IPC = "ipc", PATH_DIRECT_LAN = "direct-lan", PATH_HUB_LAN = "hub-lan";
    /** Path details that left the owner's network (the public URL, or a cloud provider). */
    public static final String PATH_HUB_PUBLIC = "hub-public", PATH_DIRECT_PUBLIC = "direct-public", PATH_CLOUD_PROVIDER = "cloud-provider";

    /** True for the local path details ({@code ipc}, {@code direct-lan}, {@code hub-lan}). */
    public static boolean isLocalDetail(String detail) {
        return PATH_IPC.equals(detail) || PATH_DIRECT_LAN.equals(detail) || PATH_HUB_LAN.equals(detail);
    }

    /**
     * How this answer was served, as the hub reports it ({@code X-AIGW-Path-Detail} / the native {@code "path"}) or
     * as the client knows it: {@code "ipc"} (same device), {@code "direct-lan"} (straight to a node's private LAN
     * address), {@code "hub-lan"} (relayed, client and node both on the hub's LAN), {@code "hub-public"} (relayed
     * over the public URL / Cloudflare), {@code "direct-public"}, {@code "cloud-provider"}. Null when unknown (the
     * app's {@link Fallback}, or a hub from before the indicator).
     */
    public String pathDetail() { return pathDetail; }

    /** True when {@link #pathDetail()} is local ("Local ✓"): the request never left the owner's LAN. */
    public boolean isLocal() { return isLocalDetail(pathDetail); }

    /** {@code "local"}, {@code "cloud"}, or null when {@link #pathDetail()} is unknown. */
    public String locality() { return pathDetail == null ? null : isLocal() ? "local" : "cloud"; }

    /** Copy with why this path was chosen. */
    Result because(String why) {
        Result r = copy();
        r.reason = why;
        return r;
    }

    /**
     * Marketplace price per use in credits: the direct candidate's {@code price.credits} or the relayed answer's
     * {@code price}; null when the hub gave none (e.g. IPC, fallback, an older hub).
     */
    public Double price() { return price; }

    /** Credits the hub charged for this relayed run ({@code "charged"}); null when not reported (direct uses settle later). */
    public Double charged() { return charged; }

    /**
     * Why this path was used, e.g. {@code "ipc: same device"}, {@code "direct: faster (52 vs 118 ms)"},
     * {@code "relay: probe"}, {@code "relay: direct unavailable"}, {@code "fallback: no gateway could run it"}.
     */
    public String reason() { return reason; }

    /** Direct path: time spent asking the hub for the route ({@code POST /v1/route}; 0 with a cached ticket); else -1. */
    public long routeMs() { return routeMs; }

    /**
     * Direct path: client-measured time of the call to the node (connect, TLS, upload, node work, answer); else -1.
     * {@code callMs() - ms()} is roughly the network and TLS share.
     */
    public long callMs() { return callMs; }

    public boolean isEmbedding() { return embedding != null; }

    /** Embedding vector, or null for a classifier. */
    public float[] embedding() { return embedding == null ? null : embedding.clone(); }

    /** Ranked labels, or null for an embedding model. */
    public List<Label> labels() { return labels; }

    public String modelId() { return modelId; }

    public String modelVersion() { return modelVersion; }

    /** Accelerator that ran the model, e.g. {@code gpu}, {@code npu}, {@code cpu}. */
    public String backend() { return backend; }

    /** Name of the gateway that ran the model ({@code "app"} for the fallback). */
    public String servedBy() { return servedBy; }

    /** Gateway that forwarded the request to {@link #servedBy()}, or null when it was not forwarded. */
    public String via() { return via; }

    /** Which path the client used ({@link Path#wire()}: {@code "ipc" | "direct" | "relay" | "fallback"}). */
    public Path path() { return path; }

    /** {@code "ipc"}, the hub's base URL (relay), the node's URL (direct), or {@code "fallback"}. */
    public String gateway() { return gateway; }

    /** Time reported by the gateway (queue + load + inference), or the client-measured time for the fallback. */
    public long ms() { return ms; }

    @Override public String toString() {
        return modelId + " v" + modelVersion + " on " + backend + " by " + servedBy + (via == null ? "" : " via " + via) + " [" + path
                + (pathDetail == null ? "" : ", " + pathDetail + (isLocal() ? ", local" : ", not on your network")) + "]";
    }
}
