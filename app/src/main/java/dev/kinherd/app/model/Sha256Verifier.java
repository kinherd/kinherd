// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Checks that the model file's SHA-256 matches the manifest. Hashing a 600 MB model takes seconds on a phone, so a
 * successful check is remembered in {@code .verified} next to the model ({@code sha256 size mtime}); the file is only
 * re-hashed when its size or modification time changes, or the manifest's hash changes.
 */
public final class Sha256Verifier implements PackageVerifier {
    static final String STAMP = ".verified";

    @Override public void verify(ModelPackage pkg) throws VerificationException {
        File f = pkg.modelFile;
        if (!f.isFile()) throw new VerificationException("model file missing: " + pkg.manifest.file);
        String want = pkg.manifest.sha256;
        String stampLine = want + " " + f.length() + " " + f.lastModified();
        File stamp = new File(pkg.dir, STAMP);
        if (stampLine.equals(read(stamp))) return;
        String got;
        try { got = Hashing.sha256Hex(f); }
        catch (IOException e) { throw new VerificationException("cannot read model file: " + e.getMessage()); }
        if (!got.equals(want)) throw new VerificationException("sha256 mismatch: manifest " + abbrev(want) + ", file " + abbrev(got));
        try { Files.write(stamp.toPath(), stampLine.getBytes(StandardCharsets.UTF_8)); } catch (IOException ignored) {}
    }

    private static String read(File f) {
        try { return f.isFile() ? new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8).trim() : null; }
        catch (IOException e) { return null; }
    }

    private static String abbrev(String h) { return h.length() > 12 ? h.substring(0, 12) + "…" : h; }
}
