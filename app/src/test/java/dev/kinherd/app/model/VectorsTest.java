// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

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

/** The cases the hub, the Linux node and the app share, read in place: testdata/protocol/manifests.json. */
public class VectorsTest {
    private static final Path REPO = Files.isDirectory(Paths.get("src/main/res")) ? Paths.get("..") : Paths.get(".");

    @Test public void manifests() throws Exception {
        JSONObject v = new JSONObject(new String(Files.readAllBytes(REPO.resolve("testdata/protocol/manifests.json")), StandardCharsets.UTF_8));
        JSONArray cases = v.getJSONArray("cases");
        assertTrue(cases.length() > 0);
        for (int i = 0; i < cases.length(); i++) {
            JSONObject c = cases.getJSONObject(i), set = c.getJSONObject("set");
            JSONObject doc = new JSONObject(v.getJSONObject("bases").getJSONObject(c.getString("base")).toString());
            for (Iterator<String> it = set.keys(); it.hasNext(); ) { // null takes a field away
                String k = it.next();
                if (set.isNull(k)) doc.remove(k); else doc.put(k, set.get(k));
            }
            String got = "ok", why = "";
            try { ModelManifest.parse(doc.toString()); } catch (ManifestException e) { got = "refused"; why = e.getMessage(); }
            assertEquals(c.getString("name") + ": " + why, c.getString("android"), got);
        }
    }
}
