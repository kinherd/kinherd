// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import java.util.ArrayList;
import java.util.List;

/**
 * The last few model runs this gateway served, newest first, with how each reached it (docs/SERVER.md, "Local only
 * and the path indicator"), for the dashboard's "Local ✓ / Not on your network" list. In memory only; never holds
 * tokens, images or client addresses.
 */
public final class RecentJobs {
    /** Path details (the hub's names): local ones never left the owner's LAN. */
    public static final String IPC = "ipc", DIRECT_LAN = "direct-lan", HUB_LAN = "hub-lan", HUB_PUBLIC = "hub-public",
            DIRECT_PUBLIC = "direct-public", CLOUD_PROVIDER = "cloud-provider";

    /** True for {@code ipc}, {@code direct-lan} and {@code hub-lan}. */
    public static boolean isLocal(String path) { return IPC.equals(path) || DIRECT_LAN.equals(path) || HUB_LAN.equals(path); }

    /** Accepts only the known path names (anything else from the wire becomes null = unknown). */
    public static String known(String path) {
        if (path == null) return null;
        switch (path) {
            case IPC: case DIRECT_LAN: case HUB_LAN: case HUB_PUBLIC: case DIRECT_PUBLIC: case CLOUD_PROVIDER: return path;
            default: return null;
        }
    }

    /** One served run. */
    public static final class Job {
        public final long atMs, ms;
        public final String model;
        public final int status;
        /** How it got here ({@link #IPC}, {@link #HUB_LAN}, …), or null when unknown (an older hub). */
        public final String path;

        public Job(long atMs, String model, int status, long ms, String path) {
            this.atMs = atMs; this.model = model; this.status = status; this.ms = ms; this.path = path;
        }

        public boolean local() { return isLocal(path); }
    }

    private final int max;
    private final ArrayList<Job> jobs = new ArrayList<>();

    public RecentJobs(int max) { this.max = Math.max(1, max); }

    public synchronized void add(Job j) {
        jobs.add(0, j);
        while (jobs.size() > max) jobs.remove(jobs.size() - 1);
    }

    /** Newest first. */
    public synchronized List<Job> list() { return new ArrayList<>(jobs); }
}
