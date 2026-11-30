// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import android.content.Context;

import java.io.BufferedReader;
import java.io.File;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;
import java.util.Deque;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Debug builds only, a proof of concept: runs a custom-kernel inference VM (a non-protected AVF VM) from the app and
 * reads its answer from the VM console. The VM API is a system API and a custom kernel needs a hidden builder method,
 * so everything goes through reflection; it works only after
 * {@code adb shell pm grant <app> android.permission.MANAGE_VIRTUAL_MACHINE} (and USE_CUSTOM_VIRTUAL_MACHINE) and with
 * hidden-API checks off for the process ({@code am instrument --no-hidden-api-checks}). Never in release builds.
 *
 * <p>The guest is an "ask mode" image: the question is on its data disk, it prints
 * {@code =====BEGIN ANSWER=====}, the answer, {@code =====END ANSWER=====} and a {@code [ask] ...} speed line on the
 * console, then powers off.
 */
public final class MicroOsVm {
    static final String PKG = "android.system.virtualmachine.";
    static final int CAPABILITY_NON_PROTECTED_VM = 2, DEBUG_LEVEL_FULL = 1, CPU_TOPOLOGY_MATCH_HOST = 1, STATUS_STOPPED = 0;
    static final String BEGIN = "=====BEGIN ANSWER=====", END = "=====END ANSWER=====";

    private MicroOsVm() {}

    /** What one run gave. */
    public static final class Result {
        public String answer;          // between the markers; null when the guest never printed them
        public int promptTokens = -1, answerTokens = -1;
        public double prefillTps = -1, decodeTps = -1;
        public String stop;            // eos | max_tokens | context | other
        public long msToFirstLine = -1, msToAnswer = -1, msTotal = -1;
        public String error;           // why it did not work, or null
        public final Deque<String> tail = new ArrayDeque<>(); // the last console lines

        @Override public String toString() {
            return "error=" + error + " prompt=" + promptTokens + " tok @" + prefillTps + " tok/s, answer=" + answerTokens + " tok @"
                    + decodeTps + " tok/s, stop=" + stop + ", first console line " + msToFirstLine + " ms, answer marker " + msToAnswer
                    + " ms, total " + msTotal + " ms\nanswer: " + answer + "\nconsole tail: " + String.join(" | ", tail);
        }
    }

    static final Pattern ASK = Pattern.compile("\\[ask\\] prompt (\\d+) tok \\(([\\d.]+) tok/s\\), answer (\\d+) tok \\(([\\d.]+) tok/s\\), stop=(\\w+)");

    /** Reads one console line into r; returns true while the answer is being streamed. */
    static boolean consume(Result r, String line, boolean inAnswer, StringBuilder answer) {
        if (!line.isEmpty()) {
            if (r.tail.size() >= 12) r.tail.removeFirst();
            r.tail.addLast(line);
        }
        if (line.equals(BEGIN)) return true;
        if (line.equals(END)) { r.answer = answer.toString().trim(); return false; }
        if (inAnswer) { answer.append(line).append('\n'); return true; }
        Matcher m = ASK.matcher(line);
        if (m.find()) {
            r.promptTokens = Integer.parseInt(m.group(1));
            r.prefillTps = Double.parseDouble(m.group(2));
            r.answerTokens = Integer.parseInt(m.group(3));
            r.decodeTps = Double.parseDouble(m.group(4));
            r.stop = m.group(5);
        }
        return false;
    }

    /** Parses a whole console transcript (tests). */
    static Result parse(String console) {
        Result r = new Result();
        StringBuilder a = new StringBuilder();
        boolean in = false;
        for (String l : console.split("\r?\n", -1)) in = consume(r, l, in, a);
        return r;
    }

    /** The VirtualMachineManager, or null when this device has no AVF. */
    static Object manager(Context c) {
        try {
            return c.getSystemService(Class.forName(PKG + "VirtualMachineManager"));
        } catch (ClassNotFoundException | RuntimeException e) {
            return null;
        }
    }

    /** "non-protected VMs supported", or why not (no AVF, no capability). */
    public static String support(Context c) {
        Object vmm = manager(c);
        if (vmm == null) return "no AVF on this device (no VirtualMachineManager)";
        try {
            int caps = (int) vmm.getClass().getMethod("getCapabilities").invoke(vmm);
            return (caps & CAPABILITY_NON_PROTECTED_VM) != 0 ? null : "AVF without non-protected VMs (capabilities " + caps + ")";
        } catch (ReflectiveOperationException | RuntimeException e) {
            return "getCapabilities: " + rootMessage(e);
        }
    }

    static String rootMessage(Throwable e) {
        while (e.getCause() != null && e != e.getCause()) e = e.getCause();
        return e.getClass().getSimpleName() + ": " + e.getMessage();
    }

    static Object call(Object target, String name, Class<?>[] types, Object... args) throws ReflectiveOperationException {
        Method m = target.getClass().getMethod(name, types);
        return m.invoke(target, args);
    }

    /**
     * Boots kernel with the two read-only disks (weights first, then the data disk with the question), waits until the
     * guest powers off (or timeoutMs), and returns what its console said. The VM instance is deleted after.
     */
    public static Result ask(Context c, File kernel, File weights, File data, long memoryMiB, long timeoutMs) {
        Result r = new Result();
        String why = support(c);
        if (why != null) { r.error = why; return r; }
        Object vmm = manager(c);
        final String name = "kinherd-microos-poc";
        Object vm = null;
        long t0 = System.currentTimeMillis();
        try {
            Class<?> img = Class.forName(PKG + "VirtualMachineCustomImageConfig");
            Class<?> imgB = Class.forName(PKG + "VirtualMachineCustomImageConfig$Builder");
            Class<?> disk = Class.forName(PKG + "VirtualMachineCustomImageConfig$Disk");
            Object ib = imgB.getConstructor().newInstance();
            call(ib, "setName", new Class<?>[] {String.class}, "microos");
            call(ib, "setKernelPath", new Class<?>[] {String.class}, kernel.getAbsolutePath());
            Method ro = disk.getMethod("RODisk", String.class);
            call(ib, "addDisk", new Class<?>[] {disk}, ro.invoke(null, weights.getAbsolutePath()));
            call(ib, "addDisk", new Class<?>[] {disk}, ro.invoke(null, data.getAbsolutePath()));
            Object image = call(ib, "build", new Class<?>[0]);

            Class<?> cfgB = Class.forName(PKG + "VirtualMachineConfig$Builder");
            Object b = cfgB.getConstructor(Context.class).newInstance(c);
            call(b, "setProtectedVm", new Class<?>[] {boolean.class}, false);
            call(b, "setMemoryBytes", new Class<?>[] {long.class}, memoryMiB << 20);
            call(b, "setCpuTopology", new Class<?>[] {int.class}, CPU_TOPOLOGY_MATCH_HOST);
            call(b, "setDebugLevel", new Class<?>[] {int.class}, DEBUG_LEVEL_FULL);
            call(b, "setVmOutputCaptured", new Class<?>[] {boolean.class}, true);
            for (String opt : new String[] {"setShouldUseHugepages", "setShouldBoostUclamp"}) { // speed only; skipped if absent
                try { call(b, opt, new Class<?>[] {boolean.class}, true); } catch (NoSuchMethodException ignored) {}
            }
            call(b, "setCustomImageConfig", new Class<?>[] {img}, image);
            Object config = call(b, "build", new Class<?>[0]);

            Object old = call(vmm, "get", new Class<?>[] {String.class}, name);
            if (old != null) call(vmm, "delete", new Class<?>[] {String.class}, name);
            vm = call(vmm, "create", new Class<?>[] {String.class, config.getClass()}, name, config);
            call(vm, "run", new Class<?>[0]);
            InputStream console = (InputStream) call(vm, "getConsoleOutput", new Class<?>[0]);
            InputStream log = (InputStream) call(vm, "getLogOutput", new Class<?>[0]);
            Thread drain = new Thread(() -> { // the log pipe must be read too, or the guest may block
                byte[] buf = new byte[4096];
                try { while (log.read(buf) >= 0) { } } catch (Exception ignored) {}
            }, "microos-log");
            drain.setDaemon(true);
            drain.start();

            final Object running = vm;
            final Result out = r;
            Thread reader = new Thread(() -> {
                StringBuilder a = new StringBuilder();
                boolean in = false;
                try (BufferedReader br = new BufferedReader(new InputStreamReader(console, StandardCharsets.UTF_8))) {
                    for (String l; (l = br.readLine()) != null; ) {
                        l = l.replace("\r", "");
                        if (out.msToFirstLine < 0) out.msToFirstLine = System.currentTimeMillis() - t0;
                        if (l.equals(BEGIN)) out.msToAnswer = System.currentTimeMillis() - t0;
                        in = consume(out, l, in, a);
                    }
                } catch (Exception ignored) {}
            }, "microos-console");
            reader.setDaemon(true);
            reader.start();
            long end = t0 + timeoutMs;
            while (System.currentTimeMillis() < end) {
                if ((int) call(running, "getStatus", new Class<?>[0]) == STATUS_STOPPED) break;
                Thread.sleep(200);
            }
            reader.join(2000);
            r.msTotal = System.currentTimeMillis() - t0;
            if ((int) call(running, "getStatus", new Class<?>[0]) != STATUS_STOPPED) r.error = "timeout after " + timeoutMs + " ms";
            else if (r.answer == null) r.error = "the guest stopped without an answer";
        } catch (Exception e) {
            r.error = rootMessage(e);
        } finally {
            try { if (vm != null && (int) call(vm, "getStatus", new Class<?>[0]) != STATUS_STOPPED) call(vm, "stop", new Class<?>[0]); } catch (Exception ignored) {}
            try { call(vmm, "delete", new Class<?>[] {String.class}, name); } catch (Exception ignored) {}
        }
        return r;
    }
}
