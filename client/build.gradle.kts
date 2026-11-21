// SPDX-License-Identifier: Apache-2.0

plugins { id("com.android.library") }
android {
    namespace = "dev.kinherd.client"
    compileSdk = 36
    defaultConfig {
        minSdk = 30
        consumerProguardFiles("consumer-rules.pro")
    }
    buildFeatures { aidl = true } // IGatewayService, identical to the gateway's copy
    compileOptions { sourceCompatibility = JavaVersion.VERSION_17; targetCompatibility = JavaVersion.VERSION_17 }
    testOptions { unitTests.isReturnDefaultValues = true }
}
dependencies {
    implementation(project(":bc-ed25519")) // Ed25519 signing of use receipts (BouncyCastle rfc8032 subset, shared with :app)
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303") // real org.json (android.jar's is stubbed)
}
