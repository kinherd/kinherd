// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import android.app.Activity;
import android.content.Intent;
import android.graphics.Bitmap;
import android.graphics.BitmapFactory;
import android.os.Bundle;
import android.util.Log;

import dev.kinherd.client.GatewayClient;
import dev.kinherd.client.Result;

import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Debug builds only (src/debug): measures direct vs relay from this device with the real {@link GatewayClient}.
 *
 * <pre>
 * adb shell am start -n dev.kinherd.app.debug/dev.kinherd.app.debug.RouteBenchActivity --es model efficientnet-lite4-int8 --ei n 20 \
 *     --es path auto|direct|relay --es key &lt;client API key&gt; [--es hub https://&lt;hub&gt;] [--es image /sdcard/x.jpg]
 *     [--es routing cheapest|fastest|balanced] [--ef maxPrice 0.02]
 * adb logcat -s aigw-bench ; adb pull /sdcard/Android/data/dev.kinherd.app.debug/files/route-bench.json
 * </pre>
 *
 * The key may instead be pushed to {@code files/bench.key}; the hub defaults to the paired hub from gateway.conf.
 * Paths: {@code auto} = the library default (IPC → direct → relay); {@code direct} = IPC off, direct first (a request
 * that fell back is recorded under the path it really took, "relay"); {@code relay} = IPC and direct off. No fallback,
 * so a failure is recorded as an error. The image defaults to a synthetic 640×480 gradient. Direct requests also
 * record {@code routeMs} (hub route call; 0 with a cached multi-use ticket) and {@code callMs} (the node call), and the
 * summary their p50s next to {@code serverP50} (the gateway's own ms).
 * Debug builds are {@code dev.kinherd.app.debug} (next to the release app), and the client library's IPC binds the release
 * app {@code dev.kinherd.app}, which only takes callers with its signer: from a normal debug build {@code auto} goes
 * direct/relay. To bench IPC, build with {@code -PdebugSameAppId=true} (debug keeps {@code dev.kinherd.app}).
 * Guarded by the DUMP permission: only adb can start it.
 */
public final class RouteBenchActivity extends Activity {
    static final String TAG = "aigw-bench";
    private volatile String routing;
    private volatile double maxPrice = -1;

    @Override protected void onCreate(Bundle b) {
        super.onCreate(b);
        Intent i = getIntent();
        String model = i.getStringExtra("model"), path = i.getStringExtra("path"), key = i.getStringExtra("key"),
                hub = i.getStringExtra("hub"), image = i.getStringExtra("image");
        int n = Math.max(1, Math.min(1000, i.getIntExtra("n", 20)));
        routing = i.getStringExtra("routing");
        maxPrice = i.getFloatExtra("maxPrice", -1f);
        File dir = getExternalFilesDir(null);
        new Thread(() -> run(dir, model == null ? "efficientnet-lite4-int8" : model, path == null ? "auto" : path, n, key, hub, image),
                "route-bench").start();
        finish();
    }

    private void run(File dir, String model, String mode, int n, String key, String hub, String image) {
        try {
            if (key == null) {
                File f = new File(dir, "bench.key");
                if (f.isFile()) key = new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8).trim();
            }
            if (hub == null) {
                File conf = new File(dir, "gateway.conf");
                if (conf.isFile()) hub = BenchStats.hubBase(new String(Files.readAllBytes(conf.toPath()), StandardCharsets.UTF_8));
            }
            if (key == null || hub == null) { Log.e(TAG, "need --es key (or files/bench.key) and a paired wss/https hub (or --es hub)"); return; }
            if (!mode.equals("auto") && !mode.equals("direct") && !mode.equals("relay")) { Log.e(TAG, "path must be auto, direct or relay"); return; }
            Bitmap bmp = image != null ? BitmapFactory.decodeFile(image) : sample();
            if (bmp == null) { Log.e(TAG, "cannot decode " + image); return; }
            BenchStats stats = new BenchStats();
            Log.i(TAG, "start model=" + model + " n=" + n + " path=" + mode + " hub=" + hub);
            GatewayClient.Builder gb = GatewayClient.builder(this).addHub(hub, key).ipc(mode.equals("auto")).direct(!mode.equals("relay"));
            if (routing != null) gb.routing(routing);
            if (maxPrice >= 0) gb.maxPrice(maxPrice);
            try (GatewayClient gw = gb.build()) {
                for (int k = 0; k < n; k++) {
                    long t0 = System.nanoTime();
                    try {
                        Result r = gw.run(model, bmp);
                        long ms = (System.nanoTime() - t0) / 1_000_000;
                        JSONObject o = stats.ok(k, r.path().wire(), ms, r.servedBy(), r.gateway(), r.ms(), r.routeMs(), r.callMs());
                        o.put("reason", r.reason()).put("price", r.price() == null ? JSONObject.NULL : r.price())
                                .put("charged", r.charged() == null ? JSONObject.NULL : r.charged());
                        Log.i(TAG, o.toString());
                    } catch (Exception e) {
                        JSONObject o = stats.error(k, (System.nanoTime() - t0) / 1_000_000, String.valueOf(e.getMessage()));
                        Log.w(TAG, o.toString());
                    }
                }
            }
            JSONObject out = new JSONObject().put("model", model).put("n", n).put("mode", mode).put("hub", hub)
                    .put("at", System.currentTimeMillis() / 1000).put("summary", stats.summary()).put("requests", stats.requests());
            try (FileOutputStream f = new FileOutputStream(new File(dir, "route-bench.json"))) {
                f.write(out.toString(2).getBytes(StandardCharsets.UTF_8));
            }
            Log.i(TAG, "summary " + stats.summary());
        } catch (Throwable t) {
            Log.e(TAG, "benchmark failed", t);
        }
    }

    /** A deterministic 640×480 colour gradient (no bundled asset needed). */
    static Bitmap sample() {
        int w = 640, h = 480;
        int[] px = new int[w * h];
        for (int y = 0; y < h; y++)
            for (int x = 0; x < w; x++) px[y * w + x] = 0xff000000 | ((x * 255 / w) << 16) | ((y * 255 / h) << 8) | (((x + y) * 255 / (w + h)) & 0xff);
        return Bitmap.createBitmap(px, w, h, Bitmap.Config.ARGB_8888);
    }
}
