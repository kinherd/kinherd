// SPDX-License-Identifier: Apache-2.0

// Ed25519 (org.bouncycastle.math.ec.rfc8032) from BouncyCastle's lightweight code, shared by :app (recipe + package
// signatures) and :client (per-use receipts). API 30 has no platform Ed25519 (JCA gets it in API 33) and debug APKs
// are not minified, so only the classes Ed25519 can reach (classes.txt, ~0.6 MB of the 8.5 MB jar) are packed into
// this module's jar. Depend on it with implementation(project(":bc-ed25519")); there are no sources here.
plugins { `java-library` }
java { sourceCompatibility = JavaVersion.VERSION_17; targetCompatibility = JavaVersion.VERSION_17 }
val bcSource: Configuration by configurations.creating { isTransitive = false }
dependencies { bcSource("org.bouncycastle:bcprov-jdk18on:1.86") }
tasks.jar {
    val list = file("classes.txt")
    inputs.file(list)
    from({ zipTree(bcSource.singleFile) }) {
        include(list.readLines().map { it.trim() }.filter { it.isNotEmpty() && !it.startsWith("#") }
            .map { it.replace('.', '/') + ".class" })
    }
}
// Consumers (AGP included) must see the jar, not the empty classes directory java-library would offer in-build.
configurations.named("apiElements") { outgoing.variants.clear() }
configurations.named("runtimeElements") { outgoing.variants.clear() }
