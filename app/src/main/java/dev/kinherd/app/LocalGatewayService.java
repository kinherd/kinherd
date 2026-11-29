// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.Service;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.graphics.Bitmap;
import android.os.Binder;
import android.os.IBinder;
import android.os.SharedMemory;
import android.system.ErrnoException;

import dev.kinherd.app.api.ApiError;

import java.io.IOException;
import java.nio.ByteBuffer;

/**
 * Same-device API over Binder ({@link IGatewayService}). Exported, but only apps holding the signature permission
 * {@link #PERMISSION} (dev.kinherd.app.permission.USE_GATEWAY in release builds) can bind (enforced by the manifest
 * and again per call); pixels are limited to
 * {@value dev.kinherd.app.api.GatewayApi#MAX_LOCAL_SIDE} on each side. It shares the process's single
 * {@link GatewayCore} with {@link GatewayService} through {@link CoreHolder} and works without Wi-Fi: binding starts
 * the core without the HTTPS server. Requests are audited and counted under the calling app's package name.
 */
public class LocalGatewayService extends Service {
    public static final String PERMISSION = BuildConfig.APPLICATION_ID + ".permission.USE_GATEWAY"; // the manifest's ${applicationId}.permission.USE_GATEWAY
    /** How long a call waits for the core to finish starting (hashing models on first start can take a while). */
    private static final long START_WAIT_MS = 30_000;
    /** True while at least one app is bound, for the status screen. */
    static volatile boolean bound;

    private final IGatewayService.Stub binder = new IGatewayService.Stub() {
        @Override public String listModels() {
            String pkg = caller();
            GatewayCore c = core();
            return c == null ? notReady() : c.api.localModels(pkg).body;
        }

        @Override public String run(String modelId, SharedMemory pixels, int width, int height) {
            String pkg = caller();
            try {
                GatewayCore c = core();
                if (c == null) return notReady();
                long size = pixels == null ? 0 : pixels.getSize();
                return c.api.localRun(pkg, modelId, width, height, size, () -> toBitmap(pixels, width, height)).body;
            } finally {
                if (pixels != null) pixels.close();
            }
        }
    };

    /** Calling app's package (first package of the calling uid); also enforces the permission. */
    private String caller() {
        if (checkCallingPermission(PERMISSION) != PackageManager.PERMISSION_GRANTED) throw new SecurityException("requires " + PERMISSION);
        int uid = Binder.getCallingUid();
        String[] pkgs = getPackageManager().getPackagesForUid(uid);
        return pkgs == null || pkgs.length == 0 ? "uid-" + uid : pkgs[0];
    }

    private static GatewayCore core() {
        try { return CoreHolder.await(START_WAIT_MS); }
        catch (InterruptedException e) { Thread.currentThread().interrupt(); return null; }
    }

    private static String notReady() {
        String err = CoreHolder.error();
        return ApiError.UNAVAILABLE.json(err == null ? "gateway is starting, retry shortly" : "gateway failed to start: " + err);
    }

    /** Copies the caller's raw ARGB_8888 bytes into a new Bitmap, exactly as {@code Bitmap.copyPixelsToBuffer} wrote them. */
    static Bitmap toBitmap(SharedMemory shm, int width, int height) throws IOException {
        ByteBuffer buf;
        try { buf = shm.mapReadOnly(); }
        catch (ErrnoException e) { throw new IOException("cannot map shared memory: " + e.getMessage()); }
        try {
            buf.limit((int) ((long) width * height * 4)); // validated against the size and the 4096 x 4096 limit
            Bitmap b = Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888);
            b.copyPixelsFromBuffer(buf);
            return b;
        } finally {
            SharedMemory.unmap(buf);
        }
    }

    @Override public void onCreate() {
        super.onCreate();
        CoreHolder.acquire(this);
    }

    @Override public IBinder onBind(Intent intent) {
        bound = true; // Android calls onBind once per intent and caches the binder for later clients
        return binder;
    }

    @Override public boolean onUnbind(Intent intent) {
        bound = false; // called once, after the last client unbinds
        return false;
    }

    @Override public void onDestroy() {
        CoreHolder.release();
        super.onDestroy();
    }
}
