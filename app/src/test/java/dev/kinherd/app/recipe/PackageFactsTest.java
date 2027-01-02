// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;

import org.junit.Test;

import java.io.IOException;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Deque;
import java.util.List;

public class PackageFactsTest {
    private static final String CLIP = "{\"package\":{\"id\":\"clip\",\"version\":\"1\",\"name\":\"CLIP\",\"task\":\"image-embedding\",\"files\":[],\"size\":611000001,\"keyId\":\"k\"}}";

    long now = 1000;
    String answer = CLIP;
    boolean onTheHub = true;
    final List<String> asked = new ArrayList<>();
    final Deque<Runnable> net = new ArrayDeque<>();
    final PackageFacts facts = new PackageFacts(net::add, () -> now, path -> {
        asked.add(path);
        if (!onTheHub) return null;
        if (answer == null) throw new IOException("offline");
        return answer;
    });

    private PackageFacts.Fact get() { return facts.get("wss://h", "clip", "1"); }

    private void answerAll() { while (!net.isEmpty()) net.poll().run(); }

    @Test public void asksOnceAndKeepsTheAnswer() {
        assertNull(get());
        assertNull("on its way", get());
        answerAll();
        PackageFacts.Fact f = get();
        assertEquals("CLIP", f.name);
        assertEquals("image-embedding", f.task);
        assertEquals(611_000_001, f.bytes);
        now += 10 * PackageFacts.RETRY_MS;
        get();
        answerAll();
        assertEquals(List.of("/v1/packages/clip/1"), asked);
        assertNull("another hub", facts.get("wss://other", "clip", "1"));
    }

    @Test public void asksAgainAMinuteAfterAFailure() {
        answer = null;
        get();
        answerAll();
        now += PackageFacts.RETRY_MS - 1;
        assertNull(get());
        answerAll();
        assertEquals(1, asked.size());
        now++;
        answer = CLIP;
        assertNull(get());
        answerAll();
        assertEquals("CLIP", get().name);
        assertEquals(2, asked.size());
    }

    @Test public void aMissingPackageIsAnAnswerThatMayChange() {
        onTheHub = false;
        assertNull(get());
        answerAll();
        assertSame(PackageFacts.MISSING, get());
        onTheHub = true;
        answer = null;
        now += PackageFacts.RETRY_MS;
        get();
        answerAll();
        assertSame("a network failure takes nothing back", PackageFacts.MISSING, get());
        answer = CLIP;
        now += PackageFacts.RETRY_MS;
        assertSame("until the new answer is there", PackageFacts.MISSING, get());
        answerAll();
        assertEquals("CLIP", get().name);
        assertEquals(3, asked.size());
    }

    @Test public void anAnswerWithoutTaskOrSizeDoesNotCount() {
        for (String bad : new String[]{"{}", "{\"package\":{\"id\":\"clip\",\"size\":5}}", "{\"package\":{\"id\":\"clip\",\"task\":\"chat\"}}",
                "{\"package\":{\"id\":\"clip\",\"task\":\"chat\",\"size\":0}}", "no json"}) {
            answer = bad;
            now += PackageFacts.RETRY_MS;
            get();
            answerAll();
            assertNull(bad, get());
        }
        answer = CLIP.replace("\"name\":\"CLIP\",", "");
        now += PackageFacts.RETRY_MS;
        get();
        answerAll();
        assertEquals("a package without a name goes by its id", "clip", get().name);
    }
}
