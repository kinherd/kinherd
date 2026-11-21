// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Map;

/** Canonical JSON: the exact bytes signatures cover (must equal the hub's server/internal/signing output). */
public class CanonicalJsonTest {
    static String canon(String json) throws Exception { return CanonicalJson.write(CanonicalJson.parse(json)); }

    @Test public void sortsKeysAtEveryLevelAndDropsWhitespace() throws Exception {
        assertEquals("{\"a\":[{\"x\":1,\"y\":2}],\"b\":{\"c\":true,\"d\":null},\"z\":\"s\"}",
                canon(" { \"z\" : \"s\", \"b\": {\"d\": null, \"c\": true},\n \"a\": [ {\"y\":2, \"x\":1} ] } "));
    }

    @Test public void keysSortByUtf16CodeUnits() throws Exception {
        assertEquals("{\"A\":1,\"a\":2,\"é\":3,\"😀\":4,\"ｚ\":5}", canon("{\"ｚ\":5,\"😀\":4,\"é\":3,\"a\":2,\"A\":1}"));
    }

    @Test public void numbersInEcmascriptShortestForm() throws Exception {
        assertEquals("[1,1000,0.5,0,0,-1.25,1e+21,1e-7,0.000001,123456789,100000000000000000000,1.5e+300,3.14159]",
                canon("[1.0, 1e3, 5E-1, -0, 0.0, -1.25, 1e21, 1e-7, 0.000001, 123456789, 1e20, 1.5e300, 3.14159]"));
        assertEquals("0.1", CanonicalJson.number(0.1));
        assertEquals("1152921504606847000", CanonicalJson.number(Math.pow(2, 60)));
        assertEquals("5e-324", CanonicalJson.number(Double.MIN_VALUE));
        assertEquals("1.7976931348623157e+308", CanonicalJson.number(Double.MAX_VALUE));
    }

    @Test public void stringsEscapedOnlyWhereJsonRequires() throws Exception {
        assertEquals("[\"a\\\"b\\\\c\\n\\t\\r\\b\\f\\u0001é/ <>&\"]", canon("[\"a\\\"b\\\\c\\n\\t\\r\\b\\f\\u0001\\u00e9\\/ <>&\"]"));
    }

    @Test public void utf8Bytes() throws Exception {
        Map<String, Object> o = CanonicalJson.parseObject("{\"t\":\"Olá\",\"signature\":{\"keyId\":\"x\",\"sig\":\"y\"}}");
        assertEquals("{\"t\":\"Olá\"}", new String(CanonicalJson.signedBytes(o), StandardCharsets.UTF_8));
        assertEquals(12, CanonicalJson.signedBytes(o).length); // á is two bytes
    }

    @Test public void rejectsAmbiguousOrMalformedInput() {
        for (String bad : new String[]{"{\"a\":1,\"a\":2}", "{\"a\":1} x", "[1,]", "{'a':1}", "[01]", "[1.]", "[NaN]", "\"\u0001\"", "[1e999]", ""})
            try { CanonicalJson.parse(bad); fail("accepted " + bad); } catch (CanonicalJson.JsonException e) { assertTrue(e.getMessage().length() > 0); }
    }

    @Test public void literalOfNumbersIsKept() throws Exception {
        Object v = CanonicalJson.parseObject("{\"n\":1.50}").get("n");
        assertEquals("1.50", ((CanonicalJson.Num) v).literal);
        assertEquals("{\"n\":1.5}", canon("{\"n\":1.50}"));
    }
}
