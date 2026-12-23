# VFS Driver Benchmark Report

## Overview

This benchmark compares the LocalStorage, BadgerDB, and Bolt (bbolt) VFS drivers
for create, read, and seek workloads. The goal is to choose a backend based on measured
latency, throughput, and allocation cost rather than a single throughput value.

## Latest Environment

- **OS**: macOS (Darwin ARM64)
- **CPU**: Apple M4 Pro
- **Go Version**: 1.27.5
- **Power Mode**: Low Power Mode off
- **Commit**: `45ca6f1` with the benchmark changes in this branch
- **Test Date**: 2026-12-23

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

This runs every driver benchmark 10 times for at least 2 seconds, validates all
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
| Create | 1KB | 38.55ms ± 4% | 19.92µs ± 16% | 7.379ms ± 19% | BadgerDB (370.39x) |
| Create | 4KB | 38.89ms ± 2% | 22.30µs ± 1% | 7.192ms ± 2% | BadgerDB (322.55x) |
| Create | 1MB | 39.02ms ± 2% | 704.3µs ± 13% | 11.53ms ± 22% | BadgerDB (16.37x) |
| Read | 1KB | 59.70µs ± 1% | 1.590µs ± 10% | 1.388µs ± 0% | Bolt (1.15x) |
| Read | 4KB | 59.51µs ± 0% | 2.269µs ± 5% | 1.447µs ± 1% | Bolt (1.57x) |
| Read | 1MB | 124.8µs ± 0% | 116.2µs ± 0% | 51.74µs ± 1% | Bolt (2.25x) |
| Seek + Read | 1KB | 747.7ns ± 2% | 9.688µs ± 1% | 468.4ns ± 2% | Bolt (1.60x) |

### Throughput

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 29.30 KiB/s ± 0% | 49.02 MiB/s ± 14% | 136.7 KiB/s ± 14% |
| Create | 4KB | 107.4 KiB/s ± 9% | 175.2 MiB/s ± 1% | 556.6 KiB/s ± 2% |
| Create | 1MB | 25.63 MiB/s ± 2% | 1.387 GiB/s ± 12% | 86.76 MiB/s ± 28% |
| Read | 1KB | 16.36 MiB/s ± 1% | 614.5 MiB/s ± 9% | 703.5 MiB/s ± 0% |
| Read | 4KB | 65.64 MiB/s ± 0% | 1.681 GiB/s ± 5% | 2.637 GiB/s ± 1% |
| Read | 1MB | 7.828 GiB/s ± 0% | 8.407 GiB/s ± 0% | 18.87 GiB/s ± 1% |
| Seek + Read | 1KB | 1.275 GiB/s ± 2% | 100.8 MiB/s ± 1% | 2.036 GiB/s ± 2% |

### Allocation Cost

| Workload | Size | LocalStorage | BadgerDB | Bolt |
| :--- | :--- | ---: | ---: | ---: |
| Create | 1KB | 38.32 KiB/op, 201 allocs/op | 20.38 KiB/op, 182 allocs/op | 74.02 KiB/op, 137 allocs/op |
| Create | 4KB | 38.72 KiB/op, 201 allocs/op | 43.00 KiB/op, 202 allocs/op | 110.0 KiB/op, 145 allocs/op |
| Create | 1MB | 39.50 KiB/op, 202 allocs/op | 21.16 MiB/op, 563 allocs/op | 3.548 MiB/op, 243 allocs/op |
| Read | 1KB | 522.0 B/op, 10 allocs/op | 5.092 KiB/op, 36 allocs/op | 1.489 KiB/op, 25 allocs/op |
| Read | 4KB | 522.0 B/op, 10 allocs/op | 14.09 KiB/op, 36 allocs/op | 1.489 KiB/op, 25 allocs/op |
| Read | 1MB | 522.0 B/op, 10 allocs/op | 2.254 MiB/op, 66 allocs/op | 66.15 KiB/op, 1,168 allocs/op |
| Seek + Read | 1KB | 1.000 KiB/op, 1 alloc/op | 202.2 KiB/op, 4 allocs/op | 1.555 KiB/op, 11 allocs/op |

## Current Interpretation

- **BadgerDB** had the lowest create latency at all three sizes. Its 1MB
  create allocated 21.16 MiB per operation, compared with 3.548 MiB for Bolt.
- **Bolt** led all warm reads and seek + read. For 1MB reads it took 51.74µs
  and made 1,168 allocations per operation. Its 1MB create latency varied
  considerably (11.53ms ± 22%).
- **LocalStorage** allocated the fewest bytes per read and seek. Its create
  times clustered around 39ms across sizes. The transaction path syncs file
  data, the index, and the journal (see `pkg/drivers/localstorage/transaction.go`).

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
