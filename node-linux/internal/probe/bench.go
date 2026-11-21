// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"context"
	"math"
	"runtime"
	"sync"
	"time"
)

// RuntimeBencher measures one inference backend within a time budget (implemented by the runtime package).
type RuntimeBencher func(ctx context.Context, budget time.Duration, threads int) []RuntimeBench

// BenchOptions configures the micro-benchmarks.
type BenchOptions struct {
	Budget   time.Duration // whole suite, default 30 s
	Threads  int           // multi-threaded runs; default = physical cores
	Runtimes RuntimeBencher
}

const matN = 192 // matrices for the Go kernels: 192×192 (fits L2 on most CPUs, so it measures compute)

// RunBench runs the suite: ~40 % Go kernels and memory bandwidth, ~60 % runtime backends (all of it for the Go
// part when there is no runtime).
func RunBench(ctx context.Context, o BenchOptions) *Bench {
	if o.Budget <= 0 {
		o.Budget = 30 * time.Second
	}
	if o.Threads <= 0 {
		o.Threads = max(1, runtime.NumCPU())
	}
	start := time.Now()
	b := &Bench{BudgetSec: o.Budget.Seconds(), Threads: o.Threads}
	goShare := o.Budget * 4 / 10
	if o.Runtimes == nil {
		goShare = o.Budget
	}
	slot := goShare / 6
	fpA, fpB, fpC := randF32(matN*matN, 1), randF32(matN*matN, 2), make([]float32, matN*matN)
	i8A, i8B, i8C := randI8(matN*matN, 3), randI8(matN*matN, 4), make([]int32, matN*matN)
	flops := 2 * float64(matN) * matN * matN

	b.GoFP32MatmulGflops1T = rate(ctx, slot, 1, flops, func(lo, hi int) { matmulF32(fpA, fpB, fpC, matN, lo, hi) }) / 1e9
	b.GoFP32MatmulGflops = rate(ctx, slot, o.Threads, flops, func(lo, hi int) { matmulF32(fpA, fpB, fpC, matN, lo, hi) }) / 1e9
	b.GoInt8MatmulGops1T = rate(ctx, slot, 1, flops, func(lo, hi int) { matmulI8(i8A, i8B, i8C, matN, lo, hi) }) / 1e9
	b.GoInt8MatmulGops = rate(ctx, slot, o.Threads, flops, func(lo, hi int) { matmulI8(i8A, i8B, i8C, matN, lo, hi) }) / 1e9
	b.MemCopyGBps = memCopy(ctx, slot, 1)
	b.MemCopyGBpsMT = memCopy(ctx, slot, o.Threads)
	for _, p := range []*float64{&b.GoFP32MatmulGflops1T, &b.GoFP32MatmulGflops, &b.GoInt8MatmulGops1T, &b.GoInt8MatmulGops, &b.MemCopyGBps, &b.MemCopyGBpsMT} {
		*p = round2(*p)
	}
	if o.Runtimes != nil {
		left := o.Budget - time.Since(start)
		if left < time.Second {
			left = time.Second
		}
		b.Runtimes = o.Runtimes(ctx, left, o.Threads)
	} else {
		b.Skipped = append(b.Skipped, "runtimes: no inference runtime (LiteRT/TFLite C library) found")
	}
	if ctx.Err() != nil {
		b.Skipped = append(b.Skipped, "interrupted")
	}
	b.ElapsedSec = round2(time.Since(start).Seconds())
	return b
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// rate runs kernel(lo, hi) over the rows of one matN×matN product, split across threads, repeatedly for d, and
// returns operations per second.
func rate(ctx context.Context, d time.Duration, threads int, opsPerRun float64, kernel func(lo, hi int)) float64 {
	if d <= 0 {
		return 0
	}
	runs := 0
	start := time.Now()
	for time.Since(start) < d && ctx.Err() == nil {
		if threads == 1 {
			kernel(0, matN)
		} else {
			var wg sync.WaitGroup
			for t := 0; t < threads; t++ {
				lo, hi := matN*t/threads, matN*(t+1)/threads
				wg.Add(1)
				go func() { defer wg.Done(); kernel(lo, hi) }()
			}
			wg.Wait()
		}
		runs++
	}
	el := time.Since(start).Seconds()
	if el <= 0 {
		return 0
	}
	return float64(runs) * opsPerRun / el
}

// matmulF32 computes rows [lo, hi) of c = a·b (n×n, row-major), i-k-j order so the inner loop is contiguous.
func matmulF32(a, b, c []float32, n, lo, hi int) {
	for i := lo; i < hi; i++ {
		ci := c[i*n : (i+1)*n]
		for j := range ci {
			ci[j] = 0
		}
		for k := 0; k < n; k++ {
			aik := a[i*n+k]
			bk := b[k*n : (k+1)*n]
			for j := range ci {
				ci[j] += aik * bk[j]
			}
		}
	}
}

// matmulI8 is the int8 × int8 → int32 version.
func matmulI8(a, b []int8, c []int32, n, lo, hi int) {
	for i := lo; i < hi; i++ {
		ci := c[i*n : (i+1)*n]
		for j := range ci {
			ci[j] = 0
		}
		for k := 0; k < n; k++ {
			aik := int32(a[i*n+k])
			bk := b[k*n : (k+1)*n]
			for j := range ci {
				ci[j] += aik * int32(bk[j])
			}
		}
	}
}

// memCopy measures copy() of 64 MiB (split across threads) and returns GB/s counting bytes read plus written
// (STREAM "copy" convention).
func memCopy(ctx context.Context, d time.Duration, threads int) float64 {
	const size = 64 << 20
	src, dst := make([]byte, size), make([]byte, size)
	for i := range src {
		src[i] = byte(i)
	}
	copy(dst, src) // fault the pages in
	runs := 0
	start := time.Now()
	for time.Since(start) < d && ctx.Err() == nil {
		var wg sync.WaitGroup
		for t := 0; t < threads; t++ {
			lo, hi := size*t/threads, size*(t+1)/threads
			wg.Add(1)
			go func() { defer wg.Done(); copy(dst[lo:hi], src[lo:hi]) }()
		}
		wg.Wait()
		runs++
	}
	el := time.Since(start).Seconds()
	if el <= 0 {
		return 0
	}
	return float64(runs) * 2 * size / el / 1e9
}

// xorshift fill, deterministic
func randF32(n int, seed uint32) []float32 {
	out := make([]float32, n)
	x := seed*2654435761 + 1
	for i := range out {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		out[i] = float32(x%2000)/1000 - 1
	}
	return out
}

func randI8(n int, seed uint32) []int8 {
	out := make([]int8, n)
	x := seed*2654435761 + 1
	for i := range out {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		out[i] = int8(x)
	}
	return out
}
