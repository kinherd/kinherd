// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertSame;

import org.json.JSONObject;
import org.junit.Test;

public class ModelTweaksTest {
    @Test public void threadsAreCappedAtTheCoresAndNothingElseChanges() throws Exception {
        ModelTweaks t = ModelTweaks.fromJson(new JSONObject("{\"accelerators\":[\"npu\",\"cpu\"],\"nnapiAccelerator\":\"mtk-mdla_shim\",\"mmapModel\":true,"
                + "\"allowFp16\":false,\"numThreads\":64,\"source\":\"recipe tv@1\"}"));
        assertEquals(Integer.valueOf(8), t.within(8).numThreads);
        assertEquals(t.toString().replace("64", "8"), t.within(8).toString());
        assertSame(t, t.within(64));
        assertSame(ModelTweaks.NONE, ModelTweaks.NONE.within(1));
        // what the runner gets
        int cpus = Runtime.getRuntime().availableProcessors();
        assertEquals(Integer.valueOf(Math.min(64, cpus)), new ModelPackage(ModelManifest.parse(ModelManifestTest.clip().toString()), null, null).withTweaks(t).tweaks.numThreads);
    }
}
