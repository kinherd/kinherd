// SPDX-License-Identifier: Apache-2.0

import java.net.URI
import java.security.MessageDigest

plugins { id("com.android.application") }

// llama.cpp (chat runtime of the litert2 flavor, app/src/litert2/cpp): built from the source tarball of one upstream
// release tag. The tarball is downloaded once into Gradle's cache, its SHA-256 checked against the pin below before every
// extraction, and CMake refuses a source tree whose stamp is not this digest. Upgrading = new tag + new digest here.
val llamaCppTag = "v1.0.0"
val llamaCppSha256 = "3f5f750e36326aea4d65c7623e7d597a33e395d65f4d76e5e0532171f252532b"
val llamaCppUrl = "https://github.com/ggml-org/llama.cpp/archive/refs/tags/$llamaCppTag.tar.gz"
val llamaCppSrc = layout.buildDirectory.dir("llama.cpp/src").get().asFile // the tarball's top directory is moved here
// Tiny public GGUF for the instrumented JNI smoke test only (karpathy/tinyllamas stories260K via ggml-org/models, MIT);
// never packaged in an app APK.
val testGgufUrl = "https://huggingface.co/ggml-org/models/resolve/499bc8821c6b12b4e53c5bffcb21ec206f212d81/tinyllamas/stories260K.gguf"
val testGgufSha256 = "270cba1bd5109f42d03350f60406024560464db173c0e387d91f0426d3bd256d"

fun sha256Hex(f: File): String {
    val md = MessageDigest.getInstance("SHA-256")
    f.inputStream().use { input -> val buf = ByteArray(1 shl 20); while (true) { val n = input.read(buf); if (n < 0) break; md.update(buf, 0, n) } }
    return md.digest().joinToString("") { "%02x".format(it) }
}

/** Downloads [url] to [dest] unless it is already there with [sha256]; fails on any other digest. */
fun fetchPinned(url: String, sha256: String, dest: File) {
    if (dest.isFile && sha256Hex(dest) == sha256) return
    dest.parentFile.mkdirs()
    val tmp = File(dest.path + ".part")
    URI(url).toURL().openStream().use { input -> tmp.outputStream().use { input.copyTo(it) } }
    val got = sha256Hex(tmp)
    if (got != sha256) { tmp.delete(); throw GradleException("$url: sha256 $got, pinned $sha256") }
    if (!tmp.renameTo(dest)) throw GradleException("cannot move $tmp to $dest")
}

val fetchLlamaCpp = tasks.register("fetchLlamaCpp") {
    description = "Downloads and checks the pinned llama.cpp source tarball and extracts it for the litert2 native build."
    val stamp = File(llamaCppSrc, ".kinherd-source-sha256")
    inputs.property("sha256", llamaCppSha256)
    outputs.file(stamp)
    doLast {
        val tarball = File(gradle.gradleUserHomeDir, "caches/kinherd/llama.cpp-$llamaCppTag.tar.gz")
        fetchPinned(llamaCppUrl, llamaCppSha256, tarball)
        if (stamp.isFile && stamp.readText().trim() == llamaCppSha256) return@doLast
        val tmp = File(llamaCppSrc.parentFile, "extract")
        delete(tmp, llamaCppSrc)
        copy { from(tarTree(resources.gzip(tarball))); into(tmp) }
        val top = tmp.listFiles()?.singleOrNull { it.isDirectory } ?: throw GradleException("$tarball: expected one top directory")
        if (!top.renameTo(llamaCppSrc)) throw GradleException("cannot move $top to $llamaCppSrc")
        delete(tmp)
        stamp.writeText(llamaCppSha256 + "\n")
    }
}

// -PllamaVulkan=true (with the SDK's cmake/<version>/bin on PATH, for ninja): debug APKs only get llama.cpp's Vulkan backend (llm.gpuLayers > 0 on the Mali GPU), to measure it;
// release APKs stay CPU only. Build-time headers only, from KhronosGroup at pinned release tags, checked like llama.cpp:
// Vulkan-Headers (vulkan.hpp) and SPIRV-Headers (spirv.hpp), 1.3.275 like the NDK's Vulkan C headers and libvulkan.
val llamaVulkan = project.findProperty("llamaVulkan") == "true"
val vulkanHeaders = listOf(
    Triple("vulkan-headers", "https://github.com/KhronosGroup/Vulkan-Headers/archive/refs/tags/v1.3.275.tar.gz",
        "7161da645dbd33fd4ea61eec08e0d77389a640010acbf4afc00234f84df9b314"),
    Triple("spirv-headers", "https://github.com/KhronosGroup/SPIRV-Headers/archive/refs/tags/vulkan-sdk-1.3.275.0.tar.gz",
        "d46b261f1fbc5e85022cb2fada9a6facb5b0c9932b45007a77fe05639a605bd1"))
val vulkanDir = layout.buildDirectory.dir("vulkan").get().asFile
val fetchVulkanHeaders = tasks.register("fetchVulkanHeaders") {
    description = "Downloads and checks the pinned Vulkan-Headers and SPIRV-Headers for a -PllamaVulkan=true debug build."
    vulkanHeaders.forEach { (name, _, sha) -> inputs.property(name, sha); outputs.dir(File(vulkanDir, name)) }
    doLast {
        for ((name, url, sha) in vulkanHeaders) {
            val dest = File(vulkanDir, name)
            val stamp = File(dest, ".kinherd-source-sha256")
            val tarball = File(gradle.gradleUserHomeDir, "caches/kinherd/$name-${url.substringAfterLast('/')}")
            fetchPinned(url, sha, tarball)
            if (stamp.isFile && stamp.readText().trim() == sha && File(dest, "include").isDirectory) continue
            val tmp = File(vulkanDir, "extract-$name")
            delete(tmp, dest)
            copy { from(tarTree(resources.gzip(tarball))); into(tmp) }
            val top = tmp.listFiles()?.singleOrNull { it.isDirectory } ?: throw GradleException("$tarball: expected one top directory")
            if (!top.renameTo(dest)) throw GradleException("cannot move $top to $dest")
            delete(tmp)
            stamp.writeText(sha + "\n")
        }
    }
}

// The licence texts of what the litert2 library links (MIT: llama.cpp/ggml, nlohmann/json) go into the APK as assets.
val llamaCppNotices = tasks.register<Copy>("llamaCppNotices") {
    dependsOn(fetchLlamaCpp)
    from(File(llamaCppSrc, "LICENSE")) { rename { "LICENSE-llama.cpp.txt" } }
    from(File(llamaCppSrc, "licenses/LICENSE-jsonhpp")) { rename { "LICENSE-nlohmann-json.txt" } }
    into(layout.buildDirectory.dir("generated/llamaNotices/licenses"))
}

val fetchTestGguf = tasks.register("fetchTestGguf") {
    description = "Downloads and checks the tiny GGUF used by the litert2 instrumented JNI smoke test."
    val out = layout.buildDirectory.file("generated/llamaTestAssets/stories260K.gguf").get().asFile
    inputs.property("sha256", testGgufSha256)
    outputs.file(out)
    doLast { fetchPinned(testGgufUrl, testGgufSha256, out) }
}

android {
    namespace = "dev.kinherd.app"
    compileSdk = 36
    // One pinned NDK and CMake for the litert2 llama.cpp build, locally and in CI (AGP installs them when missing).
    ndkVersion = "29.0.14206865"
    externalNativeBuild { cmake { path = file("src/litert2/cpp/CMakeLists.txt"); version = "3.31.6" } }
    defaultConfig {
        applicationId = "dev.kinherd.app"; minSdk = 30; targetSdk = 34
        // node-release.yml sets both from the tag node-vX.Y.Z (versionCode X*1000000 + Y*1000 + Z): the in-app updater
        // offers a hub release whose APK versionCode is higher than this build's (docs/UPDATES.md)
        versionCode = (project.findProperty("aigwVersionCode") as String?)?.toInt() ?: 2
        versionName = (project.findProperty("aigwVersionName") as String?) ?: "0.2"
        ndk { abiFilters += listOf("armeabi-v7a", "arm64-v8a") } // the TV is 32-bit only; the phone is arm64
    }
    // One runtime per APK; both keep applicationId dev.kinherd.app (a device installs one flavor; debug builds: .debug).
    flavorDimensions += "runtime"
    productFlavors {
        create("litert2") { // phone: CompiledModel GPU/NPU + CPU Interpreter, and the llama.cpp chat runtime (arm64 only)
            dimension = "runtime"; isDefault = true; versionNameSuffix = "-litert2"
            externalNativeBuild {
                cmake {
                    abiFilters += "arm64-v8a"
                    // llama.cpp is always built optimised: a -O0 ggml is unusably slow, also in debug APKs
                    arguments += listOf("-DCMAKE_BUILD_TYPE=Release", "-DANDROID_STL=c++_static",
                        "-DKINHERD_LLAMA_SRC=${llamaCppSrc.absolutePath}", "-DKINHERD_LLAMA_SHA256=$llamaCppSha256")
                }
            }
        }
        create("nnapi") { // TV: classic Interpreter + NNAPI delegate; no native code of its own (the CMake project is empty)
            dimension = "runtime"; versionNameSuffix = "-nnapi"
            externalNativeBuild { cmake { abiFilters += "armeabi-v7a"; arguments += "-DKINHERD_NO_NATIVE=ON" } }
        }
    }
    packaging { jniLibs { pickFirsts += "**/libc++_shared.so"; useLegacyPackaging = true } }
    compileOptions { sourceCompatibility = JavaVersion.VERSION_17; targetCompatibility = JavaVersion.VERSION_17 }
    buildFeatures { aidl = true; buildConfig = true } // IGatewayService (same-device IPC); BuildConfig for the UI
    // Release signing (docs/UPDATES.md "Release signing key"): the ONE key every installed release APK is signed with.
    // Set AIGW_ANDROID_KEYSTORE (path to the PKCS12 keystore) plus AIGW_ANDROID_STORE_PASSWORD, AIGW_ANDROID_KEY_ALIAS and
    // AIGW_ANDROID_KEY_PASSWORD (CI fills them from GitHub secrets). Without them local release builds fall back to the
    // debug key (never distribute those); -PaigwRequireReleaseKey=true (tagged CI releases) makes that a build error.
    val releaseKeystore = System.getenv("AIGW_ANDROID_KEYSTORE")?.takeIf { it.isNotBlank() }?.let { file(it) }
    if (releaseKeystore != null) {
        signingConfigs.create("release") {
            storeFile = releaseKeystore
            storeType = "PKCS12"
            storePassword = System.getenv("AIGW_ANDROID_STORE_PASSWORD")
            keyAlias = System.getenv("AIGW_ANDROID_KEY_ALIAS")
            keyPassword = System.getenv("AIGW_ANDROID_KEY_PASSWORD")
        }
    } else if (project.findProperty("aigwRequireReleaseKey") == "true") {
        throw GradleException("aigwRequireReleaseKey=true but AIGW_ANDROID_KEYSTORE is not set: refusing to build a release APK with the debug key")
    }
    buildTypes {
        // Debug-only UI preview: `gradle -PuiPreview=true assembleLitert2Debug` builds an APK whose MainActivity cycles
        // through every screen with fake state (for screenshots without unpairing a device). Never set in release.
        getByName("debug") {
            // dev.kinherd.app.debug: a debug build installs next to the release app instead of replacing it (other signer,
            // own data, own permission ${applicationId}.permission.USE_GATEWAY). Release builds keep dev.kinherd.app.
            // -PdebugSameAppId=true keeps dev.kinherd.app (replaces the release app): for the route bench's IPC path.
            if (project.findProperty("debugSameAppId") != "true") applicationIdSuffix = ".debug"
            buildConfigField("boolean", "LLAMA_VULKAN", llamaVulkan.toString()) // the engine has a Vulkan backend
            if (llamaVulkan) externalNativeBuild {
                cmake {
                    arguments += listOf("-DKINHERD_LLAMA_VULKAN=ON", "-DKINHERD_VULKAN_HEADERS=${File(vulkanDir, "vulkan-headers").absolutePath}",
                        "-DKINHERD_SPIRV_HEADERS=${File(vulkanDir, "spirv-headers").absolutePath}")
                }
            }
            buildConfigField("boolean", "UI_PREVIEW", (project.findProperty("uiPreview") == "true").toString())
            // -PuiPreviewFontScale=1.3: the preview tour at a large font scale, without changing the device's settings
            buildConfigField("float", "UI_PREVIEW_FONT_SCALE", "${(project.findProperty("uiPreviewFontScale") as String?)?.toFloatOrNull() ?: 0f}f")
        }
        getByName("release") {
            buildConfigField("boolean", "UI_PREVIEW", "false")
            buildConfigField("boolean", "LLAMA_VULKAN", "false")
            buildConfigField("float", "UI_PREVIEW_FONT_SCALE", "0f")
            // R8: shrink code and resources (keep rules in proguard-rules.pro).
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
            signingConfig = signingConfigs.findByName("release") ?: signingConfigs.getByName("debug")
        }
    }
    testOptions { unitTests.isReturnDefaultValues = true }
    sourceSets {
        getByName("litert2") { assets.directories.add(layout.buildDirectory.dir("generated/llamaNotices").get().asFile.path) }
        getByName("androidTestLitert2") { assets.directories.add(layout.buildDirectory.dir("generated/llamaTestAssets").get().asFile.path) }
    }
    defaultConfig { testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner" }
}
// Device tests run on EVERY attached device unless ANDROID_SERIAL names one: a physical phone on USB (someone's own
// device) would get the test APKs installed, run and removed. Connected test tasks therefore refuse to start while a
// physical device is attached and ANDROID_SERIAL is unset; set ANDROID_SERIAL=emulator-5554 (or the device you mean).
val adbFile = androidComponents.sdkComponents.adb
val connectedGuard = providers.environmentVariable("ANDROID_SERIAL").orNull
tasks.configureEach {
    if (name.startsWith("connected") && name.endsWith("AndroidTest")) doFirst {
        if (connectedGuard.isNullOrBlank()) {
            val out = try {
                ProcessBuilder(adbFile.get().asFile.absolutePath, "devices").redirectErrorStream(true).start().inputStream.bufferedReader().readText()
            } catch (e: Exception) { "" }
            val physical = out.lines().drop(1).map { it.trim() }.filter { it.endsWith("\tdevice") && !it.startsWith("emulator-") }
            if (physical.isNotEmpty())
                throw GradleException("A physical device is attached and ANDROID_SERIAL is not set: device tests would run on it too. " +
                    "Set ANDROID_SERIAL to the device to test (e.g. ANDROID_SERIAL=emulator-5554), or unplug the phone.")
        }
    }
}

// AGP names the CMake tasks by build type and ABI only, so they cannot be told apart by flavor: every CMake configure
// waits for the pinned llama.cpp source (a cached download), and the nnapi flavor's configure stops early (no targets).
tasks.configureEach {
    if (name.startsWith("configureCMake") || name.startsWith("generateJsonModel")) dependsOn(fetchLlamaCpp)
    // (the litert2 CMake tasks are named Release[...] in every variant: CMAKE_BUILD_TYPE=Release is forced)
    if (llamaVulkan && (name.startsWith("configureCMake") || name.startsWith("generateJsonModel"))) dependsOn(fetchVulkanHeaders)
    if (name.startsWith("merge") && name.contains("Litert2") && name.endsWith("Assets")) dependsOn(llamaCppNotices)
    if (name.startsWith("merge") && name.contains("AndroidTest") && name.endsWith("Assets")) dependsOn(fetchTestGguf)
    // release builds run lint vital, which reads the asset directories too
    if (name.contains("lint", ignoreCase = true) && name.contains("Litert2")) dependsOn(llamaCppNotices)
    if (name.contains("lint", ignoreCase = true) && name.contains("AndroidTest") && name.contains("Litert2")) dependsOn(fetchTestGguf)
}
dependencies {
    implementation(project(":bc-ed25519"))                                 // Ed25519 (BouncyCastle subset, shared with :client)
    implementation("com.google.android.material:material:1.12.0")          // Material 3 UI (brings AppCompat, Fragment, CardView)
    implementation("androidx.activity:activity:1.8.0")                     // edge-to-edge, ActivityResult contracts
    implementation("androidx.swiperefreshlayout:swiperefreshlayout:1.1.0") // pull-to-refresh (dashboard, model detail)
    implementation("com.journeyapps:zxing-android-embedded:4.3.0")         // pairing QR scanner (phone; TVs use code entry)
    "litert2Implementation"("com.google.ai.edge.litert:litert:2.3.2")     // LiteRT 2: CompiledModel API + classic Interpreter
    "litert2Implementation"("com.google.ai.edge.litert:litert-gpu:2.3.2") // GPU accelerator
    "nnapiImplementation"("com.google.ai.edge.litert:litert:1.4.2")       // LiteRT 1.x: Interpreter + NnApiDelegate (no 2.x deps)
    debugImplementation(project(":client"))                               // debug-only route benchmark (src/debug)
    implementation("org.nanohttpd:nanohttpd:2.3.1")                        // tiny embedded HTTP(S) server
    implementation("com.squareup.okhttp3:okhttp:5.4.0")                    // node → hub WebSocket (pure JVM, works on armeabi-v7a)
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")                           // real org.json (android.jar's is stubbed)
    testImplementation("com.squareup.okhttp3:mockwebserver3:5.4.0")        // fake hub for package download / pairing tests
    androidTestImplementation("androidx.test:runner:1.6.2")                // instrumented tests (litert2 llama.cpp JNI smoke test)
    androidTestImplementation("androidx.test.ext:junit:1.2.1")
}
