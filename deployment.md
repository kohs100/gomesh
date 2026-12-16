# gomesh 배포 아키텍쳐

대상: systemd가 있는 일반 Linux 호스트 (user systemd와 linger 사용). DSM 같은 예외 플랫폼은 일단 범위 밖.

## Deployment

### Dedicated User
- 각 노드에 `gomesh:gomesh` 시스템 유저를 생성한다.
  - 원격에서 이 계정으로 SSH 접속해서 관리하는 관리용 유저다. 셸 허용, `authorized_keys` 제한(`restrict` 등)은 일단 두지 않는다.
  - 홈 디렉토리는 `/var/lib/gomesh`, 권한 `0710` (그룹은 통과만 가능하고 목록은 못 봄).
    - `~/.ssh/authorized_keys` - 접근용 공개키.
    - `~/.config/systemd/user/` - 서비스 구성.
    - `~/.config/gomesh/` - persistent 상태 (`0700`).
      - `identity.key` (`0600`), `config.yaml`, `registry.cache.yaml`
    - `~/control.sock` - 컨트롤 소켓 (아래).

### Installation
- `/opt/gomesh/bin`
  - `gomesh:gomesh` 소유, 권한 755
  - `/opt/gomesh/bin/gomesh` 에 바이너리를 설치한다.
    - `gomesh` 유저가 바이너리를 교체할 수 있어야 한다 (원격 업데이트)
- `/usr/local/bin/gomesh` 심볼릭링크가 위 바이너리를 가리킨다.
  - 모든 유저는 gomesh 바이너리를 실행할 수 있다.
    - 그러나 사용(status 조회, dial 등)은 `gomesh` 그룹 멤버여야 한다.
    - 컨트롤 소켓 기본 경로는 `/var/lib/gomesh/control.sock`. `GOMESH_CONTROL_SOCKET` 환경 변수로만 바꿀 수 있다.
      - 데몬이 소켓을 `gomesh` 그룹, 모드 `0660`으로 만든다. 홈이 `0710`이라 그룹 멤버만 경로를 통과할 수 있다.
      - `/run` 아래가 아니므로 tmpfiles.d가 필요 없다. 이전 실행이 남긴 소켓 파일은 데몬이 기동 시 정리한다.
- **알려진 위험 (일단 수용)**: 모든 유저(root 포함)가 실행하는 바이너리를 `gomesh` 계정이 교체할 수 있다. `gomesh` 계정이 탈취되면, 다른 유저나 root가 `gomesh` CLI를 실행하는 순간 그 권한으로 임의 코드가 실행된다.
  - 나중에 CLI 바이너리(root 소유)와 데몬 바이너리(`gomesh` 소유, 자동 업데이트)를 분리해서 해소한다.

### TUN Provision
- 부팅 시 TUN 인터페이스를 프로비져닝하는 one-shot systemd 서비스(시스템 유닛)를 root가 설치한다.
  - 영속 장치를 `user gomesh`로 만든다 → `gomesh` 유저의 데몬이 capability 없이 붙을 수 있고, 다른 유저는 처리기를 붙일 수 없다.
  - 오버레이 주소 대역의 첫 두 주소는 예약이다 (registry 검증에서 노드 주소로 거부).
    - `<prefix>::` 는 모든 노드의 TUN 주소 (registry에서 노드 주소로 쓸 수 없음).
    - ex. `fd00:1234:5678::/64` 의 경우 TUN 주소는 `fd00:1234:5678::`.
    - root 설정 시점에는 그 노드의 오버레이 주소를 모르므로 공통 주소를 쓴다. 대역(prefix)은 메시 전체에 고정이라 유닛에 적는다.
  - TUN은 outbound 패킷 캡처 용도로만 쓰고, 이 인터페이스로 요청이 들어오지 않는다.
  - 사용은 system-wide (tailscale처럼 호스트의 모든 유저가 오버레이 주소로 접속 가능). 제한하는 것은 "TUN에 처리기를 붙일 수 있는 유저"뿐이다.
- 유닛은 `deploy/install-root.sh`가 입력값으로 만든다. 생성 결과 예시 (`/etc/systemd/system/gomesh-tun.service`)
  ```ini
  [Unit]
  Description=gomesh TUN device
  Before=systemd-user-sessions.service   # linger된 user@gomesh보다 먼저

  [Service]
  Type=oneshot
  RemainAfterExit=yes
  ExecStart=/usr/sbin/ip tuntap add dev gomesh0 mode tun user gomesh
  ExecStart=/usr/sbin/ip link set gomesh0 mtu 1280 up
  ExecStart=/usr/sbin/ip -6 addr add fd00:1234:5678::/128 dev gomesh0 nodad
  ExecStart=/usr/sbin/ip -6 route add fd00:1234:5678::/64 dev gomesh0
  ExecStop=/usr/sbin/ip tuntap del dev gomesh0 mode tun

  [Install]
  WantedBy=multi-user.target
  ```
- 처리기: **gomesh 데몬에 tun2socks 엔진(core, gVisor 스택)을 내장**했다. 로컬 구성의 tun listener로 장치 이름을 지정한다. 별도 SOCKS listener나 별도 프로세스는 없다.
  ```yaml
  listeners:
    - {name: tun, type: tun, device: gomesh0, policy: {allow_fwd: bulk}}
  ```
  - 기동 시 장치에 registry 대역의 `::`가 없으면 실패한다 (설치 스크립트의 prefix와 registry가 어긋난 경우).
  - 자기 자신의 오버레이 주소로 가는 연결도 처리한다 (포트 접속은 inbound 규칙 없이 허용, 서비스는 규칙 적용).
  - 이 호스트가 보낸 흐름만 받는다. IPv6 forwarding을 켠 호스트에서도 다른 기기의 패킷은 버린다.
  - 장치를 지우거나 다시 만들면 데몬이 오류로 종료되고, 아래 유닛의 `Restart=on-failure`로 다시 붙는다.

### 데몬 서비스 (user systemd)
- `~/.config/systemd/user/gomesh.service`
  ```ini
  [Unit]
  Description=gomesh mesh daemon

  [Service]
  ExecStart=/opt/gomesh/bin/gomesh serve %h/.config/gomesh/config.yaml
  # SIGHUP: registry 다시 읽기 (systemd는 줄 끝 주석을 지원하지 않아 kill의 인자로 넘어감)
  ExecReload=/bin/kill -HUP $MAINPID
  Restart=on-failure
  RestartSec=5

  [Install]
  WantedBy=default.target
  ```
- 로그는 user journal (`journalctl --user -u gomesh`).
- 로컬 구성 예시 (`~/.config/gomesh/config.yaml`, 경로 부분만)
  ```yaml
  node: {private_key: ~/.config/gomesh/identity.key}   # alias는 registry에서 peer ID로 찾음
  registry:
    source: https://example.com/registry.yaml
    cache: ~/.config/gomesh/registry.cache.yaml
  control: {socket: /var/lib/gomesh/control.sock, group: gomesh}
  ```

### 업데이트 (중앙 관제식)
- 관리 호스트가 각 노드에 `gomesh` 계정으로 SSH 접속해서 밀어 넣는다.
  1. 새 바이너리를 `/opt/gomesh/bin/gomesh.new`로 복사
  2. 기존 것을 `gomesh.prev`로 보관하고 `mv gomesh.new gomesh` (rename으로 교체. 실행 중인 파일에 덮어쓰면 `ETXTBSY`)
  3. `systemctl --user restart gomesh`, `gomesh status`로 확인. 실패하면 `gomesh.prev`로 되돌림
- 무결성 검증(서명·해시)은 SSH 채널을 신뢰하는 것으로 대신한다.

### 방화벽
- registry에 `endpoints`가 있는 노드(릴레이 등)는 그 포트를 TCP/UDP로 연다.
  - ex. firewalld: `firewall-cmd --permanent --add-port=4001/tcp --add-port=4001/udp && firewall-cmd --reload`
- endpoint가 없는 노드는 열 필요 없음 (나가는 연결과 hole punching만 씀).

## 설치 절차
### root에 의해 수행 (`deploy/install-root.sh`)
- 입력
  - `--ssh-key` 관리용 SSH 공개키 (문자열 또는 파일)
  - `--prefix` 오버레이 대역 (registry의 `ipv6_prefix`, `::`로 끝나는 `/64`)
  - `--tun` TUN 인터페이스 이름 (tun listener의 `device`)
  - `--open-port` 개방할 포트, 여러 번 지정 가능 (registry에 endpoint가 있는 노드만. TCP/UDP 모두 개방. firewalld 또는 ufw)
- 여러 번 실행해도 됨 (이미 있는 유저·키·유닛은 그대로 두거나 갱신)
- `gomesh:gomesh` 시스템 유저/그룹 생성 (홈 `/var/lib/gomesh`, `0710`, 셸 있음)
  - SSH 관리용 공개키 등록
  - linger 활성화 (`loginctl enable-linger gomesh`)
- TUN Provisioning one-shot systemd 서비스 설치 및 활성화
- `/opt/gomesh/bin/` 생성 및 소유권 위임
- `/usr/local/bin/gomesh` 심볼릭 링크 생성
- endpoint가 있는 노드면 방화벽 포트 개방
- 로컬 사용자 중 CLI를 쓸 사람의 `gomesh` 그룹 추가는 스크립트 밖에서 필요할 때 (`usermod -aG gomesh <user>`)

### gomesh 관리계정에서 수행
- 바이너리 설치
- 노드에서 키 생성: `gomesh keygen ~/.config/gomesh/identity.key` → 출력된 peer ID를 관리자가 registry에 등록
  - 비밀키는 노드 밖으로 나가지 않는다.
- 로컬 구성(`config.yaml`) 배치 (tun listener 포함)
- user systemd 서비스 등록 및 시작 (`systemctl --user enable --now gomesh`)

## TODO
- gomesh 관리계정 단계의 스크립트 (바이너리 설치, keygen, 구성 배치, 서비스 등록)
- DNS 연동: `.mesh`를 데몬의 DNS listener로 보내는 설정 (예: systemd-resolved `DNS=127.0.0.1:1053`, `Domains=~mesh`)
- CLI 바이너리와 데몬 바이너리 분리 (Installation의 알려진 위험)
- DSM 등 user systemd가 없는 플랫폼의 절차 (borg 클라이언트만 필요하면 root 설치 없이 `gomesh rsh --nodaemon <config>`로 충분함. README 참고)
