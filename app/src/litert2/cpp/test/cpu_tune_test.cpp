// SPDX-License-Identifier: Apache-2.0
// Host test of the start-up tuner's choices: c++ -std=c++17 -I.. cpu_tune_test.cpp && ./a.out
#include "cpu_tune.h"

#include <cstdio>
#include <cstdlib>

using namespace kinherd;

static int fails = 0;
#define CHECK(c) do { if (!(c)) { std::fprintf(stderr, "FAIL %s:%d %s\n", __FILE__, __LINE__, #c); fails++; } } while (0)

static std::vector<CpuFreq> pixel7pro(int upto) { // Tensor G2: 4x A55 1.80 GHz, 2x A78 2.35, 2x X1 2.85
    const long khz[8] = {1803000, 1803000, 1803000, 1803000, 2348000, 2348000, 2850000, 2850000};
    std::vector<CpuFreq> v;
    for (int c = 0; c <= upto; c++) v.push_back({c, khz[c]});
    return v;
}

int main() {
    CHECK(cpu_list({}) == "");
    CHECK(cpu_list({4, 5, 6, 7}) == "4-7");
    CHECK(cpu_list({0, 1, 2, 3, 6, 7}) == "0-3,6-7");
    CHECK(cpu_list({2, 5}) == "2,5");

    { // on screen (top-app, CPUs 0-7): configured, the big cores, the X1s, all
        auto v = tune_variants(pixel7pro(7), 4);
        CHECK(v.size() == 4);
        CHECK(variant_name(v[0]) == "4 threads");
        CHECK(variant_name(v[1]) == "4 threads on 4-7");
        CHECK(variant_name(v[2]) == "2 threads on 6-7");
        CHECK(variant_name(v[3]) == "8 threads on 0-7");
    }
    { // a foreground service (CPUs 0-5): the A78s are the big ones and the fastest at once
        auto v = tune_variants(pixel7pro(5), 4);
        CHECK(v.size() == 3);
        CHECK(variant_name(v[1]) == "2 threads on 4-5");
        CHECK(variant_name(v[2]) == "6 threads on 0-5"); // the A55s too: prompt batches
    }
    { // unknown clocks or one cluster: one thread per CPU, unless that is the configured count
        std::vector<CpuFreq> same{{0, 0}, {1, 0}, {2, 0}, {3, 0}};
        CHECK(tune_variants(same, 4).size() == 1);
        auto v = tune_variants(same, 2);
        CHECK(v.size() == 2 && variant_name(v[1]) == "4 threads on 0-3");
        CHECK(tune_variants({}, 4).size() == 1);
        std::vector<CpuFreq> many;
        for (int c = 0; c < 12; c++) many.push_back({c, 3000000});
        CHECK(tune_variants(many, 4).back().threads == 8);
    }
    { // pick per phase: the fastest only when >= 3% better than the configured one
        TuneSample base{10, 100}, a_bit{10, 98}, much{10, 80}, fast_prompt{5, 120};
        const auto D = &TuneSample::decode_ms, P = &TuneSample::prefill_ms;
        CHECK(tune_pick({{base, base}, {a_bit, a_bit}}, D) == 0);
        CHECK(tune_pick({{base, base}, {much, much}, {a_bit}}, D) == 1);
        CHECK(tune_pick({{base}, {}, {much}}, D) == 2);   // a variant that was not measured is skipped
        CHECK(tune_pick({{}, {much}}, D) == 0);           // no baseline sample: keep the configured threads
        // decode and prompt can pick different variants (2 fast cores decode, more cores read the prompt)
        CHECK(tune_pick({{base}, {much}, {fast_prompt}}, D) == 1);
        CHECK(tune_pick({{base}, {much}, {fast_prompt}}, P) == 2);
    }
    if (fails) return 1;
    std::puts("cpu_tune_test: all passed");
    return 0;
}
