# SPDX-License-Identifier: Apache-2.0
# libkinherd_llama.so: llama.cpp (static, CPU backend) plus the JNI chat engine of the litert2 flavor, arm64-v8a only.
# app/build.gradle.kts downloads the pinned llama.cpp release tarball, checks its SHA-256 and passes the extracted
# tree as KINHERD_LLAMA_SRC with the digest it was checked against.
cmake_minimum_required(VERSION 3.22)
project(kinherd_llama C CXX)

if(KINHERD_NO_NATIVE) # the nnapi (TV) flavor: nothing to build
    return()
endif()

if(NOT ANDROID_ABI STREQUAL "arm64-v8a")
    message(FATAL_ERROR "kinherd_llama is built for arm64-v8a only (got ${ANDROID_ABI})")
endif()
if(NOT KINHERD_LLAMA_SRC OR NOT KINHERD_LLAMA_SHA256)
    message(FATAL_ERROR "KINHERD_LLAMA_SRC and KINHERD_LLAMA_SHA256 must be set (app/build.gradle.kts fetchLlamaCpp)")
endif()
set(stamp_file "${KINHERD_LLAMA_SRC}/.kinherd-source-sha256")
if(NOT EXISTS "${stamp_file}")
    message(FATAL_ERROR "${KINHERD_LLAMA_SRC}: no source stamp; run the fetchLlamaCpp Gradle task")
endif()
file(READ "${stamp_file}" stamp)
string(STRIP "${stamp}" stamp)
if(NOT stamp STREQUAL KINHERD_LLAMA_SHA256)
    message(FATAL_ERROR "${KINHERD_LLAMA_SRC}: source stamp ${stamp} is not the pinned ${KINHERD_LLAMA_SHA256}")
endif()
set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${stamp_file}")

# Everything static and in one shared object; unused code (model download, HTTP client) is dropped by --gc-sections.
set(BUILD_SHARED_LIBS OFF CACHE BOOL "" FORCE)
set(CMAKE_POSITION_INDEPENDENT_CODE ON)
string(APPEND CMAKE_C_FLAGS " -ffunction-sections -fdata-sections")
string(APPEND CMAKE_CXX_FLAGS " -ffunction-sections -fdata-sections")

set(LLAMA_BUILD_COMMON    ON  CACHE BOOL "" FORCE) # chat templates (jinja), tool-call and reasoning parsers, sampling
set(LLAMA_BUILD_TESTS     OFF CACHE BOOL "" FORCE)
set(LLAMA_BUILD_TOOLS     OFF CACHE BOOL "" FORCE)
set(LLAMA_BUILD_EXAMPLES  OFF CACHE BOOL "" FORCE)
set(LLAMA_BUILD_SERVER    OFF CACHE BOOL "" FORCE)
set(LLAMA_BUILD_APP       OFF CACHE BOOL "" FORCE)
set(LLAMA_BUILD_UI        OFF CACHE BOOL "" FORCE)
set(LLAMA_OPENSSL         OFF CACHE BOOL "" FORCE)
set(LLAMA_SUBPROCESS      OFF CACHE BOOL "" FORCE)
set(LLAMA_LLGUIDANCE      OFF CACHE BOOL "" FORCE)
set(GGML_NATIVE           OFF CACHE BOOL "" FORCE)
set(GGML_OPENMP           OFF CACHE BOOL "" FORCE) # ggml's own thread pool; no libomp in the APK
set(GGML_LLAMAFILE        OFF CACHE BOOL "" FORCE)
set(GGML_CPU_KLEIDIAI     OFF CACHE BOOL "" FORCE) # would download more sources at configure time
set(GGML_BACKEND_DL       OFF CACHE BOOL "" FORCE)
set(GGML_CPU_ALL_VARIANTS OFF CACHE BOOL "" FORCE)
set(GGML_VULKAN           OFF CACHE BOOL "" FORCE) # CPU first; Vulkan on the Mali GPU is a later measurement
# Baseline of the phone recipes (Tensor G2: Cortex-X1/A78/A55): dot product and fp16 arithmetic. The Java side checks
# the CPU features before it loads this library.
set(GGML_CPU_ARM_ARCH "armv8.2-a+dotprod+fp16" CACHE STRING "" FORCE)

add_subdirectory("${KINHERD_LLAMA_SRC}" llama.cpp EXCLUDE_FROM_ALL)

add_library(kinherd_llama SHARED kinherd_llama_jni.cpp chat_engine.cpp)
target_compile_features(kinherd_llama PRIVATE cxx_std_17)
target_compile_definitions(kinherd_llama PRIVATE KINHERD_LLAMA_SHA256="${KINHERD_LLAMA_SHA256}")
set_target_properties(kinherd_llama PROPERTIES CXX_VISIBILITY_PRESET hidden VISIBILITY_INLINES_HIDDEN ON)
target_link_libraries(kinherd_llama PRIVATE llama-common llama ggml log)
target_link_options(kinherd_llama PRIVATE -Wl,--gc-sections -Wl,--exclude-libs,ALL -Wl,--no-undefined
    -Wl,-z,max-page-size=16384)
