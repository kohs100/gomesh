# gomesh

go-libp2p 기반의 소규모 프라이빗 메시 네트워크. 각 노드의 localhost 서비스를 다른 노드에서 SOCKS5, TCP 포워딩, TUN(오버레이 IPv6 주소로 직접 접속), stdin/stdout 파이프로 쓸 수 있게 함.

- 노드끼리는 가능하면 **직접 연결** (direct dial, 안 되면 릴레이를 통한 DCUtR hole punching, 공통 릴레이가 없으면 fwd 경로를 통한 hole punching)
- 직접 연결이 안 되는 쌍은 정책으로 허용한 경우에만 **애플리케이션 레벨 중계**(`/gomesh/fwd`, 릴레이 수는 보내는 쪽 설정, 기본 최대 3개)로 연결. 출발지와 목적지가 e2e Noise로 서로 인증하므로 릴레이는 페이로드를 볼 수 없음
- 노드 목록과 신뢰는 중앙에서 배포하는 **registry** 한 파일로 관리. registry에 없는 peer와는 연결 자체를 맺지 않음
- 오버레이 목적지는 메시 노드의 localhost. 메시 밖으로는 exit 서비스를 연 노드를 지정한 `socks5-remote` listener로 나감 (`ssh -D`와 같은 용도)

지원 플랫폼은 Linux amd64/arm64 (Synology DSM 7.1, 커널 4.4 포함).

## 빌드

Go 1.27 이상이 필요함.

```sh
go build -o gomesh ./cmd/gomesh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o gomesh-arm64 ./cmd/gomesh
```

## 빠른 시작

### 1. identity 생성
노드마다 키를 만들고, 출력되는 peer ID를 registry에 적음.

```sh
gomesh keygen ~/.config/gomesh/identity.key
# 12D3KooW...
```

### 2. registry 작성 (모든 노드가 같은 파일을 공유)

```yaml
version: 1
revision: 1                       # 올릴 때마다 증가. 낮거나 같은 revision의 다른 내용은 거부함
network:
  name: private-mesh
  ipv6_prefix: 'fd00:1234::/64'   # 노드 오버레이 주소 대역. ::는 예약 (모든 노드의 TUN 주소)
  domain: mesh                    # <alias>.mesh 로 접근
nodes:
  lab-01:
    peer_id: '12D3KooW...'
    ipv6: 'fd00:1234::10'
    tags: [lab, udpwall]
  home-01:
    peer_id: '12D3KooW...'
    ipv6: 'fd00:1234::2'
    tags: [home]
  relay-01:
    peer_id: '12D3KooW...'
    ipv6: 'fd00:1234::3'
    tags: [public]
    endpoints:                    # 다른 노드가 dial할 수 있는 공개 주소
      - /ip4/198.51.100.10/tcp/4001
      - /ip4/198.51.100.10/udp/4001/quic-v1
    relay: {enabled: true}

underlay:                         # 전송 방식 제한 (예: 경계를 넘는 UDP 금지)
  ip_sets:                        # 규칙에서 CIDR 대신 이름으로 쓰는 대역 묶음
    campus: ['192.0.2.0/24', '198.51.100.0/24']
    lan: ['10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', 'fc00::/7']
  rules:
    - name: udpwall-boundary
      match: {local_tags: [udpwall], remote_ip_not_in: [campus, lan]}   # CIDR와 ip_sets 이름을 섞어 쓸 수 있음
      deny_transports: [quic]

relay_policy:                     # fwd에 쓸 수 있는 릴레이를 class별 태그(AND)로 제한
  classes:
    bulk: {allowed_tags: [public]}
    control: {allowed_tags: [public]}   # status 질의와 경로 탐색에 쓰임
```

- alias와 peer ID는 1:1. alias, peer ID, IPv6 중 하나라도 겹치면 registry를 거부함
- 노드는 자기 항목을 키의 peer ID로 찾으므로 로컬 구성에 alias를 적지 않음. registry에서 alias를 바꾸면 노드가 따라감. 자기 오버레이 주소가 바뀐 revision은 재시작 전까지 거부함
- source는 로컬 파일 또는 `https://` URL (`http://`는 거부). 마지막으로 검증된 registry를 캐시에 저장하고, source에 닿지 않으면 캐시로 기동함
- 공개 URL에 내용(공인 주소, 태그)을 드러내기 싫으면 `gomesh seal-registry registry.yaml registry.sealed`로 봉인해 게시: registry의 모든 노드 identity 키로 age 암호화되어 그 노드들만 열 수 있음. 노드는 봉인 여부를 알아서 처리하므로 설정할 것은 없음

### 3. 로컬 구성 (노드마다)

```yaml
# 파일 경로의 ~/는 gomesh를 실행하는 유저의 홈 ($HOME)
node:
  private_key: ~/.config/gomesh/identity.key   # alias와 오버레이 주소는 registry에서 이 키의 peer ID로 찾음

registry:
  source: https://example.com/registry.yaml
  cache: ~/.config/gomesh/registry.cache.yaml

control:
  socket: /var/lib/gomesh/control.sock   # CLI ↔ 데몬 통로. 모드 0660. CLI의 기본 경로라서 다르게 두면 CLI에 GOMESH_CONTROL_SOCKET 필요
  group: gomesh                      # 소켓 소유 그룹. 생략하면 gomesh

cli:
  policy:
    allow_fwd: bulk                  # gomesh dial/rsh 세션이 direct 실패 시 fwd를 쓸지
forwarding:
  max_relay_hops: 3                  # 이 노드가 여는 fwd 경로의 릴레이 수 상한 (생략하면 3)

listeners:
  - name: local-socks
    type: socks5
    listen: '127.0.0.1:1080'
    policy: {allow_fwd: bulk, bandwidth: unlimited}
  - name: shared-socks
    type: socks5
    listen: '0.0.0.0:1081'           # loopback이 아니면 인증 필수
    auth: {type: userpass, credentials_file: ~/.config/gomesh/users}   # user:password 줄 단위, 모드 0600
    policy: {bandwidth: 10Mbps, max_sessions: 32}                 # allow_fwd 없음 → direct만
  - name: garage-rpc
    type: tcp
    listen: '127.0.0.1:3901'
    target: {peer: home-01, port: 3901}
  - name: via-oci
    type: socks5-remote              # CONNECT 목적지를 해석 없이 oci의 exit 서비스로 넘김 (이름 해석도 oci에서)
    listen: '127.0.0.1:1082'
    target: {peer: oci, service: internet}
    policy: {allow_fwd: bulk}        # TCP CONNECT만 지원
  - name: tun
    type: tun
    device: gomesh0                  # root가 이 데몬 유저 소유로 만들어 둔 TUN 장치 (deploy/install-root.sh)
    policy: {allow_fwd: bulk}
  - name: mesh-dns
    type: dns
    listen: '127.0.0.1:1053'

inbound:                             # 들어오는 세션 허용 규칙. 기본은 모두 거부
  - name: garage
    proto: tcp                       # ports를 쓰면 proto 필수
    ports: ['3900-3910']
    from_peers: [home-01]
  - name: borg
    services: [borg]
    from_tags: [lab]
  - name: exit
    services: [internet]             # exit은 services 규칙으로만 허용됨
    from_tags: [lab]
  - name: metrics
    services: [metrics]              # 내장 metrics 서비스. 규칙이 있어야 열림 (status는 기본 허용)
    from_tags: [owned]

services:
  - name: borg
    type: subprocess
    command: [/usr/bin/borg, serve, --restrict-to-repository, /backup/repo]
  - name: internet
    type: exit                       # 이 노드를 출구로 씀. 기본은 인터넷만
    # allow_local: true              # 이 호스트 자신(루프백, 자기 주소, 링크 로컬·클라우드 메타데이터)도 허용
    # allow_private: true            # 이 호스트가 속한 사설망(RFC 1918, 100.64/10, ULA)도 허용

relay_service:                       # 릴레이 노드에서만 의미 있음
  limits:
    bandwidth: 20Mbps                # 릴레이 전체 합산, 방향별
    per_session_bandwidth: 5Mbps
    max_sessions: 64
```

### 4. 실행

```sh
gomesh serve ~/.config/gomesh/config.yaml
```

- `SIGHUP` 또는 1분 주기로 registry를 다시 읽음. 노드가 삭제되거나 peer ID가 바뀌면 그 peer가 낀 세션(중계 중인 것 포함)을 즉시 끊음
- 태그나 ACL 변경은 새 세션부터 적용하고 기존 세션은 유지함

## 사용

클라이언트가 메시에 들어오는 입구는 로컬 구성의 `listeners`와 CLI임.

| 입구 | 받는 것 | 목적지 |
|---|---|---|
| `socks5` | SOCKS5 CONNECT, UDP ASSOCIATE | 메시 노드의 localhost 포트 (`<alias>.mesh` 또는 오버레이 주소) |
| `socks5-remote` | SOCKS5 CONNECT | 아무 주소. 지정한 노드의 exit 서비스를 거쳐 그 노드의 네트워크로 나감 |
| `tcp` | 일반 TCP 연결 | 구성에 고정한 노드의 포트 하나 |
| `tun` | 호스트 전체의 오버레이 주소행 TCP/UDP | 주소의 주인 노드의 localhost 포트 |
| `dns` | DNS 질의 | `.mesh` 이름 → 오버레이 주소 (세션 아님) |
| CLI `dial`/`rsh` | stdin/stdout | 노드의 서비스 |

모든 listener는 `policy`로 fwd 허용 class(`allow_fwd`, 없으면 direct만), 대역폭, 동시 세션 수를 정함.

### 목적지 주소
- `home-01.mesh:3901` 또는 `[fd00:1234::2]:3901` → home-01의 localhost:3901
- 목적지 쪽에서는 항상 `127.0.0.1`을 먼저, 안 되면 `::1`로 연결함

### SOCKS5
CONNECT와 UDP ASSOCIATE를 지원함.

```sh
curl --socks5-hostname 127.0.0.1:1080 http://home-01.mesh:8080/
```

- UDP ASSOCIATE는 목적지 peer별로 스트림을 하나씩 만들어 재사용함. 데이터그램마다 목적지 포트에 inbound ACL을 적용함
- UDP는 신뢰성 있는 스트림 위로 보내므로 손실·순서 특성이 보존되지 않음 (재전송, head-of-line blocking 가능)
- 인증 실패는 출발 IP별로 rate limit함 (IPv6는 /64 단위)

### 원격 SOCKS5와 exit (`type: socks5-remote`)
`ssh -D`처럼 지정한 노드를 출구로 삼아 메시 밖으로 나감.

```sh
curl --socks5-hostname 127.0.0.1:1082 https://example.com/   # oci 노드의 IP로 나감
```

- CONNECT 목적지(이름 또는 IP)를 해석하지 않고 그대로 `target`의 exit 서비스로 넘김. 이름 해석도 출구 노드가 함 (DNS가 로컬로 새지 않음)
- 출구 노드는 `services`에 `type: exit` 서비스를 두고, `services` inbound 규칙으로만 허용함. 포트 규칙으로는 열리지 않음
- 출구 노드는 기본적으로 인터넷으로만 내보냄. 이름은 출구에서 풀고, 실제로 연결하려는 IP마다 검사함
  - `allow_local: true`면 출구 호스트 자신(루프백, 호스트에 붙은 주소, 링크 로컬. 클라우드 메타데이터 포함)도 허용. 이걸 켜면 exit을 허용받은 peer에게 그 호스트의 모든 TCP 포트를 여는 것과 같음
  - `allow_private: true`면 출구 호스트가 속한 사설망(RFC 1918, 100.64.0.0/10, IPv6 ULA)도 허용
  - 메시 오버레이 대역, 멀티캐스트, 브로드캐스트는 항상 거부
  - 규칙에 걸리면 SOCKS reply `0x02`
- TCP CONNECT만 지원. UDP ASSOCIATE는 command not supported(`0x07`)로 거부
- 오류 응답: 거부·서비스 없음 → `0x02`, 연결 거부 → `0x05`, 이름 해석·도달 실패 → `0x04`
- 인증 규칙은 `socks5`와 같음 (loopback이 아니면 인증 필수)

### TCP 포워딩 (`type: tcp`)
`listen`으로 받은 연결을 `target`의 노드·포트 하나로 그대로 넘김. 위 예시의 `garage-rpc`는 `127.0.0.1:3901` → home-01의 localhost:3901.

### TUN (`type: tun`)
오버레이 주소로 가는 일반 TCP/UDP 트래픽을 그대로 받음 (tailscale처럼 호스트 전체에서 사용).

- root가 영속 TUN 장치를 데몬 유저 소유로 만들고 `<prefix>::/128` 주소와 오버레이 `/64` 라우트를 붙여 둠 (`deploy/install-root.sh`). 데몬은 capability 없이 그 장치에 붙음
- 데몬 안의 사용자 공간 TCP/IP 스택(tun2socks의 core, gVisor)이 TCP 연결과 UDP 흐름을 하나씩 세션으로 바꿈. 정책·대역폭·세션 수 제한은 다른 listener와 같음
- 기동 시 장치에 registry 대역의 `::`가 없으면 실패함 (다른 대역으로 프로비저닝한 장치를 잡아냄)
- TCP는 세션을 먼저 열고 handshake를 끝냄. 세션을 열 수 없으면 연결 거부(RST)로 보임
- 이 호스트가 보낸 흐름만 받음. 출발 주소가 호스트의 주소가 아니면 버림 (IPv6 forwarding 호스트에서 다른 기기가 이 노드 신원을 쓰지 못하게)
- 장치가 사라지면 listener가 실패하고 데몬이 종료됨 (서비스 관리자가 재시작)
- 자기 자신의 오버레이 주소로 가는 연결도 됨. 포트 접속은 inbound 규칙 없이 허용하고(어차피 localhost로 닿음), 서비스는 규칙을 적용함. 랜 주소에 연 SOCKS listener를 거친 자기 자신 접속은 포트도 규칙이 필요함
- 노드당 tun listener는 하나

### DNS
`.mesh` 전용 권한 서버. 등록된 alias의 AAAA를 오버레이 주소로 응답하고, 미등록 이름은 NXDOMAIN, `.mesh` 밖의 질의는 REFUSED.

```sh
resolvectl dns gomesh0 127.0.0.1:1053
resolvectl domain gomesh0 '~mesh'
```

### CLI 파이프 (`dial`, `rsh`)
CLI는 libp2p를 띄우지 않고 데몬의 control socket을 경유함. stdout은 데이터 전용이고 로그와 오류는 stderr로 감.

```sh
gomesh dial home-01 borg                     # stdin/stdout을 원격 서비스에 연결
export BORG_RSH="gomesh rsh --service borg"  # ssh 호환 형태
export BORG_REPO="ssh://home-01/backup/repo"
```

control socket 경로는 `GOMESH_CONTROL_SOCKET` 환경 변수로 바꿀 수 있음 (기본 `/var/lib/gomesh/control.sock`). 프로토콜은 [docs/control.md](docs/control.md).

데몬 없이 쓰려면 `--nodaemon <config.yaml>`. 경로의 `~/`는 gomesh가 직접 풀기 때문에 셸을 거치지 않는 `BORG_RSH` 안에서도 됨: CLI 프로세스 안에서 노드를 띄워 세션 하나만 열고 끝냄 (DSM처럼 데몬을 두기 어려운 호스트의 borg용).

```sh
export BORG_RSH="gomesh rsh --nodaemon ~/.config/gomesh/config.yaml --service borg"
```

- 이 노드는 나가는 세션만 엶. 들어오는 세션, fwd 중계, 릴레이 서비스는 하지 않으므로 구성의 `inbound`, `services`, `listeners`는 무시됨. `control.socket`도 필요 없음
- 같은 키로 이 호스트에서 다른 gomesh(데몬 포함)가 떠 있으면 실패함 (키 파일 잠금). 다른 호스트와 같은 키를 쓰는 건 검사하지 않으니 키는 호스트마다 따로 둘 것
- 세션을 열기 전에 릴레이 연결과 직접 연결 시도(dial, DCUtR, fwd 경유 펀칭)를 기다렸다가 가장 좋은 경로로 엶. 열린 세션은 경로를 바꾸지 않으므로, borg 세션이 fwd로 시작해 끝까지 fwd로 가는 일을 피하려는 것. 그래서 NAT 뒤 목적지면 시작에 수 초에서 수십 초 걸림

| 종료 코드 | 의미 |
|---|---|
| 0 | 정상 종료 |
| 1 | 그 밖의 오류 (사용법, control socket 응답 오류 등) |
| 2 | 경로 실패 (`PATH_FAILED`. direct 실패, fwd 경로 없음 등) |
| 3 | 목적지 inbound ACL 거부 (`DENIED`) |
| 4 | 서비스 없음 또는 백엔드 연결 거부 (`NO_SUCH_SERVICE`, `CONNECT_REFUSED`) |
| 5 | 세션 도중 reset (`RESET`) |

### 상태 조회

```sh
gomesh status            # 자기 노드
gomesh status home-01    # 지정한 노드 (일반 세션과 같은 경로로 질의)
gomesh status --all      # 모든 노드. 결과는 질의한 alias를 키로 묶음
gomesh metrics [<alias>|--all]   # 같은 방식으로 metrics 조회
```

둘 다 JSON으로 출력함. 노드 식별은 peer ID로 하며, alias는 registry로 찾음.

```sh
gomesh registry          # 데몬이 쓰고 있는 registry (봉인된 source도 평문으로). fetch 상태는 앞의 # 주석
gomesh registry --json   # 같은 내용을 JSON으로 (revision, source, 마지막 성공·시도 시각, 실패 이유, 원문)
```

- `status`: 경로 탐색에 쓰이는 정보만 담음. 빌드 버전, 연결(상대, direct/circuit, 전송 방식), reservation, 릴레이 한도와 사용량, 홉 수별 열린 세션 수, registry revision과 마지막 fetch 시각. registry 멤버 전체가 기본으로 조회할 수 있음
- `metrics`: 대시보드용. 서비스별 상태, 이 노드를 거쳐 가는 세션 목록(누가 누구와), 경로 종류별 세션 수, DCUtR와 fwd 경유 펀칭의 성공·실패, 데몬의 CPU·메모리, 그리고 호스트 정보(아래). **inbound 규칙에 `services: [metrics]`가 있어야** 다른 노드가 조회할 수 있음. 자기 노드는 control socket으로 항상 조회됨
- 호스트 정보 (Linux, 데몬이 15초마다 수집. 권한 없는 계정으로 읽히는 것만):
  - OS, 커널, 가동 시간, CPU 모델·개수·사용률·load average, 메모리·스왑, OOM kill 횟수
  - 디스크 파일시스템별 용량 (ext4, xfs, btrfs, zfs 등. 장치당 한 번)
  - NIC별 누적 바이트와 속도, 에러·드롭 (lo, veth 제외)
  - 디스크별 읽기·쓰기 속도와 busy 비율
  - md RAID 배열 상태 (degraded, 재구성 진행률)
  - ZFS 풀 (1분마다 `zpool list` / `zpool status`): health, 용량, 단편화, scrub·resilver 상태, 장치별 상태와 에러 수, 데이터 에러 요약

### 웹 대시보드 (`gomesh-dash`)

별도 바이너리. 데몬의 control socket만 읽고(registry, `status --all`, `metrics --all`) identity나 registry source가 필요 없음. 그래서 보이는 범위는 그 데몬의 권한 그대로이고, 노드별 metrics 규칙이 계속 판단함. UI를 고쳐도 메시 데몬을 재시작하지 않음.

```sh
go build -o gomesh-dash ./cmd/gomesh-dash
gomesh-dash                                    # http://127.0.0.1:8090/ , 15초마다 갱신
gomesh-dash -listen unix:/run/gomesh-dash.sock # control socket처럼 0660, 같은 그룹. ssh -L 8090:/run/gomesh-dash.sock
gomesh-dash -expect-down dsm                   # --nodaemon 호스트는 응답이 없어도 경보하지 않음
```

- 실행 계정은 control socket 그룹(`gomesh`) 멤버여야 함
- **오버레이 주소에 열지 않음**: 그 포트에 닿는 누구나 모든 노드의 metrics를 보게 되어 metrics 규칙이 무의미해짐. 보는 기기에서 직접 띄우거나 `ssh -L`로 붙음
- 기본은 localhost만. Host 헤더가 localhost 계열이 아니면 거부함(DNS rebinding 방어). 다른 이름으로 붙어야 하면 `-allow-host`
- 화면: 요약, 경보(디스크 80/90%, ZFS·md 이상, 응답 없는 노드, registry revision 뒤처짐, 버전 차이, 릴레이 세션 한도), 연결(단일 링 그래프와 매트릭스 토글), 노드 표(CPU 1시간 추이), 노드 상세(파일시스템, md, ZFS 장치 트리, NIC, 디스크 I/O, 연결, reservation, 서비스, 경유 세션)
- 이력은 메모리에만 1시간치(CPU, 메모리). 재시작하면 사라짐. 긴 이력과 경보는 `/metrics`를 Prometheus로 수집
- `/metrics`: 마지막 폴링 결과를 Prometheus 텍스트 형식으로 냄(수집 요청마다 노드를 다시 조회하지 않음). 모든 지표에 `node` 레이블
  - 메시: `gomesh_node_up`, `gomesh_node_metrics_up`, `gomesh_node_info{version,relay,tags}`, `gomesh_node_registry_revision`, `gomesh_node_connections{peer,mode,transport}`, `gomesh_node_reservation{relay}`, `gomesh_node_active_sessions{hops}`, `gomesh_sessions_opened_total{hops}`, `gomesh_dcutr_total`·`gomesh_fwd_punch_total{result}`, `gomesh_relay_*`, `gomesh_service_active_sessions{service}`, `gomesh_process_*`
  - 호스트(`gomesh_host_*`): CPU 시간 카운터(`mode=busy|idle`)와 load, 메모리·swap, OOM kill, 파일시스템 크기·사용·여유, NIC·디스크 바이트 카운터와 I/O 시간, md degraded·sync, ZFS 풀 상태·용량·단편화와 장치별 오류
  - 카운터는 노드 데몬이 재시작하면 0부터 다시 셈(`rate()`가 처리). `-expect-down` 노드는 `gomesh_node_up`을 내지 않음
  - Prometheus는 같은 호스트에서 `127.0.0.1:8090/metrics`를 수집(Host 검사는 페이지와 같음). 지표별 의미와 쿼리 예시는 [docs/metrics.md](docs/metrics.md). 경보 규칙과 Grafana 대시보드는 `deploy/monitoring/`(metrics.md 8절)
- `/?once`는 스트리밍 없이 한 번만 그림(인쇄, 스크린샷), `/?node=<alias>`는 그 노드 상세를, `/?view=graph|matrix`는 연결 보기를 정함. API: `/api/snapshot`, `/api/events`(SSE)

## 경로 선택

세션마다 수립 시점에 경로를 정하고, 세션은 그 경로에 고정됨.

1. 목적지와 direct 연결이 있으면 그 연결에 스트림을 염 (QUIC 우선)
2. 없으면 direct dial, 실패하면 릴레이를 통한 DCUtR (grace 5초)
3. 그래도 direct가 없거나, 있던 direct 연결에서 스트림을 열 수 없으면
   - 프론트엔드 정책에 `allow_fwd`가 없으면 실패 (SOCKS reply `0x04`, CLI exit 2)
   - `allow_fwd: <class>`가 있으면 class를 만족하는 릴레이로 fwd. 직접 연결된 릴레이부터 status를 물어, 응답에 나온 연결을 따라 한 단계씩 넓혀 가며 경로를 찾음 (트리워킹, 깊이는 `forwarding.max_relay_hops`). 가까운 경로가 있으면 거기서 멈추고, 성공한 경로는 짧게 캐시함
4. fwd로 연 뒤에는 백그라운드에서 direct 연결을 다시 시도함. 공통 릴레이가 없어 DCUtR가 안 되는 쌍은 fwd 채널로 주소를 교환해 hole punching을 함. 성공하면 이후 세션은 direct
   - direct 시도가 이미 실패한 상대에게는 새 세션이 dial·DCUtR를 기다리지 않고 바로 fwd로 감 (재시도는 30초 주기로 백그라운드에서)

- 일반 노드는 모든 릴레이에 연결과 reservation을 상시 유지하고, 릴레이끼리는 연결만 유지함
- 세션 수립 전체 deadline은 12초

## 테스트

### 단위·통합 테스트
같은 프로세스 안에서 여러 노드를 loopback으로 띄워 검증함.

```sh
go test -race ./...
```

### 실제 호스트 e2e (`e2e/gmtest`)
ssh로 접근 가능한 실제 호스트에 데몬을 배포하고, 로컬에서 시나리오 전체를 돌림. 호스트 정보는 git에 넣지 않는 `e2e/hosts.json`에 둠.

```sh
cp e2e/hosts.example.json e2e/hosts.json     # 실제 호스트로 수정
go run ./e2e/gmtest run                      # -keep: 끝난 뒤에도 메시 유지
go run ./e2e/gmtest stop                     # -keep으로 남긴 메시 정리 (로그 수집 포함)
```

필요한 호스트 구성:

| 항목 | 역할 |
|---|---|
| 로컬 (`local_ip`, `inside_cidr`) | 클라이언트. `inside_cidr` 밖으로는 QUIC을 쓰지 않음 |
| `lab` | `inside_cidr` 안의 다른 호스트. 로컬과 DCUtR로 직접 연결됨. `nft`를 쓸 수 있어야 함 (root) |
| `relay_a`, `relay_b` | 로컬에서 닿는 외부 릴레이. 4001 TCP/UDP 개방 |
| `relay_far` | 로컬에서 **닿지 않는** 외부 릴레이. 4001 TCP/UDP 개방. underlay 규칙으로 `relay_a`와는 연결하지 않게 함 |
| `nat` | NAT 뒤 호스트. underlay 규칙으로 `relay_a`, `relay_b`에는 붙지 않게 함 (릴레이로는 `relay_far`만) |

- 로컬 호스트에는 `local`과 `edge` 두 노드가 뜸. `edge`는 underlay 규칙으로 `relay_a`와 `inside_cidr`에만 붙음
- 릴레이 메시를 일부러 끊어 둠 (`relay_a` ✕ `relay_far`). 그래서 `local → nat`은 처음엔 릴레이 2개(그 뒤 fwd 경유 펀칭으로 direct), `edge → relay_far`는 2개, `edge → nat`은 3개를 거침

- 각 호스트의 `~/gomesh-e2e`를 지우고 새로 설치함. 테스트 백엔드는 47101–47104 포트(loopback)를 씀
- 다루는 시나리오: 경로 종류별 세션(direct, DCUtR, fwd 1·2·3단, 2단 떨어진 릴레이 대상), fwd 경유 펀칭, 대용량 전송, SOCKS CONNECT / UDP ASSOCIATE, TCP 포워딩, DNS, TUN listener(자기 주소 포함), direct 전용 정책, ACL과 종료 코드, 인증 실패 폭주, accept EMFILE 복구, 끊긴 direct 연결에서 fwd로 대체, 수신 전용 UDP 세션의 idle 유지, registry revoke
- TUN 경로 테스트는 root 없이 돌아감. `pasta`로 만든 네트워크 네임스페이스 안에서 루트 설치 스크립트와 같은 방식으로 `gomesh0`을 만들고, 그 안에서 `tun` 노드 데몬을 띄워 tun listener로 붙임. 일반 TCP/UDP 클라이언트가 다른 노드와 자기 자신의 오버레이 주소로 그대로 동작하는지, DNS 조회 뒤 접속, ACL 거부를 확인함. `pasta`가 없으면 건너뜀
- `lab` 호스트에 일시적으로 nftables 테이블(`inet gomesh_e2e`)을 추가하고 테스트가 끝나면 지움
- 결과는 `e2e/out/report.txt`, 각 호스트 로그는 `e2e/out/logs/`

## 문서
- [docs/spec.md](docs/spec.md): 설계와 결정 사항 (보안·신뢰 모델, 세션 프로토콜, 경로 선택, fwd, 탐색)
- [docs/control.md](docs/control.md): control socket 프로토콜 (CLI, 대시보드 같은 로컬 도구용)
- [docs/metrics.md](docs/metrics.md): 대시보드 출력 (`/metrics` 지표 목록과 의미, `/api/snapshot`, Prometheus 수집, 쿼리·경보 예시, `deploy/monitoring/`의 경보 규칙과 Grafana 대시보드)
- [docs/measurements.md](docs/measurements.md): 설계 근거가 된 PoC 실측 (연결 선택, DCUtR, fwd 처리량, NAT 유휴 만료). 측정 도구는 `poc/`
- [docs/road-not-taken.md](docs/road-not-taken.md): 검토했지만 채택하지 않았거나 미룬 선택지와 그 이유

## 제약 (v1)
- timeout 같은 튜닝 값은 설정 항목이 아니라 코드 상수
- symmetric NAT 노드와의 hole punching은 기대하지 않음. 그런 쌍은 `allow_fwd`가 필요함
- 오버레이가 IPv6 전용이라 IPv4 전용 앱은 TUN 경로로 쓸 수 없음
- macOS, Windows 클라이언트는 아직 없음
