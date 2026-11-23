// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;

import org.json.JSONObject;
import org.junit.Test;

/** A sealed answer never carries the node's registered name (account handle and device) inside the envelope (CLOUD-01). */
public class ServedByTest {
    @Test public void servedByIsLeftOutOfSealedAnswers() throws Exception {
        String inner = "{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[0.6]},\"ms\":12,\"servedBy\":\"alice.tv\"}";
        JSONObject o = new JSONObject(NodeSealing.withoutServedBy(inner));
        assertFalse(o.has("servedBy"));
        assertEquals("clip", o.getJSONObject("model").getString("id"));
        assertEquals(12, o.getInt("ms"));
    }

    @Test public void otherAnswersAreUntouched() {
        String err = "{\"error\":{\"code\":\"busy\",\"message\":\"queue full\"}}";
        assertEquals(err, NodeSealing.withoutServedBy(err));
        assertEquals("not json", NodeSealing.withoutServedBy("not json"));
    }
}
