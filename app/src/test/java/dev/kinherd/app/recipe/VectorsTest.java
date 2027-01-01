// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Iterator;

/** The cases the hub, the Linux node and the app share, read in place: testdata/protocol/recipes.json. */
public class VectorsTest {
    private static final Path REPO = Files.isDirectory(Paths.get("src/main/res")) ? Paths.get("..") : Paths.get(".");

    private final JSONObject v = new JSONObject(new String(Files.readAllBytes(REPO.resolve("testdata/protocol/recipes.json")), StandardCharsets.UTF_8));

    public VectorsTest() throws Exception {}

    /** base with the fields of set; null takes a field away. */
    private String with(JSONObject set) throws Exception {
        JSONObject doc = new JSONObject(v.getJSONObject("base").toString());
        for (Iterator<String> it = set.keys(); it.hasNext(); ) {
            String k = it.next();
            if (set.isNull(k)) doc.remove(k); else doc.put(k, set.get(k));
        }
        return doc.toString();
    }

    @Test public void documents() throws Exception {
        JSONArray cases = v.getJSONArray("cases");
        assertTrue(cases.length() > 0);
        for (int i = 0; i < cases.length(); i++) {
            JSONObject c = cases.getJSONObject(i);
            String got = "ok", why = "";
            try { Recipe.parse(with(c.getJSONObject("set"))); } catch (Recipe.RecipeException e) { got = "refused"; why = e.getMessage(); }
            assertEquals(c.getString("name") + ": " + why, c.getString("android"), got);
        }
    }

    @Test public void matches() throws Exception {
        JSONArray matches = v.getJSONArray("matches");
        assertTrue(matches.length() > 0);
        for (int i = 0; i < matches.length(); i++) {
            JSONObject m = matches.getJSONObject(i);
            Recipe r = Recipe.parse(with(new JSONObject().put("match", m.getJSONObject("match")).put("node", new JSONObject().put("adapter", m.getString("adapter")))));
            String why = RecipeMatcher.mismatch(r, DeviceFacts.of(v.getJSONObject("devices").getJSONObject(m.getString("device"))));
            assertEquals("matches[" + i + "] " + m + ": " + why, m.getBoolean("android"), why == null);
        }
    }
}
