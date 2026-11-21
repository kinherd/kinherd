// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.util.Random;

public class BackoffTest {
    @Test public void capsDoubleFromOneSecondToOneMinute() {
        Backoff b = Backoff.standard();
        long[] want = {1_000, 2_000, 4_000, 8_000, 16_000, 32_000, 60_000, 60_000};
        for (int i = 0; i < want.length; i++) assertEquals("attempt " + i, want[i], b.capMs(i));
        assertEquals(60_000, b.capMs(1_000));       // no overflow
        assertEquals(6, b.maxAttempt());
    }

    @Test public void jitterStaysBetweenHalfTheCapAndTheCapButNeverBelowOneSecond() {
        Backoff lo = new Backoff(1_000, 60_000, () -> 0.0), hi = new Backoff(1_000, 60_000, () -> 0.999999);
        assertEquals(1_000, lo.delayMs(0));
        assertEquals(1_000, hi.delayMs(0));
        assertEquals(1_000, lo.delayMs(1));
        assertEquals(30_000, lo.delayMs(10));
        assertTrue(hi.delayMs(10) > 59_000 && hi.delayMs(10) <= 60_000);
        Random r = new Random(7);
        Backoff rnd = new Backoff(1_000, 60_000, r::nextDouble);
        for (int a = 0; a < 12; a++)
            for (int k = 0; k < 200; k++) {
                long d = rnd.delayMs(a), cap = rnd.capMs(a);
                assertTrue(a + ": " + d, d >= Math.max(1_000, cap / 2) && d <= cap);
            }
    }

    @Test public void jitterSpreadsNodesApart() {
        Random r = new Random(1);
        Backoff b = new Backoff(1_000, 60_000, r::nextDouble);
        java.util.Set<Long> seen = new java.util.HashSet<>();
        for (int i = 0; i < 20; i++) seen.add(b.delayMs(6));
        assertTrue(seen.size() > 10);
    }

    @Test(expected = IllegalArgumentException.class) public void rejectsBadBounds() { new Backoff(0, 10, Math::random); }
}
