// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;
import org.w3c.dom.Document;
import org.w3c.dom.Element;
import org.w3c.dom.NodeList;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.HashMap;
import java.util.Map;

import javax.xml.parsers.DocumentBuilderFactory;

/** The app's words: buttons they name exist, and they promise nothing that is not there. */
public class StringsTest {
    private static final Path REPO = Files.isDirectory(Paths.get("src/main/res")) ? Paths.get("..") : Paths.get(".");

    /** The strings and plurals of a values folder by name (plurals: their forms, one after the other). */
    private static Map<String, String> strings(Path file) throws Exception {
        Document d = DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(file.toFile());
        Map<String, String> out = new HashMap<>();
        for (String tag : new String[]{"string", "plurals"}) {
            NodeList l = d.getElementsByTagName(tag);
            for (int i = 0; i < l.getLength(); i++) {
                Element e = (Element) l.item(i);
                if (!"false".equals(e.getAttribute("translatable"))) out.put(e.getAttribute("name"), e.getTextContent().replace("\\'", "'"));
            }
        }
        return out;
    }

    private static Path values(String dir) { return REPO.resolve("app/src/main/res").resolve(dir).resolve("strings.xml"); }

    private final Map<String, String> app = strings(values("values"));

    public StringsTest() throws Exception {}

    @Test public void namedButtonsExist() throws Exception {
        String devices = new String(Files.readAllBytes(REPO.resolve("server/internal/server/web/account/devices.html")), StandardCharsets.UTF_8);
        for (String name : new String[]{"Devices", "Pair with a QR code"}) { // the account page
            assertTrue(name, app.get("welcome_footnote").contains(name));
            assertTrue(name, devices.contains(">" + name + "<"));
        }
        for (String hint : new String[]{"pair_find_chosen", "pair_code_required"}) assertTrue(hint, app.get(hint).contains(app.get("pair_device_code_button")));
        for (String hint : new String[]{"recipe_wait_unmetered", "recipe_retries", "recipe_try_again"}) assertTrue(hint, app.get(hint).contains(app.get("recipe_apply")));
    }

    /** Automatic recipes do not download on mobile data: where they are turned on says so. */
    @Test public void automaticRecipesNameTheNetworkTheyWaitFor() {
        for (String name : new String[]{"auto_confirm_body", "settings_auto_apply_summary", "recipe_wait_unmetered"})
            assertTrue(name, app.get(name).contains("unmetered network"));
    }

    @Test public void nothingIsPaidOut() {
        app.forEach((name, text) -> assertFalse(name, text.toLowerCase(java.util.Locale.ROOT).contains("payout") || text.contains("pay you")));
    }

    /** A request that came over the internet did not go through Kinherd Cloud. */
    @Test public void onlyTheProductIsCalledCloud() {
        app.forEach((name, text) -> assertFalse(name, text.replace("Kinherd Cloud", "").toLowerCase(java.util.Locale.ROOT).contains("cloud")));
    }

    @Test public void everyLanguageHasEveryString() throws Exception {
        for (File dir : REPO.resolve("app/src/main/res").toFile().listFiles())
            if (values(dir.getName()).toFile().isFile()) assertEquals(dir.getName(), app.keySet(), strings(values(dir.getName())).keySet());
    }
}
