// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import dev.kinherd.app.trust.CanonicalJson;
import dev.kinherd.app.trust.TrustedPublishers;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Map;

/**
 * Publisher signatures on installed packages: {@code "signature": {"keyId", "sig"}} in manifest.json, an Ed25519
 * signature over the canonical manifest without {@code "signature"} (docs/MODEL_PACKAGE.md, *Signatures*). The
 * manifest holds the model's {@code sha256}, which {@link Sha256Verifier} checks, so the signature covers the model.
 *
 * <ul>
 *   <li>a {@code "signature"} naming any key: the key must be trusted and the signature must verify, else the
 *       package is rejected (also with {@code "requireSignature": false}: a removed publisher key stops it);</li>
 *   <li>legacy {@code publicKeyId}/{@code sig}, or unsigned: accepted only with {@code "requireSignature": false}
 *       (the default, for hand-installed packages).</li>
 * </ul>
 * Packages the node downloads from its hub are always verified at install time, whatever {@code requireSignature} says.
 */
public final class SignatureVerifier implements PackageVerifier {
    private final boolean requireSignature;
    private final TrustedPublishers trusted;

    public SignatureVerifier(boolean requireSignature) { this(requireSignature, TrustedPublishers.NONE); }

    public SignatureVerifier(boolean requireSignature, TrustedPublishers trusted) {
        this.requireSignature = requireSignature;
        this.trusted = trusted == null ? TrustedPublishers.NONE : trusted;
    }

    @Override public void verify(ModelPackage pkg) throws VerificationException {
        Map<String, Object> doc;
        try { // the strict parse every signature check uses: exact field names, duplicate keys refused
            doc = CanonicalJson.parseObject(new String(Files.readAllBytes(new File(pkg.dir, ModelRegistry.MANIFEST).toPath()), StandardCharsets.UTF_8));
        } catch (IOException | CanonicalJson.JsonException e) {
            throw new VerificationException("cannot read manifest for its signature: " + e.getMessage());
        }
        if (doc.containsKey("signature")) { // names a key: it must be trusted and verify, whatever requireSignature says
            try { trusted.verify(doc); }
            catch (TrustedPublishers.SignatureException e) { throw new VerificationException("signature: " + e.getMessage()); }
            return;
        }
        if (!requireSignature) return;
        if (pkg.manifest.sig != null) throw new VerificationException("legacy publicKeyId/sig signature not supported; sign with \"signature\": {keyId, sig}");
        throw new VerificationException("unsigned package (signatures required)");
    }
}
