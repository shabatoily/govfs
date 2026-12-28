# 기존 `/usr/local/bin` 설치에서 이전하기

설치 경로만 바꾸는 경우, 같은 사용자 계정에서 기존 설정과 데이터 경로를
그대로 사용하면 저장 데이터를 이어서 사용할 수 있습니다. 설치 스크립트는
기존 `~/.govfs/config.toml`을 보존합니다. 스크립트는 최신 릴리즈를 설치하므로,
오래된 버전에서 이전할 때는 [릴리즈 노트](https://github.com/meteormin/govfs/releases)의
호환성 안내를 확인하세요. 사용자 시스템 도입 전의 단일 Badger DB는
[별도 이전 절차](../features/USER_SYSTEM_VALIDATION.md)를 따릅니다.

1. 서비스를 등록해 사용 중이면 기존 바이너리로 중지합니다. 직접 실행 중인
   서버는 실행한 터미널에서 종료합니다. 서버 중지 후 기존 설정과 실제 데이터
   디렉터리를 백업하세요.

   ```bash
   /usr/local/bin/govfs service stop
   ```

2. 같은 사용자 계정에서 새 스크립트로 설치하고 [셸별 PATH 설정](../../README.md#install-and-build)을 적용한 뒤 실행 파일 경로를 확인합니다.

   ```bash
   bash install.sh
   # 사용 중인 셸에 맞게 PATH를 설정한 뒤 경로를 확인합니다.
   command -v govfs
   command -v govfs-cli
   ```

3. 기존 서비스는 이전 바이너리의 절대 경로를 참조하므로 등록을 갱신합니다.
   별도 설정 파일이나 `SERVER_AUTH_*` 환경 변수로 서비스를 등록했다면 같은
   값으로 다시 등록하세요.

   ```bash
   /usr/local/bin/govfs service uninstall
   "$HOME/.govfs/bin/govfs" service install
   "$HOME/.govfs/bin/govfs" service start
   "$HOME/.govfs/bin/govfs" service status
   ```

4. 새 서버에서 기존 데이터가 보이는지 확인한 뒤, 이전 바이너리가 더 이상
   필요 없다면 두 파일을 정리합니다. 시스템 디렉터리에 쓰기 권한이 필요할 수
   있습니다.

   ```bash
   sudo rm -f /usr/local/bin/govfs /usr/local/bin/govfs-cli
   ```
