// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Set;
import java.util.TreeSet;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Every view id a fragment looks up must exist in the TV layout too: HomeFragment's findViewById(...) on a card that only
 * the phone layout has returns null and crashes the TV build (node-v0.2.1 on the TCL TV: card_jobs).
 */
public class LayoutParityTest {
    private static final Pattern ID = Pattern.compile("android:id=\"@\\+id/(card_[a-z_0-9]+)\""); // dashboard cards (the phone-only pull-to-refresh container is intentional)

    private static String read(String dir, String file) throws IOException {
        Path base = Paths.get("src/main/res");
        if (!Files.isDirectory(base)) base = Paths.get("app/src/main/res");
        return new String(Files.readAllBytes(base.resolve(dir).resolve(file)), "UTF-8");
    }

    private static Set<String> ids(String dir, String file) throws IOException {
        Matcher m = ID.matcher(read(dir, file));
        Set<String> out = new TreeSet<>();
        while (m.find()) out.add(m.group(1));
        return out;
    }

    private static void sameIds(String file) throws IOException {
        assertEquals(file + ": the phone and TV layouts must declare the same cards",
                ids("layout", file), ids("layout-television", file));
    }

    @Test public void homeLayoutsMatch() throws IOException { sameIds("fragment_home.xml"); }

    /** The banner counts seconds in its detail: a live region around that is read out every second. */
    @Test public void onlyTheBannersTitleIsALiveRegion() throws IOException {
        Matcher live = Pattern.compile("<[\\w.]+[^<>]*android:accessibilityLiveRegion=[^<>]*>").matcher(read("layout", "card_banner.xml"));
        assertTrue(live.find());
        assertTrue(live.group(), live.group().contains("@+id/banner_title"));
        assertFalse(live.find());
    }
}
