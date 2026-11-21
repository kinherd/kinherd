// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageManager;
import android.content.pm.PermissionInfo;
import android.graphics.Bitmap;
import android.os.IBinder;
import android.os.Looper;
import android.os.RemoteException;
import android.os.SharedMemory;
import android.system.ErrnoException;
import android.system.OsConstants;
import android.util.Log;

import dev.kinherd.app.IGatewayService;

import java.io.IOException;
import java.io.InterruptedIOException;
import java.net.SocketTimeoutException;
import java.nio.ByteBuffer;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;

/**
 * The gateway app on this device, over Binder. Pixels travel as raw ARGB_8888 bytes in {@link SharedMemory}
 * (read-only for the gateway), so there is no JPEG loss. Binds lazily and keeps the binding until {@link #close}.
 */
final class IpcTransport implements Transport {
    static final String PACKAGE = "dev.kinherd.app";
    static final String SERVICE = "dev.kinherd.app.LocalGatewayService";
    static final String PERMISSION = "dev.kinherd.app.permission.USE_GATEWAY";
    static final int MAX_SIDE = 4096;

    private final Context ctx;
    private final List<String> signerPins; // normalised SHA-256 hex pins (any matches), or empty = same signer as this app
    private final GatewayVerifier.PackageFacts facts;
    private volatile String lastReason;
    private final long bindTimeoutMs, callTimeoutMs;
    private final ExecutorService exec = Executors.newCachedThreadPool(r -> {
        Thread t = new Thread(r, "aigateway-ipc");
        t.setDaemon(true);
        return t;
    });
    private volatile IGatewayService service;
    private ServiceConnection conn;   // guarded by this
    private CountDownLatch connected; // guarded by this

    IpcTransport(Context ctx, List<String> signerPins, long bindTimeoutMs, long callTimeoutMs) {
        this.ctx = ctx.getApplicationContext();
        this.signerPins = signerPins == null ? java.util.Collections.<String>emptyList() : signerPins;
        this.facts = new AndroidFacts(this.ctx);
        this.bindTimeoutMs = bindTimeoutMs; this.callTimeoutMs = callTimeoutMs;
    }

    /** PackageManager-backed facts about the gateway package. */
    private static final class AndroidFacts implements GatewayVerifier.PackageFacts {
        private final Context ctx;

        AndroidFacts(Context ctx) { this.ctx = ctx; }

        @Override public boolean installed() {
            try { ctx.getPackageManager().getPackageInfo(PACKAGE, 0); return true; }
            catch (PackageManager.NameNotFoundException e) { return false; }
        }

        @Override public boolean hasSigningCertificateSha256(byte[] sha256) {
            return ctx.getPackageManager().hasSigningCertificate(PACKAGE, sha256, PackageManager.CERT_INPUT_SHA256);
        }

        @Override public boolean sameSignerAsCaller() {
            return ctx.getPackageManager().checkSignatures(ctx.getPackageName(), PACKAGE) == PackageManager.SIGNATURE_MATCH;
        }

        private PermissionInfo perm() {
            try { return ctx.getPackageManager().getPermissionInfo(PERMISSION, 0); }
            catch (PackageManager.NameNotFoundException e) { return null; }
        }

        @Override public String permissionDeclaringPackage() { PermissionInfo p = perm(); return p == null ? null : p.packageName; }

        @Override public int permissionBaseProtection() { PermissionInfo p = perm(); return p == null ? -1 : p.getProtection(); }

        @Override public boolean permissionGranted() { return ctx.checkSelfPermission(PERMISSION) == PackageManager.PERMISSION_GRANTED; }
    }

    @Override public Path path() { return Path.IPC; }

    @Override public String label() { return "ipc"; }

    /** Verifies the installed gateway is genuine ({@link GatewayVerifier}) before every resolution; logs a changed reason once. */
    @Override public String unavailableReason() {
        String why = GatewayVerifier.checkAny(facts, signerPins);
        if (why != null && !why.equals(lastReason)) Log.w("GatewayClient", "same-device IPC skipped: " + why);
        lastReason = why;
        if (why != null) reset();
        return why;
    }

    @Override public List<ModelInfo> models() throws IOException {
        IGatewayService s = bind();
        return Json.models(call(s::listModels), 0, Path.IPC, "ipc");
    }

    @Override public Result run(String modelId, Bitmap bitmap) throws IOException {
        IGatewayService s = bind();
        Bitmap src = bitmap;
        if (src.getConfig() != Bitmap.Config.ARGB_8888) src = src.copy(Bitmap.Config.ARGB_8888, false); // also un-HARDWAREs
        if (src == null) throw new IOException("cannot convert bitmap to ARGB_8888");
        if (Math.max(src.getWidth(), src.getHeight()) > MAX_SIDE) {
            float k = (float) MAX_SIDE / Math.max(src.getWidth(), src.getHeight());
            Bitmap scaled = Bitmap.createScaledBitmap(src, Math.max(1, Math.round(src.getWidth() * k)), Math.max(1, Math.round(src.getHeight() * k)), true);
            if (src != bitmap) src.recycle();
            src = scaled;
        }
        int w = src.getWidth(), h = src.getHeight();
        SharedMemory shm = null;
        try {
            shm = SharedMemory.create("aigateway-pixels", w * h * 4);
            ByteBuffer buf = shm.mapReadWrite();
            try { src.copyPixelsToBuffer(buf); } finally { SharedMemory.unmap(buf); }
            shm.setProtect(OsConstants.PROT_READ);
            SharedMemory pixels = shm;
            return Json.result(call(() -> s.run(modelId, pixels, w, h)), 0, Path.IPC, "ipc");
        } catch (ErrnoException e) {
            throw new IOException("shared memory: " + e.getMessage(), e);
        } finally {
            if (shm != null) shm.close();
            if (src != bitmap) src.recycle();
        }
    }

    private interface Remote {
        String call() throws RemoteException;
    }

    /** Runs a binder call with a timeout; a dead binder drops the binding so the next call rebinds. */
    private String call(Remote r) throws IOException {
        Future<String> f = exec.submit(r::call);
        try {
            return f.get(callTimeoutMs, TimeUnit.MILLISECONDS);
        } catch (TimeoutException e) {
            f.cancel(true);
            throw new SocketTimeoutException("gateway app did not answer within " + callTimeoutMs + " ms");
        } catch (InterruptedException e) {
            f.cancel(true);
            Thread.currentThread().interrupt();
            throw new InterruptedIOException("interrupted");
        } catch (ExecutionException e) {
            Throwable c = e.getCause();
            if (c instanceof RemoteException) reset();
            if (c instanceof SecurityException) throw new GatewayException("forbidden", 0, c.getMessage());
            throw new IOException("IPC failed: " + c, c);
        }
    }

    private synchronized IGatewayService bind() throws IOException {
        String why = GatewayVerifier.checkAny(facts, signerPins); // re-checked right before binding, not only at selection
        if (why != null) throw new GatewayException("not_verified", 0, why);
        IGatewayService s = service;
        if (s != null && s.asBinder().isBinderAlive()) return s;
        if (Looper.myLooper() == Looper.getMainLooper())
            throw new IllegalStateException("GatewayClient blocks: call run()/models() off the main thread");
        if (conn == null) {
            CountDownLatch latch = new CountDownLatch(1);
            ServiceConnection c = new ServiceConnection() {
                @Override public void onServiceConnected(ComponentName n, IBinder b) {
                    if (PACKAGE.equals(n.getPackageName()) && SERVICE.equals(n.getClassName())) {
                        service = IGatewayService.Stub.asInterface(b);
                    } else {
                        Log.w("GatewayClient", "connected to unexpected component " + n.flattenToShortString() + ", ignoring");
                        service = null;
                    }
                    latch.countDown();
                }
                @Override public void onServiceDisconnected(ComponentName n) { service = null; }
                @Override public void onBindingDied(ComponentName n) { reset(); }
                @Override public void onNullBinding(ComponentName n) { latch.countDown(); }
            };
            Intent i = new Intent().setClassName(PACKAGE, SERVICE);
            boolean ok;
            try {
                ok = ctx.bindService(i, Context.BIND_AUTO_CREATE, exec, c);
            } catch (SecurityException e) {
                throw new GatewayException("forbidden", 0, "not allowed to bind the gateway: " + e.getMessage());
            }
            if (!ok) {
                try { ctx.unbindService(c); } catch (Exception ignored) {}
                throw new IOException("gateway service not found (gateway app too old?)");
            }
            conn = c;
            connected = latch;
        }
        try {
            if (!connected.await(bindTimeoutMs, TimeUnit.MILLISECONDS))
                throw new SocketTimeoutException("gateway app did not connect within " + bindTimeoutMs + " ms");
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new InterruptedIOException("interrupted while binding");
        }
        s = service;
        if (s == null) { reset(); throw new IOException("gateway app refused the binding"); }
        return s;
    }

    private synchronized void reset() {
        service = null;
        if (conn != null) { try { ctx.unbindService(conn); } catch (Exception ignored) {} }
        conn = null;
        connected = null;
    }

    @Override public void close() {
        reset();
        exec.shutdownNow();
    }
}
