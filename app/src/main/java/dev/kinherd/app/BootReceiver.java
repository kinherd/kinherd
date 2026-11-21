// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/** Restarts the gateway after a reboot (or app update) if it was running when the device went down. */
public class BootReceiver extends BroadcastReceiver {
    @Override public void onReceive(Context c, Intent i) {
        String a = i.getAction();
        if (!Intent.ACTION_BOOT_COMPLETED.equals(a) && !Intent.ACTION_MY_PACKAGE_REPLACED.equals(a)) return;
        if (GatewayPrefs.enabled(c)) c.startForegroundService(new Intent(c, GatewayService.class));
    }
}
