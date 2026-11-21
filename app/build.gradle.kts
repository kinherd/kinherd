// SPDX-License-Identifier: Apache-2.0

plugins { id("com.android.application") }
android {
    namespace = "dev.kinherd.app"
    compileSdk = 36
    defaultConfig {
        applicationId = "dev.kinherd.app"; minSdk = 30; targetSdk = 34
        // node-release.yml sets both from the tag node-vX.Y.Z (versionCode X*1000000 + Y*1000 + Z): the in-app updater
        // offers a hub release whose APK versionCode is higher than this build's (docs/UPDATES.md)
        versionCode = (project.findProperty("aigwVersionCode") as String?)?.toInt() ?: 2
        versionName = (project.findProperty("aigwVersionName") as String?) ?: "0.2"
        ndk { abiFilters += listOf("armeabi-v7a", "arm64-v8a") } // the TV is 32-bit only; the phone is arm64
    }
    // One runtime per APK; both keep applicationId dev.kinherd.app (a device installs one flavor).
    flavorDimensions += "runtime"
    productFlavors {
        create("litert2") { dimension = "runtime"; isDefault = true; versionNameSuffix = "-litert2" } // phone: CompiledModel GPU/NPU + CPU Interpreter
        create("nnapi") { dimension = "runtime"; versionNameSuffix = "-nnapi" }                       // TV: classic Interpreter + NNAPI delegate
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
            buildConfigField("boolean", "UI_PREVIEW", (project.findProperty("uiPreview") == "true").toString())
            // -PuiPreviewFontScale=1.3: the preview tour at a large font scale, without changing the device's settings
            buildConfigField("float", "UI_PREVIEW_FONT_SCALE", "${(project.findProperty("uiPreviewFontScale") as String?)?.toFloatOrNull() ?: 0f}f")
        }
        getByName("release") {
            buildConfigField("boolean", "UI_PREVIEW", "false")
            buildConfigField("float", "UI_PREVIEW_FONT_SCALE", "0f")
            // R8: shrink code and resources (keep rules in proguard-rules.pro).
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
            signingConfig = signingConfigs.findByName("release") ?: signingConfigs.getByName("debug")
        }
    }
    testOptions { unitTests.isReturnDefaultValues = true }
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
}
