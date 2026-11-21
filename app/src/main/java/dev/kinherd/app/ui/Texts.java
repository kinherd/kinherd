// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.Context;

import dev.kinherd.app.R;

/** Enum → string resource mapping for the presented state (the only place UI words are chosen from state). */
public final class Texts {
    private Texts() {}

    /** Settings summary for the offered publisher keys: "1 waits for your confirmation · 2 ignored". */
    public static String offeredKeys(Context c, int pending, int ignored) {
        StringBuilder b = new StringBuilder();
        if (pending > 0) b.append(c.getResources().getQuantityString(R.plurals.keys_offered_pending, pending, pending));
        if (ignored > 0) b.append(b.length() == 0 ? "" : c.getString(R.string.separator_dot))
                .append(c.getResources().getQuantityString(R.plurals.keys_offered_ignored, ignored, ignored));
        return b.toString();
    }

    public static String hubLabel(Context c, String hubName, String host) {
        if (hubName != null && !hubName.isEmpty()) return hubName;
        if (host != null && !host.isEmpty()) return host;
        return c.getString(R.string.a_hub);
    }

    public static String bannerTitle(Context c, UiState.Banner b) {
        switch (b) {
            case SERVING: return c.getString(R.string.home_banner_serving);
            case PENDING: return c.getString(R.string.home_banner_pending);
            case CONNECTING: return c.getString(R.string.home_banner_connecting);
            case RECONNECTING: return c.getString(R.string.home_banner_reconnecting);
            case NO_NETWORK: return c.getString(R.string.home_banner_no_network);
            case TOKEN_REJECTED: return c.getString(R.string.home_banner_token_rejected);
            case PAUSED: return c.getString(R.string.home_banner_paused);
            case STARTING: return c.getString(R.string.home_banner_starting);
            case START_FAILED: return c.getString(R.string.home_banner_start_failed);
            case HUB_MODE: return c.getString(R.string.home_banner_hub_mode);
            default: return c.getString(R.string.home_banner_local);
        }
    }

    public static String bannerDetail(Context c, UiState s) {
        String hub = s.connection == null ? c.getString(R.string.a_hub) : hubLabel(c, s.connection.hubName, s.connection.hubHost);
        switch (s.banner) {
            case SERVING: return c.getString(R.string.home_banner_serving_detail, hub);
            case PENDING: return c.getString(R.string.home_banner_pending_detail, hub);
            case CONNECTING: return c.getString(R.string.home_banner_connecting_detail, hub);
            case RECONNECTING: {
                String why = s.connection == null || s.connection.problem == Problems.Link.NONE ? "" : linkProblem(c, s.connection.problem) + " ";
                return why + c.getString(R.string.home_banner_reconnecting_detail, Formatters.duration(s.bannerSeconds));
            }
            case NO_NETWORK: return c.getString(R.string.home_banner_no_network_detail);
            case TOKEN_REJECTED: return c.getString(R.string.home_banner_token_rejected_detail);
            case PAUSED: return c.getString(R.string.home_banner_paused_detail);
            case STARTING: return c.getString(R.string.home_banner_starting_detail);
            case START_FAILED: return s.bannerDetail;
            case HUB_MODE: return s.bannerDetail;
            default: return s.bannerDetail != null ? s.bannerDetail : c.getString(R.string.home_banner_local_detail);
        }
    }

    public static int bannerIcon(UiState.Banner b) {
        switch (b) {
            case SERVING: case HUB_MODE: case LOCAL_ONLY: return R.drawable.ic_check_circle;
            case PENDING: return R.drawable.ic_hourglass_empty;
            case CONNECTING: case STARTING: return R.drawable.ic_sync;
            case RECONNECTING: return R.drawable.ic_sync;
            case NO_NETWORK: return R.drawable.ic_cloud_off;
            case TOKEN_REJECTED: return R.drawable.ic_link_off;
            case PAUSED: return R.drawable.ic_pause_circle;
            default: return R.drawable.ic_error;
        }
    }

    public static String linkState(Context c, UiState.Connection k) {
        switch (k.state) {
            case CONNECTED: return c.getString(R.string.link_connected);
            case PENDING: return c.getString(R.string.link_pending);
            case CONNECTING: return c.getString(R.string.link_connecting);
            case RECONNECTING: return c.getString(R.string.link_reconnecting, Formatters.duration(k.backoffSeconds));
            case OFFLINE: return c.getString(R.string.link_offline);
            default: return c.getString(R.string.link_stopped);
        }
    }

    public static UiState.Tone linkTone(UiState.LinkState s) {
        switch (s) {
            case CONNECTED: return UiState.Tone.GOOD;
            case PENDING: case RECONNECTING: case OFFLINE: return UiState.Tone.WARN;
            case CONNECTING: return UiState.Tone.BUSY;
            default: return UiState.Tone.NEUTRAL;
        }
    }

    public static String linkProblem(Context c, Problems.Link p) {
        switch (p) {
            case NO_NETWORK: return c.getString(R.string.link_problem_no_network);
            case TOKEN_REJECTED: return c.getString(R.string.link_problem_token_rejected);
            case HUB_REFUSED: return c.getString(R.string.link_problem_hub_refused);
            case UNREACHABLE: return c.getString(R.string.link_problem_unreachable);
            case TIMEOUT: return c.getString(R.string.link_problem_timeout);
            case TLS: return c.getString(R.string.link_problem_tls);
            case REPLACED: return c.getString(R.string.link_problem_replaced);
            case PROTOCOL: return c.getString(R.string.link_problem_protocol);
            case NONE: return null;
            default: return c.getString(R.string.link_problem_other);
        }
    }

    public static String pairingProblem(Context c, Problems.Pairing p) {
        switch (p) {
            case CODE_REJECTED: return c.getString(R.string.pairing_problem_code_rejected);
            case RATE_LIMITED: return c.getString(R.string.pairing_problem_rate_limited);
            case UNREACHABLE: return c.getString(R.string.pairing_problem_unreachable);
            case DENIED: return c.getString(R.string.pairing_problem_denied);
            case EXPIRED: return c.getString(R.string.pairing_problem_expired);
            case OTHER_HUB: return c.getString(R.string.pairing_problem_other_hub);
            case INVALID_HUB: return c.getString(R.string.pairing_problem_invalid_hub);
            case INVALID_CODE: return c.getString(R.string.pairing_problem_invalid_code);
            case CANCELLED: return c.getString(R.string.pairing_problem_cancelled);
            case DECLINED: return c.getString(R.string.pairing_problem_declined);
            default: return c.getString(R.string.pairing_problem_other);
        }
    }

    public static String modelState(Context c, UiState.ModelState s) {
        switch (s) {
            case LOADED: return c.getString(R.string.model_state_loaded);
            case LOADING: return c.getString(R.string.model_state_loading);
            case ERROR: return c.getString(R.string.model_state_error);
            default: return c.getString(R.string.model_state_unloaded);
        }
    }

    public static UiState.Tone modelTone(UiState.ModelState s) {
        switch (s) {
            case LOADED: return UiState.Tone.GOOD;
            case LOADING: return UiState.Tone.BUSY;
            case ERROR: return UiState.Tone.ERROR;
            default: return UiState.Tone.NEUTRAL;
        }
    }

    /** "GPU" / "NPU" / "CPU", or null when unknown. */
    public static String accelerator(Context c, Formatters.Accelerator a) {
        switch (a) {
            case GPU: return c.getString(R.string.accel_gpu);
            case NPU: return c.getString(R.string.accel_npu);
            case CPU: return c.getString(R.string.accel_cpu);
            default: return null;
        }
    }

    public static String recipeChip(Context c, UiState.RecipeChip k) {
        switch (k) {
            case APPLIED: return c.getString(R.string.recipe_chip_applied);
            case UPDATE: return c.getString(R.string.recipe_chip_update);
            case FAILED: return c.getString(R.string.recipe_chip_failed);
            case APPLYING: return c.getString(R.string.recipe_chip_applying);
            case QUEUED: return c.getString(R.string.recipe_chip_queued);
            case SKIPPED: return c.getString(R.string.recipe_chip_skipped);
            case INTERRUPTED: return c.getString(R.string.recipe_chip_interrupted);
            default: return c.getString(R.string.recipe_chip_not_applied);
        }
    }

    public static UiState.Tone recipeTone(UiState.RecipeChip k) {
        switch (k) {
            case APPLIED: return UiState.Tone.GOOD;
            case FAILED: return UiState.Tone.ERROR;
            case APPLYING: case QUEUED: return UiState.Tone.BUSY;
            case UPDATE: case INTERRUPTED: return UiState.Tone.WARN;
            default: return UiState.Tone.NEUTRAL;
        }
    }

    public static String runtime(Context c, String flavor) {
        if ("litert2".equals(flavor)) return c.getString(R.string.runtime_litert2);
        if ("nnapi".equals(flavor)) return c.getString(R.string.runtime_nnapi);
        return flavor;
    }

    public static String tweakLabel(Context c, String key) {
        switch (key) {
            case "accelerators": return c.getString(R.string.tweak_accelerators);
            case "nnapiAccelerator": return c.getString(R.string.tweak_nnapi);
            case "mmapModel": return c.getString(R.string.tweak_mmap);
            case "allowFp16": return c.getString(R.string.tweak_fp16);
            case "numThreads": return c.getString(R.string.tweak_threads);
            default: return key;
        }
    }

    public static String onOff(Context c, String boolText) {
        if ("true".equals(boolText)) return c.getString(R.string.value_on);
        if ("false".equals(boolText)) return c.getString(R.string.value_off);
        return boolText;
    }

    /** "charging · screen off 5 min · pause when moderate · no mobile data". */
    public static String protectionRules(android.content.Context c, UiState.ProtectionsCard p) {
        java.util.List<String> r = new java.util.ArrayList<>();
        if (p.requireCharging && p.hasBattery) r.add(c.getString(R.string.protections_rule_charging));
        if (p.requireScreenOff) r.add(p.idleMinutes > 0 ? c.getString(R.string.protections_rule_screen_off_for, p.idleMinutes)
                : c.getString(R.string.protections_rule_screen_off));
        if (p.pauseAtThermal != null) r.add(c.getString(R.string.protections_rule_thermal, p.pauseAtThermal));
        if (!p.allowMetered) r.add(c.getString(R.string.protections_rule_no_metered));
        return r.isEmpty() ? c.getString(R.string.protections_rule_none) : String.join(c.getString(R.string.separator_dot), r);
    }
}
