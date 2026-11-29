# SPDX-License-Identifier: Apache-2.0
# libkinherd_llama.so: llama.cpp (static, CPU backend; Vulkan too in -PllamaVulkan=true debug builds) plus the JNI chat engine of the litert2 flavor, arm64-v8a only.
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
# Vulkan (llm.gpuLayers > 0): only in debug APKs built with -PllamaVulkan=true (app/build.gradle.kts), for measuring the
# Mali GPU; release builds are always CPU only. The pinned Vulkan-Headers (vulkan.hpp, same 1.3.275 as the NDK's C
# headers and libvulkan) and SPIRV-Headers (spirv.hpp) come from KINHERD_VULKAN_HEADERS / KINHERD_SPIRV_HEADERS, the
# shader compiler is the NDK's own glslc.
if(KINHERD_LLAMA_VULKAN)
    if(NOT KINHERD_VULKAN_HEADERS OR NOT KINHERD_SPIRV_HEADERS)
        message(FATAL_ERROR "KINHERD_LLAMA_VULKAN needs KINHERD_VULKAN_HEADERS and KINHERD_SPIRV_HEADERS (app/build.gradle.kts fetchVulkanHeaders)")
    endif()
    if(CMAKE_HOST_SYSTEM_NAME STREQUAL "Darwin")
        set(kinherd_ndk_host darwin-x86_64)
    else()
        set(kinherd_ndk_host linux-x86_64)
    endif()
    set(GGML_VULKAN ON CACHE BOOL "" FORCE)
    set(Vulkan_GLSLC_EXECUTABLE "${CMAKE_ANDROID_NDK}/shader-tools/${kinherd_ndk_host}/glslc" CACHE FILEPATH "" FORCE)
    # ggml-vulkan asks for a SPIRV-Headers package and includes <spirv/unified1/spirv.hpp>: a config for the pinned tree
    set(kinherd_spirv_cfg "${CMAKE_BINARY_DIR}/spirv-headers-config")
    file(WRITE "${kinherd_spirv_cfg}/SPIRV-HeadersConfig.cmake"
        "if(NOT TARGET SPIRV-Headers::SPIRV-Headers)\n"
        "  add_library(SPIRV-Headers::SPIRV-Headers INTERFACE IMPORTED)\n"
        "  set_target_properties(SPIRV-Headers::SPIRV-Headers PROPERTIES INTERFACE_INCLUDE_DIRECTORIES \"${KINHERD_SPIRV_HEADERS}/include\")\n"
        "endif()\n")
    set(SPIRV-Headers_DIR "${kinherd_spirv_cfg}" CACHE PATH "" FORCE)
    # one include directory for ggml-vulkan's Vulkan::Vulkan target: the pinned vulkan/ (C + vulkan.hpp, 1.3.275 like the
    # NDK's libvulkan), vk_video/ and spirv/
    set(kinherd_vk_inc "${CMAKE_BINARY_DIR}/vulkan-include")
    file(MAKE_DIRECTORY "${kinherd_vk_inc}")
    foreach(d "${KINHERD_VULKAN_HEADERS}/include/vulkan" "${KINHERD_VULKAN_HEADERS}/include/vk_video" "${KINHERD_SPIRV_HEADERS}/include/spirv")
        get_filename_component(n "${d}" NAME)
        file(CREATE_LINK "${d}" "${kinherd_vk_inc}/${n}" SYMBOLIC)
    endforeach()
    set(Vulkan_INCLUDE_DIR "${kinherd_vk_inc}" CACHE PATH "" FORCE)
    # ggml builds its host program vulkan-shaders-gen as an ExternalProject (host compilers found by ggml itself). Its
    # nested cmake looks for ninja on PATH only (AGP passes its ninja to this project alone): fail here with the fix
    # instead of deep in the shader build
    find_program(kinherd_path_ninja ninja NO_CMAKE_FIND_ROOT_PATH NO_CACHE)
    if(NOT kinherd_path_ninja)
        message(FATAL_ERROR "-PllamaVulkan=true: put the Android SDK's cmake/<version>/bin (it has ninja) on PATH, then build again")
    endif()
else()
    set(GGML_VULKAN OFF CACHE BOOL "" FORCE)
endif()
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
