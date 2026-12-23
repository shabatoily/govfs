# VFS 드라이버 메모리 및 속도 개선 작업 계획

- 작성일: 2026-12-23 (Asia/Seoul)
- 구현 기준: `main`의 `45ca6f1`
- 측정 기준: [세 드라이버 벤치마크 결과](https://github.com/meteormin/govfs/blob/d913b3c933c22e76c80d70b6aeb1eeebb9e875be/BENCHMARK.md) (`d913b3c`)
- 상태: Bolt 1차 결과는 2절, 드라이버 2차 결과는 5절, 후속 측정 결과와 제약은 6절에 기록했다.

먼저 Bolt의 생성·읽기 할당을 줄인다. 이후 LocalStorage의 동기화 비용과 파일 수에 따른
성능 저하를 확인하고, BadgerDB는 동시 사용자 수에 맞는 캐시 용량을 찾는다.

## 1. 측정 기준과 해석

Apple M4 Pro, macOS ARM64, Go 1.27.5에서 항목당 최소 2초씩 10회 측정한 중앙값이다.
읽기는 캐시가 따뜻한 상태이며 탐색은 50MB 파일에서 위치를 바꾸며 1KB씩 읽었다.

| 드라이버 | 작업 | 지연 시간 | 작업당 할당량 | 할당 횟수 |
| :--- | :--- | ---: | ---: | ---: |
| Bolt | 1MB 생성 | 11.53ms | 3.548 MiB | 243 |
| Bolt | 1MB 읽기 | 51.74µs | 66.15 KiB | 1,168 |
| LocalStorage | 1KB 생성 | 38.55ms | 38.32 KiB | 201 |
| LocalStorage | 1MB 생성 | 39.02ms | 39.50 KiB | 202 |
| BadgerDB | 1MB 생성 | 704.3µs | 21.16 MiB | 563 |
| BadgerDB | 탐색 후 1KB 읽기 | 9.688µs | 202.2 KiB | 4 |

`B/op`는 작업당 누적 할당량이다. 동시에 사용하는 메모리는 프로세스의 최대 RSS와
Go 힙 사용량을 별도로 측정한다. 아래 `pprof` 비율은 항목별 1초 실행에서 수집한
`alloc_space` 표본이며 테스트 준비와 백그라운드 작업도 포함한다. 예상 절감률로 해석하지 않는다.

## 2. 1차 작업

- [x] **1. Bolt 청크 생성 시 버퍼 확장 줄이기**

- 근거: [writeBlob](../../pkg/drivers/bbolt/blob.go#L23)의 기존 256KiB 청크별 `io.ReadAll`이 1MB 생성 프로파일의 약 66%를 차지했다.
- 작업: 남은 크기를 알 수 있는 입력부터 청크 크기 이내로 미리 할당한다. 크기를 모르는 작은 입력에는 일괄적으로 256KiB를 할당하지 않는다.
- 완료 조건: 1MB 생성의 B/op가 줄고 1KB·4KB 생성 비용이 악화되지 않는다. 빈 파일, 청크 경계 전후, 중간 읽기 오류와 롤백을 검증한다. `Put`에 전달한 데이터는 트랜잭션 종료까지 덮어쓰지 않는다.

- [x] **2. Bolt 순차 읽기의 트랜잭션 횟수 줄이기**

- 근거: [ReadAt](../../pkg/drivers/bbolt/blob.go#L137)은 호출마다 읽기 트랜잭션을 열고 버킷을 조회한다. 트랜잭션 초기화와 버킷·커서 탐색이 1MB 읽기 할당량의 약 95%를 차지했다.
- 작업: [HTTP 다운로드와 Range 응답](../../internal/server/handlers/vfs.go#L159)에서 실제 읽기 크기를 확인하고 순차 전송 버퍼 크기를 비교한다. 파일이 열린 내내 트랜잭션을 유지하지 않는다.
- 완료 조건: 1MB 읽기 할당 횟수가 줄고 작은 범위 읽기 속도가 유지된다. 느린 다운로드 중 동시 쓰기와 DB 확장이 진행되는지 확인한다.

### Bolt 1차 결과 (2026-12-23)

`4c93e6e`와 `5a5a336`의 [Bolt 구현](../../pkg/drivers/bbolt/blob.go)을 동일한 환경에서 비교했다.
각 버전에서 아래 명령으로 7개 항목을 10회씩 측정하고 `benchstat`으로 중앙값을 비교했다.

```sh
go test ./pkg/drivers/bbolt -run '^$' -bench . -benchmem -benchtime=2s -count=10
```

| 작업 | 지연 시간 (전 → 후) | 할당량 (전 → 후) | 할당 횟수 (전 → 후) |
| :--- | ---: | ---: | ---: |
| 생성 1KB | 7.170 → 6.993 ms | 73.69 → 74.57 KiB | 137 → 134 |
| 생성 4KB | 6.880 → 6.807 ms | 111.1 → 105.5 KiB | 145 → 137 |
| 생성 1MB | 8.960 → 8.910 ms | 3.553 → 2.243 MiB | 245.5 → 158.5 |
| 읽기 1KB | 1.349 → 1.306 µs | 1.490 → 1.481 KiB | 25 → 24 |
| 읽기 4KB | 1.442 → 1.378 µs | 1.490 → 1.481 KiB | 25 → 24 |
| 읽기 1MB | 50.56 → 35.80 µs | 66.15 → 17.92 KiB | 1,168 → 319 |
| 탐색 후 1KB 읽기 | 449.8 → 447.6 ns | 1.555 → 1.555 KiB | 11 → 11 |

- 쓰기 버퍼를 재사용하고 트랜잭션에 전달하는 데이터만 복제했다. 1MB 생성 할당량은 36.88% 감소했다.
- 32·64·128KiB 예비 비교에서 1MB 읽기가 가장 빨랐던 32KiB를 채택했다. 32KiB 이하 파일은 직접 읽는다.
  1MB 읽기 지연 시간은 29.19%, 할당량은 72.91% 감소했고 처리량은 19.31에서 27.28GiB/s로 증가했다.
- 생성·탐색 지연 시간과 1KB 생성 할당량 차이는 유의하지 않았다(p > 0.05). 최대 RSS는 측정하지 않았다.
- [회귀 테스트](../../pkg/drivers/bbolt/bbolt_test.go)에서 청크 경계, 오류 시 롤백, 버퍼 사용 중 탐색과 DB 확장을 확인했다.
  임시 Fiber 통합 테스트에서 전체 다운로드와 청크 경계를 넘는 Range 응답은 주로 8KiB씩 읽었고,
  1KiB Range는 한 번만 읽었다. 세 응답 모두 원본 범위와 일치했다.

### 후속 작업

- [x] **3. LocalStorage 중복 동기화 줄이기**

- 근거: [transaction](../../pkg/drivers/localstorage/transaction.go#L205)에서 기존에 이미 동기화한 파일을 [syncStaging](../../pkg/drivers/localstorage/transaction.go#L276)이 다시 열던 경로를 줄였다. 개별 호출 시간은 분리 측정하지 않았다.
- 작업: 일반 생성에서 파일별 `Sync` 호출 수와 시간을 측정하고 같은 내용의 중복 호출만 제거한다. 복사·복원으로 생성된 하위 파일과 디렉터리의 동기화 순서는 보존한다.
- 완료 조건: 생성 시간이 감소하고 [복구 테스트](../../pkg/drivers/localstorage/safety_test.go)가 통과한다. 커밋 전후에 중단해 재시작한 뒤 인덱스와 실제 파일이 일치하는지 확인한다.

- [x] **4. BadgerDB 사용자별 캐시 용량 비교**

- 근거: [기본 설정](../../pkg/drivers/badger/badger.go#L34)은 인덱스 100MiB, 블록 256MiB이다. [사용자별 드라이브](../../internal/server/services/drives.go#L130)마다 적용되는 설정 용량이며 실제 점유량은 부하에 따라 달라진다.
- 작업: 기본값과 16MiB·32MiB 조합을 드라이브 1개와 10개에서 비교한다. 동일한 데이터와 접근 패턴으로 캐시를 채운다.
- 완료 조건: RSS, 힙, 캐시 적중률, 처리량, 95번째 백분위 지연 시간(p95)을 함께 기록한다. 읽기 손실이 크면 기본값을 유지한다.

## 3. 규모별 측정 후 진행할 작업

| 작업 | 문제와 개선 방향 | 검증 기준 |
| :--- | :--- | :--- |
| [x] 5. LocalStorage 인덱스 | [변경 항목만 롤백하고 전체 JSON을 기록](../../pkg/drivers/localstorage/transaction.go#L205)한다. 6절에서 배열을 항목별로 직렬화한다. | 기존 파일 0개·1만 개에서 생성 B/op와 시간을 비교하고 실패 시 두 맵과 디스크 복구를 확인한다. |
| [x] 6. Bolt 대용량 복사 측정과 실패 복구 | [copyEntry](../../pkg/drivers/bbolt/transfer.go#L128)에서 같은 트랜잭션의 원본 값을 직접 전달한다. 매핑 크기별 효과를 측정하고 단일 트랜잭션을 유지했다. | 100MB 파일과 디렉터리 복사 시 최대 RSS를 비교한다. DB 확장 실패 후 원본과 기존 대상을 재확인한다. |
| [x] 7. BadgerDB 범위 읽기 | [readLocked](../../pkg/drivers/badger/badger.go#L1235)는 캐시 미스 시 256KiB 청크를 복사한다. 탐색 할당의 약 92%는 Badger 내부에서 발생했다. 전체 청크 요청에서 직접 복사 효과부터 측정한다. | 순차 읽기와 작은 범위 탐색을 구분한다. 청크 크기 변경 실험은 별도 DB에서 수행하고 기존 파일 호환성을 보장한다. |
| [x] 8. BadgerDB 쓰기 | [writeChunks](../../pkg/drivers/badger/badger.go#L463) 자체 할당은 1MB 생성 프로파일의 약 6.6%였다. 라이브러리 내부 할당을 먼저 추적한다. | 암호화 조건을 유지하고 배치 처리 전 버퍼 재사용으로 데이터가 변하지 않는지 확인한다. |
| [x] 9. 디렉터리 조회 | [LocalStorage](../../pkg/drivers/localstorage/localstorage.go#L153)는 전체 맵을, [Bolt](../../pkg/drivers/bbolt/bbolt.go#L326)와 [BadgerDB](../../pkg/drivers/badger/badger.go#L190)는 하위 경로를 건너뛴다. | 전체 1만 개 중 직계 자식 10개인 경우와 직계 자식 1만 개인 경우를 비교한다. 인덱스 추가 시 상주 메모리와 변경 비용도 기록한다. |

## 4. 검증 및 결과 기록

세 드라이버를 포함한 `d913b3c`의 벤치마크를 변경 전후에 동일하게 사용한다.
`45ca6f1`의 기존 테스트는 Bolt가 빠져 있고 생성 시간에 준비·정리 비용이 포함된다.

```sh
# 변경 전
BENCHMARK_OUTPUT=/tmp/govfs-before make benchmark

# 변경 후
go test ./pkg/drivers/...
make lint
BENCHMARK_OUTPUT=/tmp/govfs-after make benchmark
go run golang.org/x/perf/cmd/benchstat@v0.0.0-20260819171926-ebcb4798430d \
  /tmp/govfs-before.txt /tmp/govfs-after.txt
```

- [ ] 항목별로 같은 장비·전원 설정·Go 버전에서 한 가지 변경만 비교한다.
- [x] 추가 부하를 측정한다. 100MB 생성·읽기·복사, 병렬 읽기·쓰기, 다중 드라이브, 대량 목록 조회, 백업·복원을 포함한다.
- [ ] 각 작업에 기준·변경 커밋, 입력 규모, 전후 수치, 회귀 테스트 결과와 채택 여부를 기록한다.
- [ ] 같은 벤치마크에서 유의한 개선을 확인하고 내구성·호환성 검증을 통과한 항목만 완료로 표시한다.

## 5. 드라이버 2차 결과 (2026-12-23)

기준 커밋은 `4c93e6e`이며 Bolt 1차 변경은 포함하지 않았다. Apple M4 Pro, macOS ARM64,
Go 1.27.5에서 같은 테스트 코드를 전후 각각 10회 실행했다. 표는 benchstat 중앙값이다.

| 작업 | 지연 시간 (전 → 후) | 할당량 (전 → 후) |
| :--- | ---: | ---: |
| LocalStorage 빈 인덱스에서 생성 시작 | 36.67 → 30.79 ms | 16.46 → 13.80 KiB |
| LocalStorage 인덱스 1만 개에서 생성 시작 | 40.52 → 35.62 ms | 12.010 → 6.705 MiB |
| BadgerDB 1MiB 단일 버퍼 읽기 | 108.98 → 86.08 µs | 2.253 → 2.003 MiB |
| Bolt 100MiB 파일 복사 | 68.83 → 65.86 ms | 403.4 → 303.4 MiB |

- LocalStorage는 메타데이터만 미리 채우고 빈 파일 10개를 차례로 생성했다. 인덱스·저널·새 파일의
  중복 동기화 3회를 생략하고 변경된 항목만 롤백한다. 두 변경의 합산 효과이며 전체 JSON 기록은 남는다.
  이동 도중 실패한 경우 두 맵과 파일 원본을 확인했고 프로세스 중단 후 복구 테스트도 통과했다.
- BadgerDB는 요청이 청크 끝까지 닿을 때 호출자 버퍼로 바로 복사한다. 256KiB 청크 크기,
  키, 암호화 및 쓰기 형식은 그대로다. 기준 코드로 생성한 암호화 파일(680,000바이트)을
  재개방해 오프셋 0, 262143, 262144, 524288, 679999부터 끝까지 원본과 대조했다.
  기존 읽기·탐색은 300ms씩 교차 측정했다. 4KB 읽기는 9.59% 빨라졌고 1KB·1MB 읽기와
  탐색은 유의한 차이가 없었다. 단일 버퍼 결과를 모든 순차 읽기에 적용할 수 없다.
- Bolt는 원본과 대상이 같은 트랜잭션의 별도 버킷인 경우 중간 복제를 제거했다. 디렉터리 복사 후
  원본을 삭제하고 재개방해 내용을 확인했다. 원본 생성과 삭제를 포함한 프로세스 최대 RSS 중앙값은
  445.94 → 445.88MiB로 거의 같았다. 대용량 복사의 최대 메모리 제한은 후속 과제로 남는다.

### BadgerDB 캐시 비교

같은 암호화 파일을 드라이브별로 준비하고 순환하며 총 5,000회 읽었다. 각 설정을 한 번 실행한
탐색적 측정이다. 힙은 GC 직후 HeapInuse, RSS는 프로세스 최댓값, 적중률은 첫 드라이브 기준이다.

| 드라이브 | 인덱스/블록 캐시(MiB) | RSS/힙(MiB) | p95(µs) | 초당 읽기 | 블록/인덱스 적중률 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 100/256 | 119/87 | 138 | 12,253 | 100%/100% |
| 1 | 16/32 | 117/86 | 133 | 12,831 | 100%/100% |
| 10 | 100/256 | 938/867 | 195 | 10,573 | 99.9%/100% |
| 10 | 16/32 | 989/850 | 192 | 10,815 | 99.9%/100% |

작업 데이터가 두 캐시보다 작고 최대 RSS 감소가 일관되지 않아 기본값을 유지했다.

### 추가 벤치마크 재현

아래 항목은 기존 `make benchmark`의 드라이버 비교 21개와 별도로 실행한다.
BadgerDB 결과는 로그를 제거하고 비교한다. Bolt는 각 샘플을 별도 프로세스에서 측정한다.

```sh
go test ./pkg/drivers/localstorage -run '^$' -bench '^BenchmarkLocalIndexCreate$' -benchmem -benchtime=10x -count=10
go test ./pkg/drivers/badger -run '^$' -bench '^BenchmarkBadgerFullChunk$' -benchmem -benchtime=1s -count=10
go test -c -o /tmp/govfs-bolt.test ./pkg/drivers/bbolt
for i in {1..10}; do
  /usr/bin/time -l /tmp/govfs-bolt.test -test.run '^$' -test.bench '^BenchmarkBoltCopy100MB$' -test.benchmem -test.benchtime=1x
done
```

## 6. 후속 작업 결과 (2026-12-23)

기준은 `c2203fb`, 비교 대상은 `refactor/driver-followups`이다. Apple M4 Pro, macOS ARM64,
Go 1.27.5에서 동일한 벤치마크를 8회씩 실행하고 benchstat 중앙값을 비교했다.

### 디렉터리 조회

메타데이터 1만 개 중 루트의 직계 자식 수를 바꿨다. 10개 조건에서는 나머지 9,990개가
한 디렉터리 아래에 있다. 하위 항목이 여러 디렉터리에 분산되면 효과가 달라질 수 있다.

| 드라이버 | 직계 자식 10개 (전 → 후) | 직계 자식 1만 개 (전 → 후) |
| :--- | ---: | ---: |
| BadgerDB | 532.41 → 5.62 µs | 3.14 → 3.19 ms (유의차 없음) |
| Bolt | 124.00 → 7.78 µs | 8.29 → 7.61 ms |
| LocalStorage | 311.4 → 101.9 µs | 616.1 → 543.1 µs |

BadgerDB와 Bolt는 하위 경로가 시작되면 해당 접두사 뒤로 이동한다. 이름이 비슷한 형제
경로가 누락되지 않는지 [공통 테스트](../../pkg/drivers/transfer_test.go)로 확인했다.
BadgerDB의 직계 자식 10개 조회 할당량은 7.35에서 7.76KiB로 증가했다.
LocalStorage는 전체 맵을 순회하되 부모 경로 문자열을 만들지 않는다. 별도 상주 인덱스는 추가하지 않았다.

### 저장 비용과 호환성

| 작업 | 지연 시간 (전 → 후) | 작업당 할당량 (전 → 후) |
| :--- | ---: | ---: |
| BadgerDB 1KB 생성 | 17.93 → 13.69 µs | 15.57 → 12.30 KiB |
| BadgerDB 4KB 생성 | 21.67 → 17.07 µs | 41.40 → 38.25 KiB |
| BadgerDB 1MB 생성 | 582.0 → 573.7 µs | 9.877 → 9.748 MiB |
| LocalStorage 빈 인덱스에서 생성 시작 | 30.74 → 31.58 ms | 13.42 → 12.24 KiB |
| LocalStorage 인덱스 1만 개에서 생성 시작 | 35.59 → 35.72 ms | 5,637.42 → 74.55 KiB |

- BadgerDB는 256KiB 미만 파일의 생성·덮어쓰기에서 청크와 메타데이터를 한 트랜잭션으로 저장한다.
  큰 파일은 기존 배치를 유지한다. 1MB 생성의 시간·할당량 차이는 유의하지 않았다.
  1MB 생성 프로파일에서 Ristretto의 메모리 할당 함수가 누적 할당의 75%를 차지했다.
  별도 DB에서 값 분리 기준을 256KiB로 낮추면 1MB 생성 할당량은 69% 줄었지만
  읽기와 탐색이 각각 63%, 71% 느려져 채택하지 않았다.
- LocalStorage는 [인덱스 기록](../../pkg/drivers/localstorage/localstorage.go#L93)에 최대 64KiB의
  출력 버퍼를 사용한다. 두 조건 모두 지연 시간 차이는 유의하지 않았다. 파일을 변경할 때마다
  전체 JSON 배열을 기록하므로 디스크 기록량은 여전히 항목 수에 비례한다.
- 기준 코드로 만든 암호화된 BadgerDB와 LocalStorage를 새 코드에서 열고, 새 코드로 생성·덮어쓴
  파일을 기준 코드에서 다시 확인했다. 0, 1,024, 262,143, 262,144, 262,145, 700,000바이트
  파일의 전체 내용이 일치했다. [입력 중단 테스트](../../pkg/drivers/badger/safety_test.go)도 통과했다.

### Bolt 대용량 복사

프로세스 최대 RSS에는 원본 준비 비용도 포함했다. 새 DB는 설정별 6회, 원본 기록 후
재개방한 DB는 5회 실행했다. 아래 값은 기본 매핑과 256MiB 매핑의 중앙값이다.

| 100MiB 복사 대상 | 새 DB (기본 → 256MiB) | 재개방 (기본 → 256MiB) |
| :--- | ---: | ---: |
| 파일 1개 | 438.3 → 338.7 MiB | 437.7 → 417.6 MiB |
| 파일 10개가 든 디렉터리 | 216.5 → 214.8 MiB | 216.8 → 214.8 MiB |

큰 단일 파일 복사가 잦은 환경은 `vfs.driver.bbolt.initialMmapSize = 268435456`을 비교할 수 있다.
이 값은 메모리 상한이 아니다. Windows에서는 파일이 즉시 확장될 수 있고 디렉터리 복사의 효과는
작아 기본값 0을 유지했다. 임시 Blob을 만드는 분할 커밋은 도입하지 않았다.
[DB 확장 실패 테스트](../../pkg/drivers/bbolt/bbolt_test.go)에서 복사 실패 후 재개방해
원본과 기존 대상의 ID와 내용을 확인했다.

### 추가 검증 및 재현

세 드라이버에서 반복 패턴 100MiB 파일의 생성·읽기·복사·백업·복원을 한 차례씩 실행했다.
복사본과 복원 파일의 SHA-256이 원본과 일치했다. 동시에 실행한 작업자 4개가 각각
4KiB 파일 생성과 원본 부분 읽기를 4회 반복해 내용을 확인했다. 이 부하 검사는 성능 비교에 사용하지 않았다.

```sh
go test ./pkg/drivers/... -run '^$' -bench '^Benchmark(Badger|Bolt|Local)List$' -benchmem -benchtime=250ms -count=8
go test ./pkg/drivers/badger -run '^$' -bench '^Benchmark_BadgerVFS_Create$' -benchmem -benchtime=400ms -count=8
go test ./pkg/drivers/localstorage -run '^$' -bench '^BenchmarkLocalIndexCreate$' -benchmem -benchtime=10x -count=8
go test -c -o /tmp/govfs-bolt.test ./pkg/drivers/bbolt
for files in 1 10; do
  for mapping in 0 256; do
    /usr/bin/time -l /tmp/govfs-bolt.test -test.run '^$' -test.bench "^BenchmarkBoltCopyMapping$/^files${files}$/^map${mapping}$" -test.benchtime=1x -test.benchmem
  done
done
```

Bolt 명령은 새 DB를 사용한다. 재개방과 버전 간 호환성 검증에는 임시 프로그램을 사용했다.
