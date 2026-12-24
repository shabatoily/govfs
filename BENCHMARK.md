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
- **Commit**: `aa26fb0`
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
| Create | 1KB | 33.26ms ± 2% | 15.56µs ± 1% | 6.843ms ± 2% | BadgerDB (439.66x) |
| Create | 4KB | 33.68ms ± 1% | 18.35µs ± 1% | 6.938ms ± 6% | BadgerDB (378.11x) |
| Create | 1MB | 34.41ms ± 2% | 659.3µs ± 5% | 11.14ms ± 21% | BadgerDB (16.90x) |
| Read | 1KB | 59.91µs ± 1% | 1.313µs ± 14% | 1.368µs ± 0% | BadgerDB (1.04x) |
| Read | 4KB | 59.91µs ± 0% | 1.699µs ± 9% | 1.429µs ± 0% | Bolt (1.19x) |
| Read | 1MB | 123.9µs ± 0% | 116.0µs ± 0% | 36.77µs ± 1% | Bolt (3.15x) |
| Seek + Read | 1KB | 734.3ns ± 0% | 9.645µs ± 1% | 456.1ns ± 1% | Bolt (1.61x) |

### Throughput

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 29.30 KiB/s ± 0% | 62.74 MiB/s ± 1% | 146.5 KiB/s ± 0% |
| Create | 4KB | 117.2 KiB/s ± 0% | 212.9 MiB/s ± 1% | 576.2 KiB/s ± 5% |
| Create | 1MB | 29.06 MiB/s ± 2% | 1.481 GiB/s ± 5% | 89.75 MiB/s ± 26% |
| Read | 1KB | 16.30 MiB/s ± 1% | 743.8 MiB/s ± 12% | 714.1 MiB/s ± 0% |
| Read | 4KB | 65.20 MiB/s ± 0% | 2.245 GiB/s ± 8% | 2.670 GiB/s ± 0% |
| Read | 1MB | 7.885 GiB/s ± 0% | 8.420 GiB/s ± 0% | 26.56 GiB/s ± 1% |
| Seek + Read | 1KB | 1.299 GiB/s ± 0% | 101.3 MiB/s ± 1% | 2.091 GiB/s ± 1% |

### Allocation Cost

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 16.09 KiB/op, 173 allocs/op | 16.70 KiB/op, 136 allocs/op | 74.31 KiB/op, 147.5 allocs/op |
| Create | 4KB | 16.38 KiB/op, 173 allocs/op | 43.12 KiB/op, 161 allocs/op | 102.9 KiB/op, 150 allocs/op |
| Create | 1MB | 16.00 KiB/op, 173 allocs/op | 20.26 MiB/op, 546.5 allocs/op | 2.141 MiB/op, 168.5 allocs/op |
| Read | 1KB | 522.0 B/op, 10 allocs/op | 4.060 KiB/op, 34 allocs/op | 1.481 KiB/op, 24 allocs/op |
| Read | 4KB | 522.0 B/op, 10 allocs/op | 10.06 KiB/op, 34 allocs/op | 1.481 KiB/op, 24 allocs/op |
| Read | 1MB | 521.0 B/op, 10 allocs/op | 2.254 MiB/op, 66 allocs/op | 17.92 KiB/op, 319 allocs/op |
| Seek + Read | 1KB | 1.000 KiB/op, 1 alloc/op | 202.2 KiB/op, 4 allocs/op | 1.555 KiB/op, 11 allocs/op |

## Current Interpretation

- **BadgerDB** had the lowest median create latency at every size. Creating
  a 1MB file took 659.3µs and allocated 20.26 MiB per operation. Its 1KB read
  median (1.313µs ± 14%) was close to Bolt's (1.368µs ± 0%).
- **Bolt** led the 4KB and 1MB warm reads and seek + read. Its 1MB read took
  36.77µs (26.56 GiB/s) and allocated 17.92 KiB across 319 allocations.
  Its 1MB create had the widest latency range (11.14ms ± 21%). A separate
  10-sample rerun measured 9.448ms ± 4%. The tables use the full run.
- **LocalStorage** allocated the fewest bytes for every workload. Full reads
  allocated 521–522 bytes per operation. Create latency ranged from 33.26
  to 34.41ms across sizes, including file, index, and journal syncs.

## Limitations

- The largest create is 1MB, below Bolt's 20MiB batch size. See section 9 of
  the [driver optimization report](docs/maintenance/DRIVER_OPTIMIZATION.md)
  for large writes and copies.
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
