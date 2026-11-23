// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.update;

import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

/** A hub (or Kinherd Cloud) without a release store answers 404: "no updates here", not an error (A3-09). */
public class NoReleasesTest {
    @Test public void only404MeansNoReleases() {
        assertTrue(AppUpdate.noReleases(404));
        assertFalse(AppUpdate.noReleases(200));
        assertFalse(AppUpdate.noReleases(500));
        assertFalse(AppUpdate.noReleases(403));
    }
}
