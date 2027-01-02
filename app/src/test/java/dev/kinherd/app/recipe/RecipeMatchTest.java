// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONObject;
import org.junit.Test;

import java.util.List;

/** Version constraints, expectations and recipe matching (same semantics as the hub's recipe.Score). */
public class RecipeMatchTest {
    static final DeviceFacts TV = new DeviceFacts("TCL", "Smart TV Pro", "Mediatek MT9638", "Android 11 (API 30)", "11", 30,
            List.of("armeabi-v7a", "armeabi"), 1900);
    static final DeviceFacts PHONE = DeviceFacts.of(json("{\"manufacturer\":\"Google\",\"model\":\"Pixel 7 Pro\",\"soc\":\"Google Tensor G2\","
            + "\"os\":\"Android 16 (API 36)\",\"ramMB\":11683,\"abi\":[\"arm64-v8a\",\"armeabi-v7a\"]}"));

    static JSONObject json(String s) { try { return new JSONObject(s); } catch (Exception e) { throw new RuntimeException(e); } }

    static Recipe recipe(String match) throws Exception {
        return Recipe.parse("{\"schema\":1,\"id\":\"r\",\"version\":1,\"title\":\"R\",\"match\":" + match + ",\"node\":{\"adapter\":\"android\"}}");
    }

    @Test public void theSignerIsReadAsTheVerifierReadsIt() throws Exception {
        String signed = dev.kinherd.app.trust.TestKeys.sign("{\"schema\":1,\"id\":\"r\",\"version\":1,\"title\":\"R\",\"match\":{},\"node\":{\"adapter\":\"android\"}}");
        String id = dev.kinherd.app.trust.Ed25519.keyId(dev.kinherd.app.trust.TestKeys.PUBLIC);
        Recipe r = Recipe.parse(signed.replace(id, " " + id.toUpperCase(java.util.Locale.ROOT)));
        assertEquals(id, dev.kinherd.app.trust.TestKeys.trusted().verify(r.doc));
        assertEquals(id, r.signedBy);
    }

    @Test public void versionConstraints() {
        assertTrue(VersionConstraint.parse(">=14").allows("14"));
        assertTrue(VersionConstraint.parse(">=14").allows("16.1"));
        assertFalse(VersionConstraint.parse(">=14").allows("13.9"));
        assertTrue(VersionConstraint.parse(">=11,<14").allows("Android 11"));
        assertFalse(VersionConstraint.parse(">=11,<14").allows("14"));
        assertTrue(VersionConstraint.parse("=14").allows("14.1"));
        assertTrue(VersionConstraint.parse("14").allows("14.0.2"));
        assertFalse(VersionConstraint.parse("14").allows("15"));
        assertTrue(VersionConstraint.parse("<=14").allows("14.3"));
        assertFalse(VersionConstraint.parse(">14").allows("14.3"));
        assertTrue(VersionConstraint.parse(">14").allows("15"));
        assertFalse(VersionConstraint.parse("!=15").allows("15.1"));
        assertTrue(VersionConstraint.parse("^14").allows("14.9"));
        assertFalse(VersionConstraint.parse("^14").allows("15"));
        assertTrue(VersionConstraint.parse("~14.1").allows("14.1.5"));
        assertFalse(VersionConstraint.parse("~14.1").allows("14.2"));
        assertFalse(VersionConstraint.parse(">=14").allows(""));
        for (String bad : new String[]{"", ">=", ">=fourteen", ">=14,"})
            try { VersionConstraint.parse(bad); fail(bad); } catch (IllegalArgumentException expected) {}
    }

    @Test public void expectations() {
        Expectation e = Expectation.parse("<40");
        assertTrue(e.holds(39.9));
        assertFalse(e.holds(40));
        assertFalse(e.holds(Double.NaN));
        assertTrue(Expectation.parse("<=2000").holds(2000));
        assertTrue(Expectation.parse(" > 0.9 ").holds(0.95));
        assertTrue(Expectation.parse(">=5ms").holds(5));
        assertEquals("<40", e.toString());
        for (String bad : new String[]{"40", "<", "<abc", "=40", ""})
            try { Expectation.parse(bad); fail(bad); } catch (IllegalArgumentException expected) {}
    }

    @Test public void matchesByModelSocOsAbiAndRam() throws Exception {
        Recipe r = recipe("{\"manufacturer\":\"tcl\",\"model\":\"Smart TV*\",\"soc\":[\"MT9638\",\"MT9612\"],\"os\":{\"android\":\">=11\",\"sdk\":\">=30\"},"
                + "\"abi\":[\"armeabi-v7a\"],\"minRamMB\":1500}");
        assertNull(RecipeMatcher.mismatch(r, TV));
        assertTrue(RecipeMatcher.mismatch(r, PHONE).startsWith("manufacturer"));
    }

    @Test public void eachFieldCanReject() throws Exception {
        assertTrue(RecipeMatcher.mismatch(recipe("{\"soc\":[\"Tensor\"]}"), TV).startsWith("soc"));
        assertNull(RecipeMatcher.mismatch(recipe("{\"soc\":\"tensor g2\"}"), PHONE));
        assertTrue(RecipeMatcher.mismatch(recipe("{\"os\":{\"android\":\">=14\"}}"), TV).startsWith("os.android"));
        assertNull(RecipeMatcher.mismatch(recipe("{\"os\":{\"android\":\">=14\"}}"), PHONE)); // from "Android 16 (API 36)"
        assertTrue(RecipeMatcher.mismatch(recipe("{\"os\":{\"linux\":\">=5\"}}"), TV).contains("android"));
        assertTrue(RecipeMatcher.mismatch(recipe("{\"abi\":[\"arm64-v8a\"]}"), TV).startsWith("abi"));
        assertNull(RecipeMatcher.mismatch(recipe("{\"abi\":[\"x86\",\"armeabi-v7a\"]}"), PHONE)); // any supported ABI
        assertTrue(RecipeMatcher.mismatch(recipe("{\"minRamMB\":4096}"), TV).startsWith("minRamMB"));
        assertNull(RecipeMatcher.mismatch(recipe("{}"), TV));
        assertTrue(RecipeMatcher.mismatch(recipe("{\"model\":\"Pixel [0-6]*\"}"), PHONE).startsWith("model"));
        assertNull(RecipeMatcher.mismatch(recipe("{\"model\":\"Pixel [7-9]*\"}"), PHONE));
    }

    @Test public void parseValidatesAndAcceptsStringOrList() throws Exception {
        Recipe r = Recipe.parse("{\"schema\":1,\"id\":\"tv-mt9638\",\"version\":3,\"title\":\"TCL TV NPU\",\"match\":{\"soc\":\"MT9638\"},"
                + "\"node\":{\"adapter\":\"android\",\"flavor\":\"nnapi\",\"config\":{\"memoryBudgetMB\":800}},"
                + "\"prerequisites\":[{\"id\":\"p\",\"title\":\"Disable sleep\",\"steps\":[\"Settings\",\"Never\"]}],"
                + "\"models\":[{\"id\":\"effnet\",\"version\":1,\"accelerators\":[\"npu\",\"cpu\"],\"nnapiAccelerator\":\"mtk-mdla_shim\","
                + "\"tweaks\":{\"mmapModel\":true,\"numThreads\":2}}],"
                + "\"verify\":{\"benchmark\":{\"model\":\"effnet\",\"expect\":{\"p50InvokeMs\":\"<40\"}}},\"knownIssues\":[\"slow first load\"],\"author\":\"alice\"}");
        assertEquals(List.of("MT9638"), r.match.soc);
        assertEquals("nnapi", r.flavor);
        assertEquals("1", r.models.get(0).version);
        assertEquals(Integer.valueOf(2), r.models.get(0).numThreads);
        assertEquals("effnet", r.benchmarkModel);
        assertEquals("<40", r.expect.get("p50InvokeMs"));
        assertEquals("tv-mt9638@3", r.ref());
        // the hub's range; the thread count is capped at the device's cores when the model is loaded
        for (int threads : new int[]{1, 64, 0, 65}) {
            try {
                Recipe x = RecipeApplyTest.signed(RecipeApplyTest.BODY.replace("\"allowFp16\":false", "\"numThreads\":" + threads));
                assertEquals(Integer.valueOf(threads), x.models.get(0).numThreads);
                assertTrue(threads >= 1 && threads <= 64);
            } catch (Recipe.RecipeException e) { assertTrue(e.getMessage(), threads < 1 || threads > 64); }
        }
        try {
            Recipe.parse("{\"schema\":2,\"id\":\"X\",\"version\":0,\"match\":{\"os\":{\"android\":\">=x\"}},\"node\":{},"
                    + "\"models\":[{\"id\":\"m\",\"tweaks\":{\"numThreads\":99,\"mmapModel\":\"yes\"}}],\"verify\":{\"benchmark\":{\"expect\":{\"p50\":\"40\"}}}}");
            fail();
        } catch (Recipe.RecipeException e) {
            for (String part : new String[]{"schema", "id:", "version", "match.os.android", "node.adapter", "models[0].version", "numThreads",
                    "mmapModel", "verify.benchmark.model", "expect.p50"})
                assertTrue(part + " in " + e.getMessage(), e.getMessage().contains(part));
        }
    }
}
