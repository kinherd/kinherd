// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;

public class ChatRequestTest {
    static JSONObject map(String body, int cap) throws Exception {
        return new JSONObject(ChatRequest.engineBody(body.getBytes(StandardCharsets.UTF_8), "gemma-4-e4b-it", cap));
    }

    static void bad(String body, String msg) throws Exception {
        try { map(body, 4096); fail("accepted: " + body); }
        catch (LlamaException e) {
            assertEquals(400, e.status);
            assertEquals("bad_request", e.code);
            assertTrue(e.getMessage() + " should contain " + msg, e.getMessage().contains(msg));
        }
    }

    @Test public void passesTheOpenAiFieldsAndSetsModelAndMaxTokens() throws Exception {
        JSONObject o = map("{\"model\":\"alias\",\"messages\":[{\"role\":\"system\",\"content\":\"be brief\"},{\"role\":\"user\",\"content\":\"hi\"}],"
                + "\"temperature\":0.2,\"top_p\":0.9,\"seed\":7,\"stop\":[\"END\"],\"tools\":[{\"type\":\"function\",\"function\":{\"name\":\"f\",\"parameters\":{}}}],"
                + "\"tool_choice\":\"auto\",\"parallel_tool_calls\":false,\"response_format\":{\"type\":\"json_object\"},\"reasoning_effort\":\"none\"}", 4096);
        assertEquals("gemma-4-e4b-it", o.getString("model"));
        assertEquals(4096, o.getInt("max_tokens"));
        assertEquals(2, o.getJSONArray("messages").length());
        assertEquals(0.2, o.getDouble("temperature"), 1e-9);
        assertEquals(7, o.getInt("seed"));
        assertEquals("END", o.getJSONArray("stop").getString(0));
        assertEquals("f", o.getJSONArray("tools").getJSONObject(0).getJSONObject("function").getString("name"));
        assertEquals("json_object", o.getJSONObject("response_format").getString("type"));
        assertEquals("none", o.getString("reasoning_effort"));
        assertFalse(o.getBoolean("parallel_tool_calls"));
    }

    @Test public void dropsStreamAndEngineKnobs() throws Exception {
        JSONObject o = map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true},"
                + "\"grammar\":\"root ::= x\",\"n_predict\":5,\"n_ctx\":99999,\"cache_prompt\":false,\"user\":\"u1\",\"temperature\":null}", 4096);
        for (String k : new String[]{"stream", "stream_options", "grammar", "n_predict", "n_ctx", "cache_prompt", "user", "temperature"})
            assertFalse(k + " must not reach the engine", o.has(k));
    }

    @Test public void capsMaxTokens() throws Exception {
        assertEquals(1024, map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":100000}", 1024).getInt("max_tokens"));
        assertEquals(64, map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":64}", 1024).getInt("max_tokens"));
        assertEquals(32, map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":64,\"max_completion_tokens\":32}", 1024).getInt("max_tokens"));
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":0}", "max_tokens: must be a positive integer");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":1.5}", "max_tokens: must be a positive integer");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":\"9\"}", "max_tokens: must be a positive integer");
    }

    @Test public void keepsOnlyEnableThinkingOfTheTemplateKwargs() throws Exception {
        JSONObject o = map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"chat_template_kwargs\":{\"enable_thinking\":false,\"custom\":\"{{x}}\"}}", 4096);
        assertEquals(1, o.getJSONObject("chat_template_kwargs").length());
        assertFalse(o.getJSONObject("chat_template_kwargs").getBoolean("enable_thinking"));
        assertFalse(map("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"chat_template_kwargs\":{\"custom\":1}}", 4096).has("chat_template_kwargs"));
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"chat_template_kwargs\":{\"enable_thinking\":\"no\"}}", "enable_thinking must be a boolean");
    }

    @Test public void passesToolTurnsAndTextParts() throws Exception {
        JSONObject o = map("{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"text\",\"text\":\"weather?\"}]},"
                + "{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"w\",\"arguments\":\"{}\"}}]},"
                + "{\"role\":\"tool\",\"tool_call_id\":\"c1\",\"content\":\"sunny\"}]}", 4096);
        assertEquals("c1", o.getJSONArray("messages").getJSONObject(2).getString("tool_call_id"));
    }

    @Test public void refusesWhatTheEngineCannotServe() throws Exception {
        bad("not json", "body must be a JSON object");
        bad("{}", "messages: required");
        bad("{\"messages\":[]}", "messages: required");
        bad("{\"messages\":[\"hi\"]}", "messages[0]: must be an object");
        bad("{\"messages\":[{\"role\":\"wizard\",\"content\":\"hi\"}]}", "messages[0].role");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"image_url\",\"image_url\":{\"url\":\"data:image/png;base64,AA\"}}]}]}",
                "only text parts are supported");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"input_audio\"}]}]}", "only text parts are supported");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":5}]}", "must be a string or an array of text parts");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"n\":2}", "n: only 1");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"logprobs\":true}", "logprobs");
    }

    @Test public void boundsNestingStopsFormatsAndTools() throws Exception {
        String deep = "[".repeat(40) + "]".repeat(40);
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"x\":" + deep + "}", "nested deeper than 32");
        bad("{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"x\":" + "[".repeat(100000) + "}", "nested deeper");
        // brackets inside strings do not count
        map("{\"messages\":[{\"role\":\"user\",\"content\":\"" + "[{".repeat(100) + "\\\"]\"}]}", 64);
        // single quotes hide the nesting from a byte scan that only knows '"'; the parsed tree still counts it
        String sq = "{'messages':[{'role':'user','content':'\"'}],'x':" + "[".repeat(40) + "]".repeat(40) + "}";
        assertTrue("the byte scan alone is fooled", ChatRequest.depth(sq.getBytes(StandardCharsets.UTF_8)) <= 32);
        bad(sq, "nested deeper than 32");
        bad("{messages:[{role:user,content:hi}],x:" + "{a:".repeat(40) + "1" + "}".repeat(40) + "}", "nested deeper than 32");
        assertEquals(33, ChatRequest.treeDepth(new org.json.JSONArray("[".repeat(33) + "]".repeat(33))));
        String msg = "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],";
        bad(msg + "\"stop\":[\"a\",\"b\",\"c\",\"d\",\"e\"]}", "stop: at most 4 strings");
        bad(msg + "\"stop\":\"" + "x".repeat(257) + "\"}", "stop: at most 256 characters");
        bad(msg + "\"stop\":[\"" + "x".repeat(257) + "\"]}", "stop[0]: at most 256");
        bad(msg + "\"stop\":[5]}", "stop[0]: must be a string");
        bad(msg + "\"response_format\":{\"type\":\"json_schema\",\"json_schema\":{\"schema\":{\"description\":\"" + "x".repeat(70000) + "\"}}}}", "response_format: larger than");
        bad(msg + "\"response_format\":\"json\"}", "response_format: must be an object");
        StringBuilder tools = new StringBuilder("[");
        for (int i = 0; i < 129; i++) tools.append(i == 0 ? "" : ",").append("{\"type\":\"function\",\"function\":{\"name\":\"f").append(i).append("\"}}");
        bad(msg + "\"tools\":" + tools + "]}", "tools: at most 128");
        assertEquals(4, map(msg + "\"stop\":[\"a\",\"b\",\"c\",\"d\"]}", 64).getJSONArray("stop").length());
    }

    @Test public void usageForTheResultFrame() {
        JSONObject u = ChatRequest.usage("{\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}");
        assertEquals(12, u.optInt("input_tokens"));
        assertEquals(3, u.optInt("output_tokens"));
        assertEquals(2, u.length());
        assertNull(ChatRequest.usage("{\"choices\":[]}"));
        assertNull(ChatRequest.usage("{\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":3}}"));
        assertNull(ChatRequest.usage("nope"));
    }
}
