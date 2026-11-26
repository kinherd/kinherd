# SPDX-License-Identifier: Apache-2.0
# R8 rules for release builds (both flavors). Libraries' own consumer rules (AndroidX, Material, OkHttp, LiteRT)
# apply on top; these cover what they do not: JNI entry points, reflection, and classes other apps bind to.

# Keep names readable in crash reports and the diagnostics log; obfuscation buys nothing for an open-source app.
-dontobfuscate
-keepattributes SourceFile,LineNumberTable,*Annotation*,Signature,InnerClasses,EnclosingMethod

# LiteRT / TensorFlow Lite: native code calls back into Java (NativeInterpreterWrapper, delegates, tensors) by name,
# and the delegates (GPU, NNAPI's NnApiDelegate) are looked up reflectively by the runtime.
-keep class org.tensorflow.lite.** { *; }
-keep interface org.tensorflow.lite.** { *; }
-keep class com.google.ai.edge.litert.** { *; }
-keep interface com.google.ai.edge.litert.** { *; }
-keepclasseswithmembernames,includedescriptorclasses class * { native <methods>; }
-dontwarn org.tensorflow.lite.**
-dontwarn com.google.ai.edge.litert.**
-dontwarn com.google.android.gms.**

# BouncyCastle: only the Ed25519 (rfc8032) subset is packaged (bc-ed25519); kept whole so a verify path that is
# rarely taken (packages, recipes, receipts) cannot be stripped, and the classes the subset leaves out are expected.
-keep class org.bouncycastle.math.ec.rfc8032.** { *; }
-dontwarn org.bouncycastle.**

# OkHttp / Okio: optional TLS providers and platform hooks it probes for at runtime.
-dontwarn okhttp3.internal.platform.**
-dontwarn org.conscrypt.**
-dontwarn org.openjsse.**
-dontwarn javax.annotation.**

# NanoHTTPD: reads META-INF/nanohttpd/*.properties (kept as resources); nothing reflective, but tolerate its
# optional javax/servlet-style references.
-dontwarn fi.iki.elonen.**

# zxing (pairing QR): pure Java; the scanner activity is kept through the manifest.
-dontwarn com.google.zxing.**

# Same-device IPC: other apps bind LocalGatewayService with the same AIDL interface.
-keep class dev.kinherd.app.IGatewayService { *; }
-keep class dev.kinherd.app.IGatewayService$* { *; }

# android.os.SystemProperties is read reflectively in NodeDevice (hidden API, present on every device).
-dontwarn android.os.SystemProperties

# Room (via WorkManager): Room finds the generated <Database>_Impl by name at runtime. R8 folded that lookup in the
# minified litert2 build (crash at start: "Failed to create an instance of class
# androidx.work.impl.WorkDatabase.canonicalName"), so keep the databases, their generated classes and the lookup.
-keep class * extends androidx.room.RoomDatabase { <init>(); }
-keep class **_Impl { <init>(); }
-keep class androidx.room.util.KClassUtil { *; }
-keep class androidx.room.Room { *; }

# The litert2 chat runtime is found by name (dev.kinherd.app.chat.ChatModels.IMPL); its JNI throws LlamaException
# and calls LlamaEngine.ChunkSink.onChunk by name.
-keep class dev.kinherd.app.llm.ChatHost { public static ** create(...); }
-keep class dev.kinherd.app.llm.LlamaException { <init>(int, java.lang.String, java.lang.String); }
-keep interface dev.kinherd.app.llm.LlamaEngine$ChunkSink { *; }
