// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.chat.ChatPackageTest;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.Hashing;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.model.ModelRegistry;
import dev.kinherd.app.model.PackageVerifier;
import dev.kinherd.app.model.Sha256Verifier;
import dev.kinherd.app.model.SignatureVerifier;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;

/** What the hub hears about the chat packages on the disk: a signed one with its manifest's SHA-256, as for pictures. */
public class ChatReportTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    private File manifest(File models, String id, boolean signed) throws Exception {
        byte[] model = ("model " + id).getBytes(StandardCharsets.UTF_8);
        String m = ChatPackageTest.chat().put("id", id).put("file", "m.gguf").put("sha256", Hashing.sha256Hex(model)).toString();
        File d = new File(models, id), f = new File(d, "manifest.json");
        Files.createDirectory(d.toPath());
        Files.write(new File(d, "m.gguf").toPath(), model);
        Files.write(f.toPath(), (signed ? TestKeys.sign(m) : m).getBytes(StandardCharsets.UTF_8));
        return f;
    }

    @Test public void aSignedChatPackageReportsTheManifestItWasLoadedFrom() throws Exception {
        File models = tmp.newFolder("models");
        File signed = manifest(models, "a-signed", true), gone = manifest(models, "b-unreadable", true);
        manifest(models, "c-unsigned", false);
        Map<String, ModelPackage> pkgs = new LinkedHashMap<>(new ModelRegistry(PackageVerifier.all(new Sha256Verifier(),
                new SignatureVerifier(false, TestKeys.trusted()))).scan(models).accepted);
        assertEquals(3, pkgs.size());
        String sum = Hashing.sha256Hex(Files.readAllBytes(signed.toPath()));
        Files.delete(gone.toPath());
        Map<String, String> sums = GatewayCore.manifestSums(pkgs);
        Files.write(signed.toPath(), "{}".getBytes(StandardCharsets.UTF_8)); // replaced after the load: not what runs

        GatewayConfig cfg = GatewayConfig.parse(new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put("t".repeat(32), "mac"))
                .put("chatEngine", true).put("chatEndpointPort", 18093).toString(), "Pixel");
        ChatModels chat = GatewayCore.chatModels(cfg, pkgs, tmp.newFolder("private"), new GatewayLog(tmp.newFolder("log")), new ArrayList<>(), null, sums);
        ModelScheduler sched = new ModelScheduler(Collections.emptyMap(), new RunnerSelector((p, acc) -> null), new ModelScheduler.Options(1, 0, 1000),
                Clock.SYSTEM, b -> {}, (id, msg) -> {});
        try {
            JSONArray a = GatewayCore.reportedModels(sched, chat, sums);
            assertEquals(3, a.length());
            for (int i = 0; i < a.length(); i++) assertFalse(a.getJSONObject(i).has("local"));
            assertEquals("a-signed", a.getJSONObject(0).getString("id"));
            assertEquals(sum, a.getJSONObject(0).getString("manifestSha256"));
            assertFalse(a.getJSONObject(1).has("manifestSha256"));
            assertFalse(a.getJSONObject(2).has("manifestSha256"));
            assertEquals("what is reported is what other owners' jobs are checked against", sum, chat.manifestSha256("a-signed"));
            assertNull(chat.manifestSha256("b-unreadable"));
            assertNull(chat.manifestSha256("c-unsigned"));
            assertNull(chat.manifestSha256("unknown"));
        } finally {
            chat.close();
            sched.shutdown();
        }
    }
}
