// SPDX-License-Identifier: Apache-2.0
// JNI glue of dev.kinherd.app.llm.LlamaEngine (litert2 flavor). Handles are ChatEngine pointers; errors become
// dev.kinherd.app.llm.LlamaException(status, code, message).
#include "chat_engine.h"

#include "llama.h"

#include <android/log.h>
#include <jni.h>

#include <cstdlib>
#include <string>

namespace {

const char * TAG = "kinherd-llama";

// llama.cpp logs at warning and error level only: lower levels can carry prompt text.
void log_cb(ggml_log_level level, const char * text, void *) {
    if (level == GGML_LOG_LEVEL_ERROR) __android_log_write(ANDROID_LOG_ERROR, TAG, text);
    else if (level == GGML_LOG_LEVEL_WARN) __android_log_write(ANDROID_LOG_WARN, TAG, text);
}

std::string str(JNIEnv * env, jstring s) {
    if (!s) return {};
    const char * c = env->GetStringUTFChars(s, nullptr);
    std::string out(c ? c : "");
    if (c) env->ReleaseStringUTFChars(s, c);
    return out;
}

// Java strings take modified UTF-8 in NewStringUTF; go through a byte array and String(byte[], UTF_8) instead, so
// characters outside the BMP (emoji) survive.
jstring jstr(JNIEnv * env, const std::string & s) {
    jbyteArray bytes = env->NewByteArray((jsize) s.size());
    if (!bytes) return nullptr;
    env->SetByteArrayRegion(bytes, 0, (jsize) s.size(), reinterpret_cast<const jbyte *>(s.data()));
    jclass cls = env->FindClass("java/lang/String");
    jmethodID ctor = env->GetMethodID(cls, "<init>", "([BLjava/lang/String;)V");
    jstring cs = env->NewStringUTF("UTF-8");
    auto out = (jstring) env->NewObject(cls, ctor, bytes, cs);
    env->DeleteLocalRef(cs);
    env->DeleteLocalRef(bytes);
    env->DeleteLocalRef(cls);
    return out;
}

std::string utf8(JNIEnv * env, jstring s) {
    if (!s) return {};
    jclass cls = env->FindClass("java/lang/String");
    jmethodID get = env->GetMethodID(cls, "getBytes", "(Ljava/lang/String;)[B");
    jstring cs = env->NewStringUTF("UTF-8");
    auto bytes = (jbyteArray) env->CallObjectMethod(s, get, cs);
    std::string out;
    if (bytes) {
        jsize n = env->GetArrayLength(bytes);
        out.resize((size_t) n);
        env->GetByteArrayRegion(bytes, 0, n, reinterpret_cast<jbyte *>(&out[0]));
        env->DeleteLocalRef(bytes);
    }
    env->DeleteLocalRef(cs);
    env->DeleteLocalRef(cls);
    return out;
}

void throw_llama(JNIEnv * env, int status, const std::string & code, const std::string & msg) {
    if (env->ExceptionCheck()) return;
    jclass cls = env->FindClass("dev/kinherd/app/llm/LlamaException");
    if (!cls) return;
    jmethodID ctor = env->GetMethodID(cls, "<init>", "(ILjava/lang/String;Ljava/lang/String;)V");
    jstring jc = env->NewStringUTF(code.c_str());
    jstring jm = jstr(env, msg);
    auto ex = (jthrowable) env->NewObject(cls, ctor, (jint) status, jc, jm);
    if (ex) env->Throw(ex);
}

kinherd::ChatEngine * engine(jlong h) { return reinterpret_cast<kinherd::ChatEngine *>(h); }

} // namespace

extern "C" {

JNIEXPORT jint JNI_OnLoad(JavaVM *, void *) {
    setenv("GGML_NO_BACKTRACE", "1", 1); // ggml's abort handler would otherwise fork and exec a debugger
    llama_log_set(log_cb, nullptr);
    llama_backend_init();
    return JNI_VERSION_1_6;
}

JNIEXPORT jstring JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeVersion(JNIEnv * env, jclass) {
    return jstr(env, std::string(llama_version()) + " " + KINHERD_LLAMA_SHA256);
}

JNIEXPORT jlong JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeLoad(JNIEnv * env, jclass, jstring path, jstring lora_path,
        jfloat lora_scale, jint n_ctx, jint threads, jint batch, jstring kv_type, jint max_tokens, jstring cpu_mask,
        jint gpu_layers, jstring mtp_path, jint mtp_draft) {
    kinherd::EngineConfig cfg;
    cfg.n_ctx = n_ctx;
    cfg.n_threads = threads;
    cfg.n_threads_batch = threads;
    cfg.n_batch = batch;
    cfg.kv_type = str(env, kv_type);
    cfg.max_tokens = max_tokens;
    cfg.cpu_mask = str(env, cpu_mask); // null: ""
    cfg.tune = cfg.cpu_mask.empty();   // no package mask: the start-up tuner picks the threads and CPUs
    cfg.n_gpu_layers = gpu_layers;
    if (lora_path) { cfg.lora_path = str(env, lora_path); cfg.lora_scale = lora_scale; }
    if (mtp_path) { cfg.mtp_path = str(env, mtp_path); cfg.mtp_n_max = mtp_draft; }
    jclass thread_cls = env->FindClass("java/lang/Thread");
    jobject thread = env->CallStaticObjectMethod(thread_cls, env->GetStaticMethodID(thread_cls, "currentThread", "()Ljava/lang/Thread;"));
    jmethodID interrupted = env->GetMethodID(thread_cls, "isInterrupted", "()Z");
    cfg.stop = [=]() { return env->CallBooleanMethod(thread, interrupted) == JNI_TRUE; }; // an interrupt ends the load
    try {
        return reinterpret_cast<jlong>(kinherd::ChatEngine::load(str(env, path), cfg).release());
    } catch (const kinherd::EngineError & e) {
        throw_llama(env, e.status, e.code, e.what());
    } catch (const std::exception & e) {
        throw_llama(env, 500, "unavailable", e.what());
    }
    return 0;
}

JNIEXPORT jstring JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeInfo(JNIEnv * env, jclass, jlong h) {
    try {
        return jstr(env, engine(h)->info());
    } catch (const std::exception & e) {
        throw_llama(env, 500, "internal", e.what());
    }
    return nullptr;
}

JNIEXPORT jstring JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeComplete(JNIEnv * env, jclass, jlong h,
        jstring request, jobject sink, jlong ticket, jstring scope) {
    jmethodID on_chunk = nullptr;
    if (sink) {
        jclass cls = env->GetObjectClass(sink);
        on_chunk = env->GetMethodID(cls, "onChunk", "(Ljava/lang/String;)Z");
        env->DeleteLocalRef(cls);
        if (!on_chunk) return nullptr;
    }
    kinherd::ChunkSink cb = [&](const std::string & chunk) {
        jstring js = jstr(env, chunk);
        jboolean ok = env->CallBooleanMethod(sink, on_chunk, js);
        env->DeleteLocalRef(js);
        if (env->ExceptionCheck()) { env->ExceptionClear(); return false; }
        return ok == JNI_TRUE;
    };
    try {
        return jstr(env, engine(h)->complete(utf8(env, request), sink ? &cb : nullptr, (int64_t) ticket, scope ? utf8(env, scope) : std::string()));
    } catch (const kinherd::EngineError & e) {
        throw_llama(env, e.status, e.code, e.what());
    } catch (const std::exception & e) {
        throw_llama(env, 500, "internal", e.what());
    }
    return nullptr;
}

JNIEXPORT void JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeCancel(JNIEnv *, jclass, jlong h, jlong upto) {
    engine(h)->cancel((int64_t) upto);
}

JNIEXPORT void JNICALL Java_dev_kinherd_app_llm_LlamaEngine_nativeFree(JNIEnv *, jclass, jlong h) {
    delete engine(h);
}

} // extern "C"
