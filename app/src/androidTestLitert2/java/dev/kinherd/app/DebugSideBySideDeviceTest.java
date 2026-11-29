// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import android.content.ComponentName;
import android.content.Context;
import android.content.pm.PackageManager;
import android.content.pm.PermissionInfo;
import android.content.pm.ServiceInfo;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import org.junit.Test;
import org.junit.runner.RunWith;

/**
 * A debug build is dev.kinherd.app.debug with its own USE_GATEWAY permission, so it installs next to the release app
 * (dev.kinherd.app, another signer) instead of replacing it or clashing on the permission.
 */
@RunWith(AndroidJUnit4.class)
public class DebugSideBySideDeviceTest {
    @Test public void debugBuildHasItsOwnIdAndPermission() throws Exception {
        Context c = InstrumentationRegistry.getInstrumentation().getTargetContext();
        assertEquals(BuildConfig.APPLICATION_ID, c.getPackageName());
        // dev.kinherd.app.debug, unless built with -PdebugSameAppId=true (then dev.kinherd.app, as before)
        assertTrue(c.getPackageName(), c.getPackageName().equals("dev.kinherd.app.debug") || c.getPackageName().equals("dev.kinherd.app"));
        assertEquals(c.getPackageName() + ".permission.USE_GATEWAY", LocalGatewayService.PERMISSION);
        PackageManager pm = c.getPackageManager();
        PermissionInfo p = pm.getPermissionInfo(LocalGatewayService.PERMISSION, 0);
        assertEquals(c.getPackageName(), p.packageName); // declared by this app
        ServiceInfo s = pm.getServiceInfo(new ComponentName(c, LocalGatewayService.class), 0);
        assertEquals(LocalGatewayService.PERMISSION, s.permission); // the manifest guards the service with it
    }
}
