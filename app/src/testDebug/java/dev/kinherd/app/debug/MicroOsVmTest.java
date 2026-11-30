// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;

import org.junit.Test;

public class MicroOsVmTest {
    @Test public void theAnswerAndTheSpeedLineAreReadFromTheConsole() {
        String console = "[microos] boot\r\n[gemma] weights 2483 MiB\n[tune] i8=1 R=1\n[selftest] PASS 32/32\n"
                + "=====BEGIN ANSWER=====\nYes. Ash Blossom negates the search.\nAnswer: Yes.\n=====END ANSWER=====\n"
                + "[ask] prompt 212 tok (31.5 tok/s), answer 18 tok (12.25 tok/s), stop=eos\n";
        MicroOsVm.Result r = MicroOsVm.parse(console);
        assertEquals("Yes. Ash Blossom negates the search.\nAnswer: Yes.", r.answer);
        assertEquals(212, r.promptTokens);
        assertEquals(31.5, r.prefillTps, 1e-9);
        assertEquals(18, r.answerTokens);
        assertEquals(12.25, r.decodeTps, 1e-9);
        assertEquals("eos", r.stop);
    }

    @Test public void noMarkersNoAnswer() {
        MicroOsVm.Result r = MicroOsVm.parse("[microos] boot\npanic: out of memory\n");
        assertNull(r.answer);
        assertEquals(-1, r.answerTokens);
        assertEquals("panic: out of memory", r.tail.peekLast());
    }
}
