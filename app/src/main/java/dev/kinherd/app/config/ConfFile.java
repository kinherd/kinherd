// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.util.concurrent.atomic.AtomicLong;

/**
 * The single owner of gateway.conf edits. Pairing, Trust, settings, recipe {@code node.config} merges and hub trust
 * frames run on different threads; each edit re-reads the file inside one lock, computes the new text from what is on
 * disk now and writes it atomically, so no edit is lost to another one that read the file a moment earlier (the
 * atomic rename alone prevents a torn file, not a lost update). {@link #version()} changes with every write made
 * here, so readers can tell a changed file without trusting timestamps.
 */
public final class ConfFile {
    private ConfFile() {}

    /** Computes the new config text from the current one ("" when the file is missing); null leaves the file alone. */
    public interface Editor { String edit(String current) throws Exception; }

    private static final Object LOCK = new Object();
    private static final AtomicLong VERSION = new AtomicLong();

    /** The file's text, or "" when it does not exist. */
    public static String read(File f) throws IOException {
        return f.isFile() ? new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8) : "";
    }

    /**
     * Runs {@code e} on the current text under the lock and writes its answer (when non-null and different).
     * Returns the text now on disk.
     */
    public static String edit(File f, Editor e) throws Exception {
        synchronized (LOCK) {
            String cur = read(f);
            String next = e.edit(cur);
            if (next == null || next.equals(cur)) return cur;
            writeAtomically(f, next, true);
            VERSION.incrementAndGet();
            return next;
        }
    }

    /**
     * A change key for a cache of the file: this process's write counter plus the file's (exists, modification time,
     * length) as a tuple, so two different states never collide the way {@code lastModified ^ length} can.
     */
    public static String stamp(File f) { return stamp(version(), f.isFile(), f.lastModified(), f.length()); }

    static String stamp(long version, boolean exists, long lastModified, long length) {
        return exists ? version + ":" + lastModified + ":" + length : version + ":-";
    }

    /** Increments with every write through {@link #edit}. */
    public static long version() { return VERSION.get(); }

    /**
     * Write to {@code .tmp}, then rename over the file. {@code sync}: the bytes are on the disk before the rename, so a
     * device that loses power keeps the old file or the new one; not needed for what the hub tells the node again.
     */
    public static void writeAtomically(File f, String text, boolean sync) throws IOException {
        File tmp = new File(f.getPath() + ".tmp");
        try (FileOutputStream out = new FileOutputStream(tmp)) {
            out.write(text.getBytes(StandardCharsets.UTF_8));
            if (sync) out.getFD().sync();
        }
        Files.move(tmp.toPath(), f.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
    }
}
