// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Checks that the model file's SHA-256 matches the manifest. Hashing a 600 MB model takes seconds on a phone, so a
 * successful check is remembered in {@code .verified} next to the model ({@code sha256 size mtime}); the file is only
 * re-hashed when its size or modification time changes, or the manifest's hash changes. A chat package's LoRA adapter
 * ({@code llm.lora}) is checked the same way against its signed {@code files[]} hash, remembered in {@code .verified-lora},
 * and its MTP drafter ({@code llm.mtp}) in {@code .verified-mtp}.
 */
public final class Sha256Verifier implements PackageVerifier {
    static final String STAMP = ".verified", LORA_STAMP = ".verified-lora", MTP_STAMP = ".verified-mtp";

    @Override public void verify(ModelPackage pkg) throws VerificationException {
        File f = pkg.modelFile;
        if (!f.isFile()) throw new VerificationException("model file missing: " + pkg.manifest.file);
        String want = pkg.manifest.sha256;
        String stampLine = want + " " + f.length() + " " + f.lastModified();
        File stamp = new File(pkg.dir, STAMP);
        if (!stampLine.equals(read(stamp))) check(f, want, stamp, stampLine, "model file", "");
        if (pkg.manifest.isChat() && pkg.manifest.llm.lora != null) {
            File a = new File(pkg.dir, pkg.manifest.llm.lora);
            if (!a.isFile()) throw new VerificationException("LoRA adapter file missing: " + pkg.manifest.llm.lora);
            String aw = pkg.manifest.llm.loraSha256;
            String aLine = aw + " " + a.length() + " " + a.lastModified();
            File aStamp = new File(pkg.dir, LORA_STAMP);
            if (!aLine.equals(read(aStamp))) check(a, aw, aStamp, aLine, "LoRA adapter " + pkg.manifest.llm.lora, "LoRA adapter " + pkg.manifest.llm.lora + ": ");
        }
        if (pkg.manifest.isChat() && pkg.manifest.llm.mtp != null) {
            File d = new File(pkg.dir, pkg.manifest.llm.mtp);
            if (!d.isFile()) throw new VerificationException("MTP drafter file missing: " + pkg.manifest.llm.mtp);
            String dw = pkg.manifest.llm.mtpSha256;
            String dLine = dw + " " + d.length() + " " + d.lastModified();
            File dStamp = new File(pkg.dir, MTP_STAMP);
            if (!dLine.equals(read(dStamp))) check(d, dw, dStamp, dLine, "MTP drafter " + pkg.manifest.llm.mtp, "MTP drafter " + pkg.manifest.llm.mtp + ": ");
        }
    }

    private static void check(File f, String want, File stamp, String stampLine, String what, String prefix) throws VerificationException {
        String got;
        try { got = Hashing.sha256Hex(f); }
        catch (IOException e) { throw new VerificationException("cannot read " + what); }
        if (!got.equals(want)) throw new VerificationException(prefix + "sha256 mismatch: manifest " + abbrev(want) + ", file " + abbrev(got));
        try { Files.write(stamp.toPath(), stampLine.getBytes(StandardCharsets.UTF_8)); } catch (IOException ignored) {}
    }

    private static String read(File f) {
        try { return f.isFile() ? new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8).trim() : null; }
        catch (IOException e) { return null; }
    }

    private static String abbrev(String h) { return h.length() > 12 ? h.substring(0, 12) + "…" : h; }
}
