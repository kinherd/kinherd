// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assume.assumeTrue;

import android.content.Context;
import android.os.Bundle;
import android.util.Log;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.File;

/**
 * The micro-OS VM proof of concept, run by hand only:
 * {@code am instrument -w --no-hidden-api-checks -e microos <dir> -e class dev.kinherd.app.debug.MicroOsVmPocTest ...}
 * with kernel-avf.bin, gemma.safetensors and data.img in the app's files/&lt;dir&gt;. Without the argument (CI, the
 * emulator) it only reports whether the device supports non-protected VMs, and is skipped.
 */
@RunWith(AndroidJUnit4.class)
public class MicroOsVmPocTest {
    @Test public void theAppBootsTheVmAndReadsItsAnswer() {
        Context c = InstrumentationRegistry.getInstrumentation().getTargetContext();
        Bundle args = InstrumentationRegistry.getArguments();
        String support = MicroOsVm.support(c);
        Log.i("MicroOsVmPoc", "support: " + (support == null ? "non-protected VMs supported" : support));
        String dir = args.getString("microos");
        assumeTrue("no -e microos <dir>: support check only (" + support + ")", dir != null);
        File d = new File(c.getFilesDir(), dir);
        long mem = Long.parseLong(args.getString("memMiB", "3584"));
        MicroOsVm.Result r = MicroOsVm.ask(c, new File(d, "kernel-avf.bin"), new File(d, "gemma.safetensors"), new File(d, "data.img"), mem, 240_000);
        Log.i("MicroOsVmPoc", "result: " + r);
        Bundle b = new Bundle();
        b.putString("microos", r.toString());
        InstrumentationRegistry.getInstrumentation().sendStatus(0, b);
        assertNull(r.toString(), r.error);
        assertNotNull(r.toString(), r.answer);
    }
}
