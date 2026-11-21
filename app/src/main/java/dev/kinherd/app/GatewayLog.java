// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import java.io.File;
import java.io.FileWriter;
import java.text.SimpleDateFormat;
import java.util.Date;
import java.util.Locale;

/** Append-only request/event log in the app's files dir (readable over adb), trimmed at ~1 MB. */
final class GatewayLog {
    private final File f;
    private final SimpleDateFormat fmt = new SimpleDateFormat("dd.MM HH:mm:ss", Locale.ROOT);

    GatewayLog(File dir) { f = new File(dir, "gateway.log"); }

    synchronized void line(String s) {
        try {
            if (f.length() > 1_000_000) { File old = new File(f.getPath() + ".1"); old.delete(); f.renameTo(old); }
            try (FileWriter w = new FileWriter(f, true)) { w.write(fmt.format(new Date()) + "  " + s + "\n"); }
        } catch (Exception ignored) {}
    }
}
