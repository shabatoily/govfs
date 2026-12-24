# govfs 디자인 문서

## Architecture Overview

govfs는 Fiber 기반 서버, Svelte 웹 UI, HTTP CLI로 구성된 다중 사용자 가상
파일 시스템이다. 서버는 인증된 사용자마다 선택한 드라이브를 지연 개방하며,
파일 API와 SSE 이벤트를 사용자 UUID 범위로 격리한다.

```mermaid
flowchart TB
    CLI["CLI\ncmd/govfs-cli"] -->|HTTP + JWT| API
    UI["Svelte Web UI\nwebui"] -->|HTTP + JWT / SSE| API

    subgraph Server["Fiber Server · internal/server"]
        API["Routes / Handlers"] --> Auth["JWT + Current User"]
        Auth --> Users[("System BadgerDB\nusers · drives · audit events")]
        Auth --> DriveManager["DriveManager"]
        DriveManager --> Service["Request-scoped VfsService"]
        API --> SSE["User-scoped SSE Broker"]
    end

    DriveManager --> AdminDrive[("Bolt, BadgerDB, LocalStorage\n{admin UUID}/{drive UUID}")]
    DriveManager --> UserDrive[("Bolt, BadgerDB, LocalStorage\n{user UUID}/{drive UUID}")]
```

서버 시작 흐름은 `cmd/govfs/main.go` → `internal/config.LoadWithViper` →
`internal/server.New` 순서다. `govfs init`은 `server.Initialize`를 호출해 최초 설치를 준비한다.
`server.New`는 기존 시스템 DB를 열고
`DriveManager`를 생성한 뒤 라우트와 종료 훅을 등록한다
(`internal/server/init.go`).

## Component/Module Details

```text
/
├── cmd/
│   ├── govfs/              # 서버 진입점과 설정 파일 선택
│   └── govfs-cli/                 # CLI 진입점
├── internal/
│   ├── cli/                 # login, MCP, update, VFS 명령
│   ├── client/              # 서버 HTTP API 클라이언트
│   ├── config/              # Viper 설정 로딩·경로 확장·설정 타입
│   ├── mcp/                 # CLI 세션을 사용하는 MCP 서버
│   ├── govfs/
│   │   ├── handlers/        # auth, admin, VFS, SSE, Badger HTTP 처리
│   │   ├── middlewares/     # JWT, 현재 사용자, 감사, Fiber 미들웨어
│   │   └── services/        # 사용자 저장소, DriveManager, VFS, SSE
│   └── types/               # API 요청·응답 타입
├── pkg/
│   ├── drivers/
│   │   ├── badger/          # 암호화·트랜잭션 기반 VFS
│   │   └── localstorage/    # OS 파일 시스템 기반 VFS
│   └── log/                 # VFS 로거
├── docs/                    # OpenAPI 산출물과 기능 문서
├── tools/                   # Badger 마이그레이션·테스트 데이터 도구
├── webui/                   # 내장 Svelte 5 웹 UI
├── vfs.go                   # VFS 인터페이스와 핵심 타입
└── config.toml              # 배포용 서버 설정 예시
```

### Configuration

서버는 `-config`가 없으면 `~/.govfs/config.toml`을 읽는다
(`cmd/govfs/main.go`). Viper는 점을 밑줄로 바꾼 대문자 환경 변수로 설정을
덮어쓸 수 있다. `~`로 시작하는 로그와 드라이버 경로는 사용자 홈으로 확장된다
(`internal/config/viper.go`).

핵심 설정은 다음과 같다.

- `server.auth.admin`: `govfs init`에서만 사용하는 최초 관리자 자격 증명
- `server.auth.jwt`: JWT 서명 secret과 access token 만료 시간
- `server.fiber.bodyLimit`: HTTP 요청 본문 최대 크기
- `server.middlewares`: 관리자용 진단 endpoint 활성화 여부
- `server.webui.enabled`: 내장 웹 UI 제공 여부
- `vfs.driver.badger.path`: 사용자 드라이브 루트
- `vfs.driver.localstorage.path`: LocalStorage 사용자 드라이브 루트
- `gcInterval`, `gcDiscardRatio`: 모든 사용자 BadgerDB에 공통 적용되는 GC 설정

`system.path`는 각 드라이버 루트와 독립된 시스템 DB 경로다. `vfs.defaultDriver`는 신규 계정에 적용한다.
`vfs.allowedDrivers`와 `vfs.maxDrivesPerUser`는 드라이브 생성을 제한한다
(`internal/config/viper.go`, `internal/server/services/catalog.go`).

### Authentication and User Isolation

시스템 BadgerDB는 계정과 감사 이벤트, 드라이브 소유권·이름 인덱스·기본값을 저장한다.
`govfs init`이 최초 관리자와 기본 드라이브를 만든다. 일반 기동에서는 기존 키와 스키마 버전을 확인한다
(`internal/server/services/users.go`, `internal/server/services/catalog.go`).

로그인은 bcrypt로 비밀번호를 확인하고 사용자 UUID와 세션 버전을 JWT에 기록한다.
비밀번호 변경·관리자 초기화는 세션 버전을 증가시켜 기존 토큰을 무효화한다.
세션 버전이 없는 이전 토큰도 거부하므로 업그레이드 후 재로그인이 필요하다.
인증 요청마다 JWT 검증 뒤 시스템 DB에서 현재 사용자를 다시 조회하므로 계정
비활성화와 역할 변경이 기존 token에도 즉시 적용된다
(`internal/server/middlewares/auth.go`).

VFS와 Badger 라우트는 URL에서 사용자 ID를 받지 않는다. `withVFS`와
`withBadger`는 인증된 사용자와 `X-Drive-ID`가 가리키는 드라이브의 소유자를 대조한다. 관리자도 다른
사용자의 파일 드라이브에 접근하지 못한다 (`internal/server/init.go`).

### Storage Lifecycle

`DriveManager`는 요청이 지정한 UUID 또는 헤더 생략 시 기본 드라이브 UUID를 조회하고 `path/{user UUID}/{drive UUID}`의 저장소를 열어
진행 중인 요청·스트림이 끝날 때까지 유지한다. 유휴 시간 초과와 로그아웃 시 닫는다. 동시 최초 접근과 드라이브 map은 mutex로 보호한다. 서버
종료 훅은 열린 사용자 드라이브, 시스템 DB, 서버 로그를 닫는다
(`internal/server/services/drives.go`, `internal/server/init.go`).

서버는 등록된 엔진에 따라 Bolt(`drive.db`), BadgerDB 또는 LocalStorage를 연다
(`internal/server/services/drive_store.go`). 시스템 사용자 DB는 파일 드라이버 선택과 관계없이 BadgerDB를 사용한다.
`/drives` 관리 API는 소유자별 목록, 생성, 이름 변경, 기본값, 통계와 삭제를 제공한다
(`internal/server/handlers/drives.go`). 삭제는 `deleting` 상태를 기록하고 신규 획득을 차단한다.
마지막 반납 후 저장소를 닫고 물리 경로와 인덱스를 차례로 제거한다. 중단된 삭제는 같은 ID로 재시도한다
(`internal/server/services/drive_delete.go`).
관리자 드라이브 사용량은 공통 `VFS.Tree` 결과의 item 수와 논리 크기로 계산한다.

LocalStorage는 경로를 정규화하고 `os.Root`로 파일 접근을 드라이브 안에 제한한다.
부모 디렉터리는 먼저 등록해야 하며 `.vfs*` 이름은 내부 저장용으로 예약한다.
변경은 임시 파일·인덱스와 복구 기록을 동기화한 뒤 커밋한다. 재시작 시 완료된
변경을 유지하고 미완료 파일 이동은 되돌린다. 인덱스·파일이 불일치하면 데이터를
자동 삭제하거나 인덱스를 재작성하지 않고 개방을 거부한다
(`pkg/drivers/localstorage/transaction.go`).

Badger 키 회전은 진행 중인 DB 작업과 현재 읽기 호출의 종료를 기다린 뒤 DB를 닫고
키·registry 쌍을 교체한다. 새 키로 재개방을 확인하고 커밋하며, 중단된 회전은
다음 개방에서 이전 쌍으로 복구한다. 파일 스트림은 다음 읽기 호출에서 재개방한
DB를 사용하므로 유휴 스트림 때문에 종료를 무기한 막지 않는다
(`pkg/drivers/badger/rotation.go`).

### HTTP and SSE

라우트 구성의 source of truth는 `internal/server/init.go`다.

- `/auth`: 로그인, 로그아웃, 현재 사용자, 비밀번호 변경
- `/admin`: 사용자 관리, 시스템/드라이브 상태, 감사 이벤트
- `/vfs`: 생성, 조회, 수정, 이동, 복사, 삭제, backup/restore
- `/badger`: Badger 사용자의 key 진단, 통계, 암호화 키 회전
- `/sse`: 사용자별 구독자, 발행, client 목록

SSE broker는 서버 단위 객체 하나를 사용하지만 client와 message를 사용자 ID로
범위화한다. 파일 변경 이벤트와 client 목록은 다른 사용자에게 전달되지 않는다
(`internal/server/services/sse.go`, `internal/server/handlers/sse.go`).

### CLI Session

CLI는 `govfs login`에서 서버 URL, 사용자 이름, 비밀번호를 입력받아 즉시
`/auth/login`을 호출한다. 성공하면 서버 URL, 사용자 이름, access token, 만료
시각만 mode `0600`의 `~/.govfs/config`에 저장한다. 비밀번호는 저장하지 않는다
(`internal/cli/root.go`). Token이 없거나 만료되면 다른 명령은 `govfs login`을
안내한다.

## Implementation vs Design

- `/badger/*`와 CLI `rotate`는 Badger 전용이며 LocalStorage에서는 지원하지 않는다.
- 서버에 연결되지 않았던 `internal/cloud` 구현은 제거했다. 클라우드 연동은 현재 제공하지 않는다.
- `vfs.idleTimeout`은 사용 중이 아닌 드라이브를 자동으로 닫는다. 0이면 비활성화한다.
- Read/Seek 벤치마크는 동일 파일을 반복하므로 warm-cache 성능을 주로 측정한다.
  상세 조건은 `BENCHMARK.md`를 따른다.
- `server.auth.jwt.secret`이 비어 있으면 실행 시 임의 값이 생성돼 재시작 후 기존
  token이 무효화된다. 운영 환경은 반드시 고정 secret을 제공해야 한다.
- 관리자 사용자별 통계는 기본 드라이브 기준이며 SSE 구독은 사용자 단위다. 기존 계정은 [일회성 스크립트](tools/register-drives/README.md)로 시스템 DB 복사본에 드라이브를 등록한다. `-copy`를 사용하면 등록 전에 저장소를 복사하고 검증한다. Web UI·CLI·MCP의 드라이브 선택은 후속 작업이다.

## Updated Date

- 다중 드라이브 API 반영일 2026-12-24, 기준 커밋 `3dfcb10` 이후 `feature/multi-drive-api` 작업 트리

- 최초 분석일: 2026-08-27
- 감사 수정 반영일: 2026-10-13
- 최초 분석 기준 커밋: `64256d2`
- 감사 수정 기준: `0e8c948` 이후 `fix/audit-remediation` 작업 트리
- Source of truth: `cmd/govfs/main.go`, `internal/config/`,
  `internal/server/`, `internal/cli/root.go`, `pkg/drivers/`
