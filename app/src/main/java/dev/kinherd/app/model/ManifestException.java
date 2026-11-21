// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.util.Collections;
import java.util.List;

/** A model manifest failed validation. {@link #problems()} lists every problem found, not just the first. */
public final class ManifestException extends Exception {
    private final List<String> problems;

    public ManifestException(List<String> problems) {
        super(String.join("; ", problems));
        this.problems = Collections.unmodifiableList(problems);
    }

    public ManifestException(String problem) { this(Collections.singletonList(problem)); }

    /** Human-readable problems, e.g. {@code "input.size: must be 1..4096"}. */
    public List<String> problems() { return problems; }
}
