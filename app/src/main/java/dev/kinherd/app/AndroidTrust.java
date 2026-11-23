// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;

import dev.kinherd.app.config.TrustEdits;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Applies the hub's {@code {"type":"trust"}} frames (signed publisher key rotation, docs/RECIPES.md): the new
 * {@code trustedPublishers} and serial go into gateway.conf in one atomic write, then the core reloads so packages
 * and recipes are verified with the new keys. Runs on the recipe worker, before any recipe that follows the frame.
 * Every applied or refused update is written to gateway.log.
 */
final class AndroidTrust {
    private static final long RELOAD_WAIT_MS = 2 * 60_000L;

    private AndroidTrust() {}

    static void apply(Context app, String frame) {
        GatewayLog log = CoreHolder.log(app);
        try {
            File conf = new File(app.getExternalFilesDir(null), "gateway.conf");
            if (!conf.isFile()) return;
            String vault = CoreHolder.vault(app).get();
            TrustEdits.Result[] res = new TrustEdits.Result[1];
            dev.kinherd.app.config.ConfFile.edit(conf, text -> { // under the gateway.conf lock
                res[0] = TrustEdits.apply(text, frame, System.currentTimeMillis(), vault, android.os.Build.MODEL);
                return res[0].text;
            });
            TrustEdits.Result r = res[0];
            for (String l : r.log) log.line(l);
            if (r.text == null) return;
            CoreHolder.recipes(app).trustChanged(); // queued behind this frame on the recipe worker
            GatewayCore old = CoreHolder.current();
            CoreHolder.reload(app);
            CoreHolder.awaitReplaced(old, RELOAD_WAIT_MS);
        } catch (Exception e) {
            log.line("trust update not applied: " + e);
        }
    }
}
