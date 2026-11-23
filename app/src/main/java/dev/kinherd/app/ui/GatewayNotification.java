// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.graphics.drawable.Icon;

import java.util.ArrayList;
import java.util.List;

import dev.kinherd.app.R;

/**
 * The foreground service's ongoing notification, built from the same {@link UiState} as the dashboard banner:
 * title = banner title ("Serving"), text = what that means ("Connected to home-hub and ready for jobs"), a short
 * stats line as sub text ("1.3k jobs · 2 models"), tap → dashboard, and a "Pause serving" action.
 * {@link #content} is pure (unit tested); {@link #build} turns it into text.
 */
public final class GatewayNotification {
    public static final String CHANNEL = "gateway";
    public static final int ID = 1;
    static final String ACTION_PAUSE = "dev.kinherd.app.action.PAUSE_SERVING";

    private GatewayNotification() {}

    /** What the notification shows, without any Android text. */
    static final class Content {
        UiState.Banner banner;
        /** Jobs served since start through the hub and directly, and installed models (0: left out). */
        long relayed, direct;
        int models;
        boolean pauseAction;
    }

    static Content content(UiState s) {
        Content c = new Content();
        c.banner = s == null ? UiState.Banner.STARTING : s.banner;
        if (s == null) return c;
        c.relayed = s.connection == null ? 0 : s.connection.served;
        c.direct = s.direct == null ? 0 : s.direct.served;
        c.models = s.models.size();
        c.pauseAction = s.servingEnabled && c.banner != UiState.Banner.PAUSED;
        return c;
    }

    /** "1.3k jobs · 12 direct · 2 models"; null when there is nothing to count yet. */
    static String stats(Context ctx, Content c) {
        List<String> parts = new ArrayList<>();
        long jobs = c.relayed + c.direct;
        if (jobs > 0) parts.add(ctx.getResources().getQuantityString(R.plurals.note_jobs, (int) Math.min(jobs, Integer.MAX_VALUE), Formatters.count(jobs)));
        if (c.direct > 0) parts.add(ctx.getString(R.string.note_direct, Formatters.count(c.direct)));
        if (c.models > 0) parts.add(ctx.getResources().getQuantityString(R.plurals.note_models, c.models, c.models));
        return parts.isEmpty() ? null : String.join(ctx.getString(R.string.separator_dot), parts);
    }

    /** Equality key over everything {@link #build} shows, so the service re-posts only on a visible change. */
    public static String key(Context ctx, UiState s) {
        Content c = content(s);
        return c.banner + "|" + (s == null ? "" : Texts.bannerTitle(ctx, s)) + "|" + c.pauseAction + "|" + (s == null ? "" : detail(ctx, s)) + "|" + stats(ctx, c);
    }

    public static void ensureChannel(Context ctx) {
        NotificationManager nm = ctx.getSystemService(NotificationManager.class);
        NotificationChannel ch = new NotificationChannel(CHANNEL, ctx.getString(R.string.note_channel), NotificationManager.IMPORTANCE_LOW);
        ch.setDescription(ctx.getString(R.string.note_channel_description));
        ch.setShowBadge(false);
        nm.createNotificationChannel(ch);
    }

    /** The notification for state {@code s} (null: still starting). */
    public static Notification build(Context ctx, UiState s) {
        Content c = content(s);
        String title = s == null ? Texts.bannerTitle(ctx, c.banner) : Texts.bannerTitle(ctx, s);
        String detail = s == null ? ctx.getString(R.string.home_banner_starting_detail) : detail(ctx, s);
        Intent open = new Intent(ctx, dev.kinherd.app.MainActivity.class)
                .setFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_SINGLE_TOP | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        PendingIntent tap = PendingIntent.getActivity(ctx, 0, open, PendingIntent.FLAG_IMMUTABLE | PendingIntent.FLAG_UPDATE_CURRENT);
        Notification.Builder b = new Notification.Builder(ctx, CHANNEL)
                .setSmallIcon(R.drawable.ic_stat_gateway)
                .setColor(ctx.getColor(R.color.brand_light_primary))
                .setContentTitle(title)
                .setContentText(detail)
                .setStyle(new Notification.BigTextStyle().bigText(detail))
                .setSubText(stats(ctx, c))
                .setContentIntent(tap)
                .setOngoing(true)
                .setOnlyAlertOnce(true)
                .setShowWhen(false)
                .setCategory(Notification.CATEGORY_SERVICE)
                .setVisibility(Notification.VISIBILITY_PUBLIC);
        if (android.os.Build.VERSION.SDK_INT >= 31) b.setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE); // no 10 s delay
        if (c.pauseAction) {
            Intent pause = new Intent(ctx, NotificationActionReceiver.class).setAction(ACTION_PAUSE);
            PendingIntent pi = PendingIntent.getBroadcast(ctx, 1, pause, PendingIntent.FLAG_IMMUTABLE | PendingIntent.FLAG_UPDATE_CURRENT);
            b.addAction(new Notification.Action.Builder(Icon.createWithResource(ctx, R.drawable.ic_pause_circle),
                    ctx.getString(R.string.note_pause), pi).build());
        }
        return b.build();
    }

    /** The banner detail, minus the live countdown (a notification is not redrawn every second). */
    private static String detail(Context ctx, UiState s) {
        if (s.banner == UiState.Banner.RECONNECTING) {
            boolean known = s.connection != null && s.connection.problem != null && s.connection.problem != Problems.Link.NONE;
            return known ? Texts.linkProblem(ctx, s.connection.problem) : ctx.getString(R.string.note_reconnecting_detail);
        }
        String d = Texts.bannerDetail(ctx, s);
        return d == null ? "" : d;
    }
}
