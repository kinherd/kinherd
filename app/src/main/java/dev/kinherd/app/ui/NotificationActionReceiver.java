// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

import dev.kinherd.app.GatewayActions;

/** The ongoing notification's "Pause serving" button (not exported: only our own PendingIntent reaches it). */
public final class NotificationActionReceiver extends BroadcastReceiver {
    @Override public void onReceive(Context c, Intent i) {
        if (GatewayNotification.ACTION_PAUSE.equals(i.getAction())) GatewayActions.setServing(c, false);
    }
}
