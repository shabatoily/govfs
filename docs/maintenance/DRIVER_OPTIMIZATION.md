# VFS 드라이버 메모리 및 속도 개선 작업 계획

- 작성일: 2026-12-23 (Asia/Seoul)
- 구현 기준: `main`의 `45ca6f1`
- 측정 기준: [세 드라이버 벤치마크 결과](https://github.com/meteormin/govfs/blob/d913b3c933c22e76c80d70b6aeb1eeebb9e875be/BENCHMARK.md) (`d913b3c`)
- 상태: 코드 검토 및 일부 할당 프로파일링 완료. 최적화 구현과 전후 비교는 미착수.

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

- [ ] **1. Bolt 청크 생성 시 버퍼 확장 줄이기**

- 근거: [writeBlob](../../pkg/drivers/bbolt/blob.go#L18)의 256KiB 청크별 `io.ReadAll`이 1MB 생성 프로파일의 약 66%를 차지했다.
- 작업: 남은 크기를 알 수 있는 입력부터 청크 크기 이내로 미리 할당한다. 크기를 모르는 작은 입력에는 일괄적으로 256KiB를 할당하지 않는다.
- 완료 조건: 1MB 생성의 B/op가 줄고 1KB·4KB 생성 비용이 악화되지 않는다. 빈 파일, 청크 경계 전후, 중간 읽기 오류와 롤백을 검증한다. `Put`에 전달한 데이터는 트랜잭션 종료까지 덮어쓰지 않는다.

- [ ] **2. Bolt 순차 읽기의 트랜잭션 횟수 줄이기**

- 근거: [ReadAt](../../pkg/drivers/bbolt/blob.go#L69)은 호출마다 읽기 트랜잭션을 열고 버킷을 조회한다. 트랜잭션 초기화와 버킷·커서 탐색이 1MB 읽기 할당량의 약 95%를 차지했다.
- 작업: [HTTP 다운로드와 Range 응답](../../internal/server/handlers/vfs.go#L159)에서 실제 읽기 크기를 확인하고 순차 전송 버퍼 크기를 비교한다. 파일이 열린 내내 트랜잭션을 유지하지 않는다.
- 완료 조건: 1MB 읽기 할당 횟수가 줄고 작은 범위 읽기 속도가 유지된다. 느린 다운로드 중 동시 쓰기와 DB 확장이 진행되는지 확인한다.

- [ ] **3. LocalStorage 중복 동기화 줄이기**

- 근거: [transaction](../../pkg/drivers/localstorage/transaction.go#L182)에서 이미 동기화한 파일을 [syncStaging](../../pkg/drivers/localstorage/transaction.go#L253)이 다시 연다. 동기화별 시간 비중은 아직 측정하지 않았다.
- 작업: 일반 생성에서 파일별 `Sync` 호출 수와 시간을 측정하고 같은 내용의 중복 호출만 제거한다. 복사·복원으로 생성된 하위 파일과 디렉터리의 동기화 순서는 보존한다.
- 완료 조건: 생성 시간이 감소하고 [복구 테스트](../../pkg/drivers/localstorage/safety_test.go)가 통과한다. 커밋 전후에 중단해 재시작한 뒤 인덱스와 실제 파일이 일치하는지 확인한다.

- [ ] **4. BadgerDB 사용자별 캐시 용량 비교**

- 근거: [기본 설정](../../pkg/drivers/badger/badger.go#L34)은 인덱스 100MiB, 블록 256MiB이다. [사용자별 드라이브](../../internal/server/services/drives.go#L130)마다 적용되는 설정 용량이며 실제 점유량은 부하에 따라 달라진다.
- 작업: 기본값과 16MiB·32MiB 조합을 드라이브 1개와 10개에서 비교한다. 동일한 데이터와 접근 패턴으로 캐시를 채운다.
- 완료 조건: RSS, 힙, 캐시 적중률, 처리량, 95번째 백분위 지연 시간(p95)을 함께 기록한다. 읽기 손실이 크면 기본값을 유지한다.

## 3. 규모별 측정 후 진행할 작업

| 작업 | 문제와 개선 방향 | 검증 기준 |
| :--- | :--- | :--- |
| [ ] 5. LocalStorage 인덱스 | [변경마다 두 맵을 복제하고 전체 JSON을 기록](../../pkg/drivers/localstorage/transaction.go#L191)한다. 먼저 변경 항목만 롤백하도록 한다. 전체 직렬화 비용이 남으면 증분 기록을 검토한다. | 기존 파일 0개·1만 개에서 생성 B/op와 시간을 비교하고 실패 시 두 맵과 디스크 복구를 확인한다. |
| [ ] 6. Bolt 대용량 복사 | [copyEntry](../../pkg/drivers/bbolt/transfer.go#L129)가 한 트랜잭션에서 모든 청크를 복제한다. 최대 메모리가 문제라면 임시 Blob에 나눠 쓰고 마지막에 메타데이터를 교체한다. | 100MB 파일과 디렉터리 복사 시 최대 RSS를 비교한다. 중단 시 원본과 기존 대상이 보존되고 임시 데이터가 정리되는지 확인한다. |
| [ ] 7. BadgerDB 범위 읽기 | [readLocked](../../pkg/drivers/badger/badger.go#L1222)는 캐시 미스 시 256KiB 청크를 복사한다. 탐색 할당의 약 92%는 Badger 내부에서 발생했다. 전체 청크 요청에서 직접 복사 효과부터 측정한다. | 순차 읽기와 작은 범위 탐색을 구분한다. 청크 크기 변경 실험은 별도 DB에서 수행하고 기존 파일 호환성을 보장한다. |
| [ ] 8. BadgerDB 쓰기 | [writeChunks](../../pkg/drivers/badger/badger.go#L467) 자체 할당은 1MB 생성 프로파일의 약 6.6%였다. 라이브러리 내부 할당을 먼저 추적한다. | 암호화 조건을 유지하고 배치 처리 전 버퍼 재사용으로 데이터가 변하지 않는지 확인한다. |
| [ ] 9. 디렉터리 조회 | [LocalStorage](../../pkg/drivers/localstorage/localstorage.go#L131)는 전체 맵을, [Bolt](../../pkg/drivers/bbolt/bbolt.go#L326)와 [BadgerDB](../../pkg/drivers/badger/badger.go#L190)는 하위 경로를 순회한다. 병목이 확인되면 하위 경로 건너뛰기나 부모별 인덱스를 비교한다. | 전체 1만 개 중 직계 자식 10개인 경우와 직계 자식 1만 개인 경우를 비교한다. 인덱스 추가 시 상주 메모리와 변경 비용도 기록한다. |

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
- [ ] 추가 부하를 측정한다. 100MB 생성·읽기·복사, 병렬 읽기·쓰기, 다중 드라이브, 대량 목록 조회, 백업·복원을 포함한다.
- [ ] 각 작업에 기준·변경 커밋, 입력 규모, 전후 수치, 회귀 테스트 결과와 채택 여부를 기록한다.
- [ ] 같은 벤치마크에서 유의한 개선을 확인하고 내구성·호환성 검증을 통과한 항목만 완료로 표시한다.
