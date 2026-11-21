// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.util.Arrays;
import java.util.List;

/**
 * Integrity / authenticity check run on every package before it is offered to clients. Implementations throw
 * {@link VerificationException} to reject a package; a rejected package is skipped and reported, never loaded.
 */
public interface PackageVerifier {

    void verify(ModelPackage pkg) throws VerificationException;

    /** Runs verifiers in order; the first failure rejects the package. */
    static PackageVerifier all(PackageVerifier... vs) {
        List<PackageVerifier> list = Arrays.asList(vs);
        return pkg -> { for (PackageVerifier v : list) v.verify(pkg); };
    }

    /** Thrown when a package must not be served. */
    final class VerificationException extends Exception {
        public VerificationException(String msg) { super(msg); }
    }
}
