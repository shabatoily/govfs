# VFS Driver Benchmark Report

## Overview

This benchmark compares the LocalStorage, BadgerDB, and Bolt (bbolt) VFS drivers
for create, read, and seek workloads. The goal is to choose a backend based on measured
latency, throughput, and allocation cost rather than a single throughput value.

## Latest Environment

- **OS**: macOS (Darwin ARM64)
- **CPU**: Apple M4 Pro
- **Go Version**: 1.27.5
- **Power Mode**: Automatic (`powermode 0`)
- **Commit**: `c66975a`
- **Test Date**: 2026-12-24

Record the OS, CPU, Go version, commit, power mode, and test date whenever the
results are refreshed. Results from different environments are not directly
comparable.

## Workloads

### Create

Creates a unique file on every iteration using 1KB, 4KB, or 1MB of zero-filled
data. The timer starts after driver setup, directory creation, and path
generation. Cleanup runs outside the timer. Earlier runs included setup and
cleanup, so their create results are not directly comparable.

### Read

Repeatedly opens and fully reads the same 1KB, 4KB, or 1MB file. File creation
is excluded from the timer. This is primarily a warm-cache workload.

### Seek

Creates a 50MB file, then repeatedly seeks using the deterministic offset
`(i * 102400) % (size - 1024)` and reads 1KB. File creation and opening are
excluded from the timer. This simulates repeatable non-sequential access; it is
not a statistically random access pattern.

## Reproducible Comparison

Close CPU- and disk-intensive applications, use the same power mode, then run:

```sh
make benchmark
```

This runs the 21 standard driver benchmarks 10 times for at least 2 seconds, validates all
210 result rows, removes Badger log noise, and prints a `benchstat` summary.
The raw, normalized, and summary outputs are saved as:

- `/tmp/govfs-benchmark.raw`
- `/tmp/govfs-benchmark.txt`
- `/tmp/govfs-benchmark.stats`

To compare revisions, preserve each run under a different prefix and compare
the normalized files:

```sh
BENCHMARK_OUTPUT=/tmp/govfs-old make benchmark
# Switch to the candidate revision.
BENCHMARK_OUTPUT=/tmp/govfs-new make benchmark
go run golang.org/x/perf/cmd/benchstat@v0.0.0-20260819171926-ebcb4798430d \
  /tmp/govfs-old.txt /tmp/govfs-new.txt
```

Interpret a change as meaningful only when `benchstat` reports a statistically
significant difference. Also inspect `B/op` and `allocs/op`; lower latency that
causes materially higher allocation pressure may not improve production
performance. Rerun noisy results after checking thermal throttling, background
I/O, and Badger compaction activity.

## Latest Precision-Run Results

The following values are `benchstat` medians and ranges from 10 samples with a
2-second minimum duration per sample. The package runs took about 12 minutes.
The latency column on the right shows the fastest driver and the ratio of
the second-fastest median to the fastest median. These ratios are descriptive.
Use the same benchmark across revisions to test statistical significance.

### Latency

| Workload | Size | LocalStorage | BadgerDB | Bolt | Lower Latency |
| :--- | :--- | ---: | ---: | ---: | :--- |
| Create | 1KB | 33.08ms ± 2% | 15.60µs ± 2% | 8.384ms ± 17% | BadgerDB (537.39x) |
| Create | 4KB | 33.36ms ± 1% | 18.43µs ± 3% | 6.932ms ± 6% | BadgerDB (376.22x) |
| Create | 1MB | 33.86ms ± 1% | 718.9µs ± 10% | 8.969ms ± 2% | BadgerDB (12.48x) |
| Read | 1KB | 59.95µs ± 1% | 1.429µs ± 6% | 1.318µs ± 1% | Bolt (1.08x) |
| Read | 4KB | 59.95µs ± 0% | 1.803µs ± 7% | 1.383µs ± 1% | Bolt (1.30x) |
| Read | 1MB | 123.4µs ± 1% | 119.6µs ± 1% | 36.21µs ± 1% | Bolt (3.30x) |
| Seek + Read | 1KB | 722.9ns ± 0% | 9.933µs ± 1% | 447.9ns ± 1% | Bolt (1.61x) |

### Throughput

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 29.30 KiB/s ± 0% | 62.59 MiB/s ± 2% | 117.2 KiB/s ± 25% |
| Create | 4KB | 117.2 KiB/s ± 0% | 212.0 MiB/s ± 3% | 576.2 KiB/s ± 5% |
| Create | 1MB | 29.54 MiB/s ± 1% | 1.359 GiB/s ± 9% | 111.5 MiB/s ± 2% |
| Read | 1KB | 16.29 MiB/s ± 1% | 683.6 MiB/s ± 6% | 741.1 MiB/s ± 1% |
| Read | 4KB | 65.16 MiB/s ± 0% | 2.116 GiB/s ± 6% | 2.759 GiB/s ± 1% |
| Read | 1MB | 7.916 GiB/s ± 1% | 8.167 GiB/s ± 1% | 26.97 GiB/s ± 1% |
| Seek + Read | 1KB | 1.319 GiB/s ± 0% | 98.31 MiB/s ± 1% | 2.129 GiB/s ± 1% |

### Allocation Cost

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 16.11 KiB/op, 173 allocs/op | 16.77 KiB/op, 136 allocs/op | 68.83 KiB/op, 134 allocs/op |
| Create | 4KB | 16.09 KiB/op, 173 allocs/op | 42.82 KiB/op, 160 allocs/op | 105.9 KiB/op, 137 allocs/op |
| Create | 1MB | 15.93 KiB/op, 173 allocs/op | 20.45 MiB/op, 551 allocs/op | 2.238 MiB/op, 158 allocs/op |
| Read | 1KB | 522.0 B/op, 10 allocs/op | 4.060 KiB/op, 34 allocs/op | 1.481 KiB/op, 24 allocs/op |
| Read | 4KB | 521.5 B/op, 10 allocs/op | 10.06 KiB/op, 34 allocs/op | 1.481 KiB/op, 24 allocs/op |
| Read | 1MB | 521.0 B/op, 10 allocs/op | 2.254 MiB/op, 66 allocs/op | 17.93 KiB/op, 319 allocs/op |
| Seek + Read | 1KB | 1.000 KiB/op, 1 alloc/op | 202.3 KiB/op, 4 allocs/op | 1.555 KiB/op, 11 allocs/op |

## Current Interpretation

- **BadgerDB** had the lowest create latency at every size. Creating a 1MB
  file took 718.9µs and allocated 20.45 MiB per operation.
- **Bolt** led all warm reads and seek + read. Its 1MB read took 36.21µs
  (26.97 GiB/s) and allocated 17.93 KiB across 319 allocations. The 1KB
  create results had the widest latency range (8.384ms ± 17%).
- **LocalStorage** allocated the fewest bytes for every workload. Full reads
  allocated 521–522 bytes per operation. Create latency ranged from 33.08
  to 33.86ms across sizes, including file, index, and journal syncs.

## Limitations

- Each driver uses its own write and sync defaults. Create latency alone
  cannot establish equivalent durability.
- Go rounds throughput to two decimal places in MB/s before aggregation.
  This limits precision for slow creates, especially LocalStorage at 1KB.
- Read and seek benchmarks repeatedly access one file, so OS and database cache
  effects dominate after warm-up.
- The data is zero-filled and does not represent compression, encryption, or
  application-level processing costs.
- The benchmark measures driver API behavior, not raw storage-device speed.
- Create results may be affected by BadgerDB background flushing and compaction.
- Durability under crashes, concurrent access, tail latency, and cold-cache
  behavior are not covered.

Add a new workload only when one of these limitations maps to a real production
requirement.
