// SPDX-License-Identifier: Apache-2.0
#pragma once
// The start-up thread tuner's choices: which thread counts and CPU sets the engine times at load, and which one it
// keeps. Pure functions (no system calls), so they are tested on the host (app/src/litert2/cpp/test).

#include <algorithm>
#include <cstdio>
#include <string>
#include <vector>

namespace kinherd {

/** One CPU the engine may run on: its number and its highest clock (kHz; 0 when unknown). */
struct CpuFreq {
    int cpu;
    long max_khz;
};

/** A choice to time: this many threads, on these CPUs (empty: no pinning, the scheduler decides). */
struct TuneVariant {
    int threads;
    std::vector<int> cpus;
};

/** "4-7", "0-3,6,7": a sorted CPU list in the cpuMask notation ("" for none). */
inline std::string cpu_list(const std::vector<int> & cpus) {
    std::string out;
    for (size_t i = 0; i < cpus.size();) {
        size_t j = i;
        while (j + 1 < cpus.size() && cpus[j + 1] == cpus[j] + 1) j++;
        if (!out.empty()) out += ",";
        out += std::to_string(cpus[i]);
        if (j > i) out += "-" + std::to_string(cpus[j]);
        i = j + 1;
    }
    return out;
}

/** "4 threads" or "2 threads on 6-7". */
inline std::string variant_name(const TuneVariant & v) {
    return std::to_string(v.threads) + (v.threads == 1 ? " thread" : " threads") + (v.cpus.empty() ? "" : " on " + cpu_list(v.cpus));
}

/**
 * The variants for the CPUs this process may use (its cpuset: on a Pixel 7 Pro 0-7 for the app on screen, 0-5 for a
 * foreground service). First the configured thread count without pinning (what the engine did before the tuner),
 * then, when the CPUs have different clocks, all CPUs above the slowest cluster ("big"), the fastest cluster alone
 * ("prime") and every allowed CPU ("all"), one thread per CPU; with one clock, one thread per CPU (at most 8).
 * Duplicates are dropped.
 */
inline std::vector<TuneVariant> tune_variants(std::vector<CpuFreq> cpus, int configured_threads) {
    std::vector<TuneVariant> out{{configured_threads, {}}};
    if (cpus.empty()) return out;
    std::sort(cpus.begin(), cpus.end(), [](const CpuFreq & a, const CpuFreq & b) { return a.cpu < b.cpu; });
    long lo = cpus.front().max_khz, hi = lo;
    for (const auto & c : cpus) { lo = std::min(lo, c.max_khz); hi = std::max(hi, c.max_khz); }
    auto add = [&](std::vector<int> set) {
        if (set.empty()) return;
        if (set.size() > 8) set.resize(8);
        TuneVariant v{(int) set.size(), set};
        for (const auto & o : out) if (o.threads == v.threads && o.cpus == v.cpus) return;
        out.push_back(v);
    };
    if (lo > 0 && hi > lo) {
        std::vector<int> big, prime;
        for (const auto & c : cpus) {
            if (c.max_khz > lo) big.push_back(c.cpu);
            if (c.max_khz == hi) prime.push_back(c.cpu);
        }
        add(big);
        if (prime.size() < big.size()) add(prime);
        // every allowed CPU, the slow cluster too: for prompt batches ggml hands matmul chunks out dynamically, so
        // slow cores add throughput there (single-token decode waits for them, so the decode choice rarely keeps it)
        std::vector<int> all;
        for (const auto & c : cpus) all.push_back(c.cpu);
        if (all.size() > big.size()) add(all);
    } else {
        std::vector<int> all;
        for (const auto & c : cpus) all.push_back(c.cpu);
        if ((int) all.size() != configured_threads) add(all);
    }
    return out;
}

/** Milliseconds per token for one timed round of a variant. */
struct TuneSample {
    double prefill_ms = 0; // per prompt token, in one batch
    double decode_ms = 0;  // per generated token (median of the round's single-token steps)
};

/**
 * Index of the variant to keep for one phase (decode: &TuneSample::decode_ms, prompt: &TuneSample::prefill_ms), from
 * each variant's samples (one per round; a variant with none was not measured): the lowest median, but the first
 * variant (the configured one) unless the winner is at least 3% faster.
 */
inline size_t tune_pick(const std::vector<std::vector<TuneSample>> & samples, double TuneSample::*phase) {
    auto median = [](std::vector<double> v) {
        std::sort(v.begin(), v.end());
        size_t n = v.size();
        return n % 2 ? v[n / 2] : (v[n / 2 - 1] + v[n / 2]) / 2;
    };
    std::vector<double> score(samples.size(), -1);
    for (size_t i = 0; i < samples.size(); i++) {
        if (samples[i].empty()) continue;
        std::vector<double> v;
        for (const auto & s : samples[i]) v.push_back(s.*phase);
        score[i] = median(v);
    }
    if (score.empty() || score[0] < 0) return 0;
    size_t best = 0;
    for (size_t i = 1; i < score.size(); i++) if (score[i] >= 0 && score[i] < score[best]) best = i;
    return score[best] <= 0.97 * score[0] ? best : 0;
}

} // namespace kinherd
