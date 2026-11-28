// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;

import org.junit.Test;

import java.util.List;

public class CpuMaskTest {
    @Test public void parsesRangesAndLists() {
        assertEquals(List.of(4, 5, 6, 7), CpuMask.cpus("4-7"));
        assertEquals(List.of(6, 7), CpuMask.cpus("6,7"));
        assertEquals(List.of(0, 1, 4, 5, 6, 7), CpuMask.cpus("0-1,4-7"));
        assertEquals(List.of(63), CpuMask.cpus("63"));
    }

    @Test public void refusesAnythingElse() {
        for (String s : new String[]{null, "", " 4-7", "4-7 ", "4..7", "7-4", "4-4", "64", "0-64", "4,4", "6,4", "4-7,5", "a", "4-", "-4", ",4", "4,", "007", "1-2-3"})
            assertNull(s, CpuMask.cpus(s));
    }
}
