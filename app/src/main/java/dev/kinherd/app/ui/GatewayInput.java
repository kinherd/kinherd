// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.ArrayList;
import java.util.List;

/**
 * Raw, point-in-time facts about the gateway, copied out of the core by a {@link StatusSource} on a background
 * thread. Plain fields and no Android or core types, so {@link GatewayPresenter} can be unit tested with
 * hand-built inputs.
 */
public final class GatewayInput {
    /** Gateway enabled by the owner (not paused). */
    public boolean servingEnabled;
    /** GatewayService instance alive. */
    public boolean serviceRunning;
    /** A core is up (models scanned, hub link created). */
    public boolean coreRunning;
    /** Start-up failure message, else null. */
    public String startError;
    /** Pairing vault holds a hub pin, or gateway.conf configures a hub / hub role: there is something to show. */
    public boolean configured;
    /** True for the hub role (clients connect here, no hub link). */
    public boolean hubRole;
    public String name;
    /** LAN HTTPS address when the main listener runs (listen: true), else null. */
    public String lanAddress;
    public boolean localAppsBound;
    public boolean autoApplyRecipes;
    /** Publisher keys the hub offered that wait for the person's fingerprint confirmation / that were ignored. */
    public int offeredKeysPending, offeredKeysIgnored;
    /** gateway.conf trusts no publisher key (signed recipes, packages and updates are all refused). */
    public boolean noTrustedPublisher;
    public boolean keepAwake;
    public boolean directConfigured;
    public int directPort;
    public int usedMB, budgetMB;
    public Link link;
    public Direct direct;
    /** Owner protections of a hub-linked node, else null. */
    public Protections protections;
    public final List<Model> models = new ArrayList<>();
    /** Installed chat packages (phone build only; empty on the TV build or without any). */
    public final List<Chat> chats = new ArrayList<>();
    /** gateway.conf {@code "chatEngine"}. */
    public boolean chatEngine;
    /** This build has a chat runtime (the phone build; the TV build has none), so Settings offers the switch. */
    public boolean chatEngineAvailable;
    /** The on-device chat endpoint: "off", "listening" or "port_in_use". */
    public String chatEndpoint;
    public int chatEndpointPort;
    public final List<RecipeIn> recipes = new ArrayList<>();
    public int otherRecipes;
    public String recipeError;
    /** The model question of a new pairing is not answered yet ({@link ModelOffer}). */
    public boolean offerModel;
    /** The hub has sent its recipes (maybe none) on the current connection. */
    public boolean recipesListed;
    /** The network is metered; read only while {@link ModelOffer#candidate} names a recipe. */
    public boolean metered;
    public final List<String> notes = new ArrayList<>();
    public final List<PeerIn> peers = new ArrayList<>();
    public Device device = new Device();
    /** The last model runs this gateway served, newest first ({@code GatewayApi.recentJobs()}). */
    public final List<JobIn> jobs = new ArrayList<>();

    /** One recent job: when, which model, the outcome, and how it reached this gateway. */
    public static final class JobIn {
        public long atMs, ms;
        public String model;
        public int status;
        /** ipc, direct-lan, hub-lan, hub-public, … (docs/SERVER.md), or null when unknown. */
        public String path;
    }

    /** Hub link status ({@code HubLink.Status}). */
    public static final class Link {
        /** STOPPED, OFFLINE, CONNECTING, CONNECTED or BACKOFF. */
        public String state;
        public String url, hubName, nodeName, lastError;
        public long served, failed, busy, backoffSeconds, connectedSeconds;
        public int inFlight;
        public boolean pending;
    }

    /** {@code ProtectionGate.NODE}: the owner's rules and the current decision. */
    public static final class Protections {
        public boolean serving, requireCharging, requireScreenOff, allowMetered, hasBattery;
        public int idleMinutes;
        /** Thermal status name at which it pauses, or null (never). */
        public String pauseAtThermal;
        public final List<String> reasons = new ArrayList<>();
        /** The same reasons as codes (for translated text), in the same order. */
        public final List<dev.kinherd.app.lifecycle.OwnerProtections.Reason> codes = new ArrayList<>();
        /** Whole minutes until the idle timer lets it serve (0 = none / unknown). */
        public long resumeMinutes;
    }

    public static final class Direct {
        public boolean serving;
        public String endpoint, error;
        public int ticketKeys, pendingUsage;
        /** Direct (LAN, ticketed) runs since start, and the 2xx ones. */
        public long served, servedOk;
    }

    /** One chat package and its engine. */
    public static final class Chat {
        /** state: off (engine off), loading, loaded, failed or revoked. */
        public String id, version, state, error;
        public int contextSize;
        /** Decode tokens per second of the last answer, NaN before one. */
        public double tokensPerSecond = Double.NaN;
        /** Its package is signed, so the hub may offer it to other owners. */
        public boolean signed;
    }

    public static final class Model {
        public String id, name, version, task, state, backend, error, sha256, signatureKeyId, publicKeyId, input, output;
        public boolean signed;
        public int queue, memoryMB, samples;
        public long runs, failures, requests, loads;
        public double p50 = Double.NaN, p90 = Double.NaN;
        public final List<String> skipped = new ArrayList<>();
        public final List<String> accelerators = new ArrayList<>();
        /** Applied recipe settings for this model (empty: none). */
        public final List<String[]> tweaks = new ArrayList<>();
        public String tweakSource;
    }

    public static final class RecipeIn {
        public String id, title, author, flavor;
        public int version;
        /** "applying[: step]", "queued" or null. */
        public String activity;
        /** Why it does not start by itself although it is due, or null. */
        public String waiting;
        /** Tried again without a tap. */
        public boolean retries;
        /** Last outcome ("applied", "failed", …) or null when never applied. */
        public String outcome, outcomeNotes;
        public int outcomeVersion;
        /** Signed by a publisher key this device trusts. */
        public boolean trusted;
        public final List<String> modelIds = new ArrayList<>();
        public final List<PackageIn> packages = new ArrayList<>();
        public final List<String> knownIssues = new ArrayList<>();
        public final List<String> prerequisites = new ArrayList<>();
    }

    /** A model package of a recipe. */
    public static final class PackageIn {
        public String id, version;
        /** From the hub, null until it was asked ({@link ModelOffer#ask}) and has answered. */
        public String name, task;
        public long bytes;
        /** The hub has no such package. */
        public boolean missing;
    }

    public static final class PeerIn {
        public String name, url;
        public boolean up, discovered, node;
    }

    public static final class Device {
        public String manufacturer = "", model = "", soc = "", os = "", abi = "", flavor = "", appVersion = "";
        public long ramMB;
        public int cpus;
        /** 0..100, or -1 without a battery (TVs). */
        public int batteryPct = -1;
        public boolean charging;
        public boolean ignoringBatteryOptimizations;
        public boolean television;
    }
}
