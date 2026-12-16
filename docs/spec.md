# gomesh 사양 (go-libp2p 기반 메시 네트워크)

이 문서는 설계와 결정 사항만 다룸. 근거가 된 실측은 [measurements.md](measurements.md) 참고.
`[실측 N]` 표기는 measurements.md의 해당 절을 가리킴. 검토했지만 채택하지 않은 선택지는 [road-not-taken.md](road-not-taken.md).

## 0. 범위와 원칙
- 지원 플랫폼: **Linux amd64/arm64 우선** (Synology DSM 7.1, 커널 4.4 포함 동작 확인). macOS, Windows 클라이언트는 후순위
- 오버레이 목적지는 메시 노드의 localhost 서비스. 메시 밖 주소는 **exit 서비스를 연 노드를 지정한 `socks5-remote` listener로만** 나감 (2.2). TUN 기본 경로를 메시로 돌리는 L3 exit은 범위 밖
- **registry는 최소한의 정보만** 담음. 노드가 스스로 정할 수 있거나 런타임에 알 수 있는 것은 넣지 않음 (릴레이 제한값, 버전 정보 등)
- **앞질러 만드는 기능은 넣지 않음.** 가장 단순한 형태로 시작하고, 필요가 확인되면 확장함. timeout 같은 튜닝 값은 v1에서 설정 항목이 아니라 코드 상수로 둠
- go-libp2p v0.52.0 기준 (PoC에서 확인한 동작에 의존하는 부분이 있으므로 버전 고정)
- 핵심 위험은 연결 가능성보다 **connection, reservation, stream, session, 인증된 identity의 수명과 소유 관계를 혼동하는 것**. 각 개념을 별도 상태로 관리함

## 1. 설정

### 1.1 registry (공유, 신뢰)
- 클러스터를 구성하는 노드 정보. 전 노드가 같은 yaml을 공유
- 노드별: alias, libp2p peer ID, 오버레이 IPv6, 태그, (공개 노드라면) endpoints, (릴레이라면) `relay.enabled`
- underlay 규칙: 기관망 경계를 UDP로 넘을 때 패널티가 걸리는 문제를 피하기 위한 용도만 지원
  - 형태: `local_tags` + 상대 주소 CIDR 조건 → `deny_transports: [quic]`
  - 평가: 매칭되는 모든 규칙의 deny를 합집합으로 적용
  - 상대 주소 = dial하려는 multiaddr의 IP (DNS multiaddr이면 해석 후의 실제 IP), inbound는 관측된 remote IP. outbound와 inbound에 일관되게 적용
  - fwd에서는 각 구간의 출발 노드가 자기 규칙을 적용 (5.2)
- relay_policy: fwd 경로에 쓸 수 있는 릴레이를 class(태그 AND 조건)로 제약. 예: 과금되는 VPS 릴레이는 bulk에서 제외

```yaml
version: 1
revision: 42
network:
  name: private-mesh
  ipv6_prefix: 'fd00:1234:5678::/64'
  domain: mesh            # alias 도메인: <alias>.mesh
nodes:
  lab-01:
    peer_id: '<actual peer ID>'
    ipv6: 'fd00:1234:5678::10'
    tags: [lab, storage, unmetered, udpwall]
  home-01:
    peer_id: '<actual peer ID>'
    ipv6: 'fd00:1234:5678::2'
    tags: [home, unmetered]
  relay-01:
    peer_id: '<actual peer ID>'
    ipv6: 'fd00:1234:5678::3'
    tags: [public, metered]
    endpoints:
      - /ip4/203.0.113.10/tcp/4001
    relay:
      enabled: true
  relay-02:
    peer_id: '<actual peer ID>'
    ipv6: 'fd00:1234:5678::4'
    tags: [public, unmetered]
    endpoints:
      - /ip4/198.51.100.10/tcp/4001
      - /ip4/198.51.100.10/udp/4001/quic-v1
    relay:
      enabled: true

underlay:
  defaults:
    transports: [tcp, quic]
  ip_sets:                      # 이름 붙인 CIDR 목록 (이름은 alias와 같은 규칙, 빈 목록 불가). 기관의 AS 대역, LAN 전체 등
    campus: ['10.10.0.0/16', '10.20.0.0/16']
    lan: ['192.168.0.0/16', 'fc00::/7']
  rules:
    - name: udpwall-boundary
      match:
        local_tags: [udpwall]
        remote_ip_not_in: [campus, lan, '203.0.113.0/24']   # 항목마다 CIDR 또는 ip_sets 이름. 정의되지 않은 이름이면 registry 거부
      deny_transports: [quic]

relay_policy:
  classes:
    control:
      allowed_tags: [public]
    bulk:
      allowed_tags: [public, unmetered]   # AND 조건
# direct-only class는 없음: listener에 allow_fwd가 없으면 기본이 direct-only
```

### 1.2 registry 배포와 신뢰
- **중앙 배포만** (HTTPS URL 또는 파일). 메시 내부 전파는 하지 않음 (네트워크 분할 시 split-brain 회피)
- 신뢰 근거: **HTTPS 인증서 검증** (소유 도메인, 시스템 Root CA). 별도 서명 없음
  - TLS 검증을 끄는 옵션은 두지 않음. `http://` source는 거부
  - 파일 source는 로컬 관리자가 배치한 것으로 보고 신뢰
- **신뢰 모델**: 중앙 배포 서버와 로컬 캐시를 신뢰함. HTTPS는 받아오는 시점의 서버를 인증하고, revision은 이미 본 revision으로의 롤백을 막음. 전역 최신성이나 배포 서버가 침해된 경우의 무결성은 보장하지 않음
- **봉인된 registry (선택)**: registry에는 공인 엔드포인트와 태그가 들어 있어, 공개 URL에 두기 싫으면 `gomesh seal-registry <registry.yaml> <out>`으로 봉인해 게시할 수 있음
  - registry에 있는 모든 노드의 ed25519 identity 키를 수신자로 age 암호화 (ssh-ed25519 수신자, X25519로 변환). 노드는 자기 identity 키로 열고, 캐시에는 평문을 저장
  - 받은 파일이 age 형식이면 열고, 아니면 평문 registry로 처리. 평문 HTTPS registry는 그대로 지원
  - registry에서 빠진 노드는 다음 revision부터 열지 못함. 공개 파일에서 알 수 있는 것은 수신자 수와 수신자 키의 짧은 지문뿐
  - 봉인은 게시자를 인증하지 않음 (수신자 공개키는 peer ID에서 누구나 얻음). 게시 권한은 평문과 같이 source에 쓸 수 있는 쪽
- revision 처리

| 수신한 registry | 처리 |
|---|---|
| revision < 현재 | 거부 |
| revision = 현재, 내용 동일 | 무시 (no-op) |
| revision = 현재, 내용 다름 | **충돌로 기록하고 거부** |
| revision > 현재 | 적용 |

- 마지막으로 검증된 registry를 로컬에 캐시. 기록은 임시 파일 + rename으로 원자적 교체. 기동 시 캐시도 같은 검증을 거침
- source에 접근할 수 없으면 캐시로 기동. "캐시로 기동했는지"와 "마지막으로 성공한 fetch 시각"을 status에 노출
- 캐시가 사라진 뒤의 롤백 방지(별도 영속 high-water mark)는 하지 않음

### 1.3 registry 핫 리로드와 revoke
- 원칙: **새 결정에만 적용**. 범용 reconcile 구조는 만들지 않음
- 파싱 결과를 불변 스냅샷으로 만들어 `atomic.Pointer[Registry]`로 교체
- 스냅샷을 읽는 시점

| 판단 | 시점 |
|---|---|
| 연결 허용 (ConnectionGater) | 연결 인증 시 |
| inbound ACL | 세션 admission 시 (1.3 revoke 규칙 참고) |
| listener / relay 정책 | 경로 선택 시 |
| DNS 응답 | 질의 시 |
| 기존 세션 | 재평가하지 않음 (identity revoke만 예외) |

- 태그나 ACL 변경은 기존 세션을 유지함
- **revoke** (노드 삭제 / peer_id 변경)
  - `ClosePeer`만으로는 부족함: fwd 세션은 목적지와 libp2p 연결이 없기 때문
  - 모든 노드가 **인증된 peer 기준 활성 세션 색인**을 유지함

    ```go
    type Session struct {
        SourcePeer peer.ID   // 인증된 상대 (목적지 입장) 또는 자신 (출발지 입장)
        TargetPeer peer.ID
        Path       []peer.ID // fwd 경로상의 릴레이
        Close      func() error
    }
    ```

  - revoke 시: gater 차단 → `ClosePeer` → 색인에서 해당 peer가 source / target / path에 있는 세션을 모두 종료. 릴레이도 자기가 중계 중인 fwd 중 해당 peer가 낀 것을 종료
  - **admission 경쟁 방지**: 세션 등록(색인 추가)과 스냅샷 교체 + revoke 처리를 같은 락 아래에서 수행. 등록 시점에 **최신 스냅샷**으로 membership을 다시 확인하므로, 낡은 스냅샷으로 경로를 고른 세션도 revoke된 peer와는 등록되지 않음
  - 보장 범위: 새 registry를 받은 각 노드에서의 즉시 revoke. 네트워크 분할 중 전 노드의 동시 revoke는 보장하지 않음
- 릴레이 집합 변경 → reservation / 연결 매니저에 통지
- 자기 항목은 키의 peer ID로 찾음. 그 peer ID가 빠진 revision, 자기 ipv6가 바뀐 revision → 리로드 거부, 재시작 필요 로그. 자기 alias 변경은 그대로 따라감

### 1.4 로컬 구성
다른 노드가 알 필요 없는 정보: 프론트엔드, inbound 접근 제어, 서비스, (릴레이라면) 릴레이 제한.

```yaml
# 경로(이 파일 경로 포함)의 ~/는 gomesh를 실행하는 유저의 홈($HOME)으로 풂. ~user는 미지원. registry source가 URL이면 그대로
node:
  private_key: ~/.config/gomesh/identity.key   # 자기 alias·오버레이 주소는 registry에서 이 키의 peer ID로 찾음 (로컬에 alias 없음)

registry:
  source: https://example.com/registry.yaml
  cache: ~/.config/gomesh/registry.cache.yaml

control:
  socket: /var/lib/gomesh/control.sock   # CLI ↔ 데몬 관리 통로 (dial/rsh 세션 요청, status 등). 모드 0660
  group: gomesh                      # 소켓 소유 그룹. 생략하면 gomesh

cli:
  policy:                            # CLI pipe 프론트엔드(gomesh dial / rsh) 세션의 경로 정책. listener policy와 같은 구조
    allow_fwd: bulk

forwarding:
  max_relay_hops: 3                  # 이 노드가 여는 fwd 경로의 릴레이 수 상한 = 탐색 깊이 (5.2, 6.2). 생략하면 3, 범위 1–8

listeners:
  - name: local-socks
    type: socks5
    listen: '127.0.0.1:1080'
    policy:
      allow_fwd: bulk          # direct 실패 시 bulk class 릴레이로 fwd 허용
      bandwidth: unlimited
  - name: restricted-socks
    type: socks5
    listen: '0.0.0.0:1081'
    auth: {type: userpass, credentials_file: ~/.config/gomesh/users}   # 파일 모드 0600
    policy:
      # allow_fwd 없음 → direct(DCUtR 포함)만 허용
      bandwidth: 10Mbps
      max_sessions: 32
  - name: garage-rpc
    type: tcp
    listen: '127.0.0.1:3901'
    target:
      peer: home-01
      port: 3901
    # policy 생략 → direct만 허용
  - name: via-oci
    type: socks5-remote         # 모든 CONNECT를 target 노드의 exit 서비스로 보냄 (2.2)
    listen: '127.0.0.1:1082'
    target: {peer: oci, service: internet}
    policy: {allow_fwd: bulk}
  - name: mesh-dns
    type: dns
    listen: '127.0.0.1:1053'   # 5353은 mDNS와 충돌하므로 쓰지 않음

# 수신 측 접근 제어. 기본 deny-all. 매칭되는 규칙이 하나라도 있으면 허용
inbound:
  - name: garage
    proto: tcp
    ports: ['3900-3910']
    from_peers: [home-01]
  - name: everything-from-lab
    proto: [tcp, udp]
    ports: ['0-65535']          # allow-all
    from_tags: [lab]
  - name: borg
    services: [borg]
    from_tags: [lab]
  - name: exit-for-lab
    services: [internet]        # exit 서비스는 services 규칙으로만 허용. 같은 포트의 포트 규칙으로는 안 됨
    from_tags: [lab]
  # status 서비스는 기본으로 registry 멤버 전체에 허용됨. 제한하려면 규칙으로 덮어씀
  # - name: status
  #   services: [status]
  #   from_tags: [lab]
  - name: metrics
    services: [metrics]         # 내장 metrics 서비스. status와 달리 규칙이 있어야 열림
    from_tags: [lab]

services:
  - name: borg
    type: subprocess
    command: [/usr/bin/borg, serve, --restrict-to-repository, /backup/repo]
  - name: internet
    type: exit                 # 이 노드를 출구로 씀. command 없음. 기본은 인터넷만 (2.2)
    # allow_local: true        # 이 호스트 자신(루프백, 자기 주소, 링크 로컬·메타데이터)도 허용
    # allow_private: true      # 이 호스트가 속한 사설망(RFC 1918, CGNAT, ULA)도 허용

# 릴레이 노드에서만 의미 있음. 다른 노드는 status 서비스로 조회
relay_service:
  limits:
    bandwidth: 20Mbps        # 릴레이 전체 합산
    per_session_bandwidth: 5Mbps
    max_sessions: 64
```

- 대역폭·세션 제한의 정의 (listener와 `relay_service` 공통)
  - `bandwidth`, `max_sessions`: **해당 listener(또는 릴레이) 전체 합산**
  - 대역폭은 **방향별** 제한이고 **payload 바이트** 기준 (프로토콜 오버헤드 제외). application 레벨 token bucket이므로 물리 회선 사용량의 엄밀한 제한은 아님
- `from_tags`, `from_peers`는 **인증된 peer ID**와 registry 태그로 판단

## 2. 오버레이 주소와 프론트엔드

### 2.1 주소
- 목적지 표기는 두 가지
  - 오버레이 IPv6: `[fd00:1234:5678::2]:3901` → home-01의 localhost:3901
  - alias 도메인: `home-01.mesh:3901` → 동일
- 목적지 쪽에서 실제로 연결하는 대상은 항상 그 노드의 localhost (`127.0.0.1` / `::1`)
- **대역의 첫 주소 `<prefix>::`는 예약** (registry 검증에서 거부): 모든 노드의 TUN 인터페이스 주소. root가 프로비저닝할 때는 그 노드의 오버레이 주소를 모르므로 공통 주소를 씀
  - subnet-router anycast 주소와 겹치지만 문제없음: `/128`로 붙이므로 IPv6 forwarding 호스트에서도 커널이 anycast 항목을 만들지 않고(실측), 이 주소는 호스트 밖으로 나가지 않음 (TUN 패킷은 데몬이 세션으로 바꾸고, 목적지는 자기 localhost로 연결)
- 그 외 목적지로 SOCKS5 요청이 오면 reply `0x02 (not allowed by ruleset)`
- **자기 자신이 목적지인 세션**도 지원 (TUN에서 자기 주소로 가는 연결 등): 프로세스 안의 소켓 쌍으로 목적지 쪽 세션 처리를 그대로 탐. 포트 접속은 **클라이언트가 이 호스트에 있는 frontend**(TUN, loopback SOCKS, tcp listener, CLI)에서 온 경우에만 inbound 규칙 없이 허용(localhost로 어차피 닿음). 랜 주소에 연 SOCKS listener처럼 다른 기기의 클라이언트를 받는 frontend에서는 규칙이 있어야 함. 서비스는 데몬 유저로 명령을 실행하므로 항상 규칙을 적용

### 2.2 프론트엔드
속성(정책)을 달리해서 여러 개를 열 수 있음. 예: 대역폭 제한된 공개 SOCKS5, 제한 없는 localhost SOCKS5, direct만 쓰는 RPC 포워딩.

1. **CLI pipe** (`gomesh dial` / `gomesh rsh`)
   - stdin/stdout 기반 RPC용 (borg serve 등)
   - CLI는 기본적으로 libp2p host를 띄우지 않고 **데몬 control socket을 경유** (identity 공유 문제 회피). control socket은 관리 통로일 뿐이고, CLI 세션의 경로 정책은 `cli.policy`
   - control socket 접근 = 파일 권한 (모드 0660, 그룹 gomesh). 그룹 멤버는 모두 같은 권한. 프로토콜은 [control.md](control.md)
   - **stdout은 데이터 전용**, 로그와 오류는 stderr
   - `gomesh dial <peer> <service>`: stdin/stdout을 원격 서비스에 연결
   - `gomesh rsh --service <svc> <host> [ignored args...]`: ssh 호환. 첫 비옵션 인자를 host로 쓰고 나머지(원격 명령)는 무시. ssh 옵션 형태의 인자(`-o ...` 등)는 무시
     ```sh
     export BORG_RSH="gomesh rsh --service borg"
     export BORG_REPO="ssh://lab-01/backup/repo"
     ```
   - 종료: 정상 EOF면 exit 0, 세션 reset·거부·경로 실패면 0이 아닌 코드 (원인별 코드 구분)
   - **`--nodaemon <config.yaml>`** (`dial`, `rsh`): 데몬 없이 CLI 프로세스 안에서 노드를 띄워 세션 하나를 열고, 세션이 끝나면 종료. 데몬을 둘 수 없는 호스트(DSM 등)의 borg용
     - **outbound 전용 노드**: 세션·fwd 프로토콜 처리기를 등록하지 않고(들어오는 세션은 모두 실패), registry가 릴레이로 지정해도 릴레이 서비스를 열지 않음. 구성의 `inbound`, `services`, `listeners`는 무시. 경로 정책은 `cli.policy`
     - 종료 코드는 데몬 경유와 같음. `control.socket`은 필요 없음 (데몬만 요구)
     - 세션을 열기 전에 데몬이 백그라운드에서 갖춰 두는 상태를 기다림: 목적지에 registry endpoint가 있으면 먼저 그냥 dial. 아니면(또는 실패하면) registry의 릴레이 연결(최대 10초. DCUtR과 fwd 모두 연결된 릴레이에서 시작함. 이 호스트에서 경로가 없는 릴레이는 기다리지 않음), hole punching 준비(최대 10초. libp2p는 identify로 공인 주소를 알아야 켬. 릴레이에 붙은 전송 방식마다 공인 관측 주소가 생길 때까지 기다림: QUIC 주소만 있는 상태로 시작하면 QUIC이 막힌 상대(기관망 노드)는 다이얼할 주소가 없어 펀칭이 한쪽에서만 일어나 실패), 그다음 데몬의 업그레이드와 같은 순서(dial·DCUtR, fwd 경유 펀칭)를 동기로 시도. 열린 세션은 경로를 옮기지 않으므로 오래 가는 borg 세션이 fwd로 시작하지 않게 하려는 것. 모두 실패하면 `cli.policy`대로 fwd로 열거나 실패
     - 그래서 시작이 데몬 경유보다 느림 (NAT 뒤 목적지면 수 초에서 수십 초). 한 번 열어 오래 쓰는 borg에는 문제없음
   - **같은 identity로 두 프로세스 금지**: `serve`와 `--nodaemon` 모두 키 파일에 `flock`을 걸고, 이미 잡혀 있으면 기동 실패. 같은 호스트만 검사함. 다른 호스트에서 같은 키를 쓰는 것은 검사하지 않음(운영 규칙: 키는 호스트마다 따로)
   - 서버 측 `services.<name>`이 세션마다 subprocess를 띄워 stdio를 연결. 명령은 서버 구성에 고정
     - 클라이언트 stdin EOF → subprocess stdin close (half-close 전달)
     - subprocess stdout EOF → 세션 쓰기 방향 close
     - 세션 reset 또는 revoke → SIGTERM, 유예 후 SIGKILL. 프로세스 그룹 단위로 회수해서 orphan을 남기지 않음
     - subprocess stderr는 서버 로그로 보냄 (세션으로 전달하지 않음)
2. **SOCKS5**: CONNECT + UDP ASSOCIATE
   - username/password는 평문이므로, 공개 listener는 신뢰된 네트워크나 별도 암호화 경로로 접근을 제한함. credential 파일은 0600, 인증 실패는 출발 IP별 rate limit
   - **UDP ASSOCIATE** (RFC 1928은 데이터그램마다 목적지를 지정함)
3. **원격 SOCKS5** (`type: socks5-remote`, `target: {peer, service}`): `ssh -D`와 같은 용도
   - CONNECT의 목적지(이름 또는 IP)를 해석하지 않고 그대로 target 노드의 **exit 서비스**로 보냄. 이름 해석은 출구 노드가 함 (socks5h 방식, DNS가 로컬로 새지 않음)
   - 출구 노드(`services`에 `type: exit`)는 받은 host:port로 **자기 네트워크에서** TCP 연결. 누가 쓸 수 있는지는 inbound `services` 규칙으로 정하고, **어디로 갈 수 있는지는 exit 서비스의 목적지 규칙**으로 정함
     - **기본은 인터넷만** (tailscale의 `autogroup:internet`과 같은 범위). 이름은 출구에서 풀고, 다이얼러가 실제로 연결하려는 IP마다 검사함 (DNS로 우회 불가)
     - `allow_local: true`: 출구 호스트 자신. 루프백, `0.0.0.0/8`과 미지정 주소(::), 호스트에 붙은 모든 주소(공인 IP 포함: 0.0.0.0에 바인드한 서비스에 닿으므로), 링크 로컬(169.254.0.0/16, fe80::/10. 클라우드 메타데이터 169.254.169.254 포함)
     - `allow_private: true`: 출구 호스트가 속한 사설망. RFC 1918, 100.64.0.0/10(CGNAT, tailscale 등), IPv6 ULA(fc00::/7. AWS의 IPv6 메타데이터 fd00:ec2::254도 여기)
     - 항상 거부: 메시 오버레이 대역(출구 노드의 TUN을 거쳐 그 노드 이름으로 세션이 열리게 되므로), 멀티캐스트, 브로드캐스트
     - well-known NAT64 주소(64:ff9b::/96)는 안에 든 IPv4로 판단
     - 기본값에서는 exit을 허용해도 출구 노드의 localhost 포트가 열리지 않으므로, 그 노드의 포트 규칙이 그대로 의미를 가짐. `allow_local`을 켜면 그 peer에게 출구 노드의 모든 TCP 포트를 여는 것과 같음
     - 포트 규칙은 exit 요청을 허용하지 않음 (요청에 포트가 있어도). 자기 자신에 대한 포트 무조건 허용(2.1)도 exit에는 적용 안 됨
     - 출구 노드의 IP로 나가므로 남용 시 책임은 그 노드 소유자에게 있음. 허용 대상을 좁게 둘 것
   - 오류: 거부(inbound 규칙 또는 목적지 규칙)·서비스 없음 → reply `0x02`, 연결 거부 → `0x05`, 이름 해석·도달 실패 → `0x04`
   - TCP CONNECT만 지원. UDP ASSOCIATE는 `0x07`(command not supported). 인증 규칙은 socks5와 같음 (loopback이 아니면 인증 필수)

     ```
     SOCKS5 UDP association
       ├── home-01  → UDP 스트림 #1 (direct)
       ├── lab-02   → UDP 스트림 #2 (fwd via R1)
       └── relay-01 → UDP 스트림 #3 (direct)
     ```

     - association 안에서 **목적지 peer별로 스트림을 하나씩** 만들고 재사용. 각 스트림은 처음 고른 경로에 고정
     - SOCKS5 제어 TCP 연결이 끊기면 association의 모든 스트림과 UDP 소켓을 닫음
     - 클라이언트 UDP 송신자가 그 association 소속인지 검증 (ASSOCIATE 요청 시 주소와 제어 연결의 출발 IP 기준)
     - 데이터그램마다 목적지 주소·포트를 검증하고, 수신 측도 포트별 inbound ACL을 적용
     - 응답은 원래 출발 주소(오버레이 IPv6:port)를 SOCKS5 UDP 헤더로 복원해서 돌려줌
     - `FRAG != 0`인 데이터그램은 폐기
     - association 수, association당 스트림 수에 상한과 idle timeout
     - v1 제약: 신뢰성 있는 스트림 위로 UDP를 보내므로 원래 UDP의 손실·순서 특성이 보존되지 않음. 재전송과 head-of-line blocking이 생길 수 있음
3. **TCP 포워딩** (`type: tcp`, 고정 target)
4. **TUN** (`type: tun`, `device: <이름>`): 오버레이 주소로 가는 호스트 전체의 TCP/UDP 트래픽
   - 장치는 root가 프로비저닝함: 영속 TUN을 **데몬 유저 소유**로 만들고(`ip tuntap add ... user gomesh`), 주소 `<prefix>::/128`, 라우트 `<prefix>::/64`. 데몬은 capability 없이 붙고, 다른 유저는 처리기를 붙일 수 없음. 사용 자체는 호스트 전체 (tailscale과 같음)
   - 데몬 안의 사용자 공간 TCP/IP 스택(tun2socks core, gVisor)이 종단함. TCP 연결 하나, UDP 흐름(출발 주소·포트 ↔ 목적지 주소·포트) 하나가 각각 세션 하나. 정책·대역폭·세션 수 제한은 다른 listener와 같음
   - UDP 흐름에는 목적지 포트에서 온 데이터그램만 돌려줌 (connected socket 의미)
   - TCP는 세션을 먼저 열고 나서 handshake를 끝냄 (TCP forwarder만 gVisor로 직접 구성). 세션을 열 수 없으면(거부, 경로 없음, 세션 수 초과, 미등록 주소) SYN에 RST로 답해서 클라이언트는 연결 거부로 봄. 세션을 여는 동안 재전송된 SYN은 무시
   - **이 호스트가 보낸 흐름만 받음**: 출발 주소가 호스트에 붙은 주소가 아니면 버림 (TCP는 응답 없이). 오버레이 라우트는 호스트 전체에 걸리므로, IPv6 forwarding을 켠 호스트에서는 다른 기기의 패킷도 장치로 들어와 이 노드의 신원으로 세션을 열 수 있기 때문
   - 장치가 사라지면(삭제, root 유닛의 재생성) listener가 오류로 끝나서 데몬이 종료됨. 서비스 관리자가 재시작해 새 장치에 붙음
   - 기동 시 장치에 registry 대역의 `::`가 없으면 실패 (다른 대역으로 프로비저닝한 장치를 잡아냄). 노드당 하나
5. **DNS** (`type: dns`): `.mesh` 전용 권한 응답 서버 (TUN 사용 시 이름 해석용)
   - 등록된 alias의 AAAA → 오버레이 IPv6. 등록된 alias의 다른 타입 → NODATA
   - `.mesh` 아래 미등록 이름 → NXDOMAIN
   - `.mesh` 밖의 질의 → REFUSED (재귀 질의 없음)
   - registry 스냅샷을 질의 시점에 읽으므로 핫 리로드가 자동 반영
   - OS 연동은 운영 설정 (예: systemd-resolved `resolvectl dns gomesh0 127.0.0.1:1053`, `resolvectl domain gomesh0 '~mesh'`)
   - 제약: 오버레이가 IPv6 전용이라 IPv4 전용 앱은 TUN 경로로 사용 불가

## 3. 세션 프로토콜
- **세션** = 프론트엔드 요청 1건 (SOCKS5 CONNECT, tcp listener accept, `gomesh dial` 각 1건. UDP ASSOCIATE는 목적지 peer별 스트림 1개씩)
- 세션 수립 시점에 정책으로 경로를 정하고(4장), 세션은 그 경로에 고정됨

| ID | 방향 | 용도 |
|---|---|---|
| `/gomesh/tcp/1` | 클라이언트 → 목적지 | 목적지 localhost:port로 TCP 중계 |
| `/gomesh/udp/1` | 클라이언트 → 목적지 | UDP (목적지 peer 하나에 고정된 스트림) |
| `/gomesh/service/1` | 클라이언트 → 목적지 | 이름 있는 서비스 (subprocess stdio, 또는 exit: 목적지 host:port로 TCP) |
| `/gomesh/status/1` | 아무 노드 → 아무 노드 | 노드 상태 조회 (6장) |
| `/gomesh/fwd/1` | 클라이언트/릴레이 → 릴레이 | 애플리케이션 레벨 중계 요청 (5장) |
| `/gomesh/fwd-in/1` | 릴레이 → 목적지 | 릴레이가 목적지로 전달 |

- 요청 헤더: length-prefixed (uvarint 길이 + 본문). **최대 헤더 크기 4KiB**, 초과 시 reset. 필드: target port 또는 service name. exit 서비스는 service name + `host` + port (host와 port는 함께 있거나 함께 없어야 하고, exit 서비스 여부와 맞지 않으면 `NO_SUCH_SERVICE`)
- 헤더는 정확한 길이만큼만 읽음 (bufio로 읽고 원본 스트림을 넘기면 버퍼에 먹힌 바이트가 유실됨)
- fwd 경로에서는 libp2p 프로토콜 협상이 구간마다 따로 일어나므로, **e2e 채널 안의 첫 헤더로 세션 종류(tcp / udp / service / status)를 지정**함
- UDP 프레임: `[len u16 BE][port u16 BE][payload]`
  - `len` = payload 길이 (port 필드 제외). 최대 payload 65507바이트
  - port는 송신 시 목적지 포트, 수신(응답) 시 출발 포트
  - 잘못된 프레임(길이 초과, 잘린 프레임)이면 스트림 reset
- 응답 코드
  - 세션: `OK` / `DENIED`(inbound ACL) / `NO_SUCH_SERVICE` / `CONNECT_REFUSED` / `HOST_UNREACHABLE`(exit: 이름 해석·도달 실패)
  - fwd 경로: `TARGET_NOT_CONNECTED` / `NEXT_HOP_NOT_CONNECTED` / `RELAY_OVERLOADED` / `RELAY_POLICY_DENIED` / `NO_ROUTE` / `HANDSHAKE_TIMEOUT`
  - 중간 릴레이의 경로 설정 결과와 목적지의 세션 admission 결과는 별개. **세션 성공은 목적지의 인증, ACL, 서비스 연결이 끝난 뒤에만 반환**
- **목적지의 세션 admission 순서** (direct와 fwd 공통)
  1. 헤더 수신 및 크기 검증
  2. (fwd) e2e Noise handshake 완료. `fwd-in`을 보낸 직접 상대가 registry 릴레이인지 확인
  3. (fwd) **인증된 remote peer ID == 헤더의 `src`** 확인
  4. **최신 스냅샷** 기준 registry membership과 inbound ACL 검사 (인증된 peer ID로)
  5. 세션 색인 등록 (1.3 락 아래) → localhost 연결, subprocess 실행, 또는 (exit) host:port 연결
- 스트림 추상화: 단순 `io.ReadWriteCloser`로는 부족함. direct 스트림과 fwd e2e 채널이 같은 의미론을 제공해야 함
  - `Read`, `Write`, `CloseWrite`(half-close), `Close`, `Reset`(abort), `SetDeadline`
  - fwd e2e 채널의 `CloseWrite`는 Noise 출력 flush 후 하위 스트림의 `CloseWrite`로 전달
- **버전 호환**: 프로토콜 ID의 버전(`/1`)으로 구분하고, 헤더의 모르는 필드는 무시. registry에 버전 정보는 두지 않음

## 4. 경로 선택

### 4.1 데이터 평면과 시그널링 분리
- **circuit v2**: stock limit(2분 / 128KiB) 그대로, **DCUtR 시그널링 전용**
- **relayed 데이터는 전부 `/gomesh/fwd`** (5장)
- 이유 [실측 1]: 현재 libp2p dial 경로에서는 peer당 relayed 연결이 사실상 1개라 세션별 릴레이 선택이 불가능, circuit v2 relay에는 대역폭 shaping이 없음, stock limit에 걸리면 relayed 연결 전체가 reset됨

### 4.2 세션 수립 알고리즘
1. 목적지와 **direct 연결**이 있으면 그 연결에 `conn.NewStream()` + multistream 협상 (`host.NewStream()`은 연결을 임의로 고르므로 쓰지 않음)
   - direct 판별은 **circuit 경유 여부**로 함 (multiaddr에 `p2p-circuit`가 있거나 `Transport().Proxy()`). `Limited` 플래그로 판별하지 않음: limit 없는 circuit 연결도 `limited=false`임 [실측 1]
   - direct 연결이 여러 개면 QUIC 우선 (underlay가 허용하는 경우)
2. 없으면 direct dial (registry endpoints + identify로 알게 된 주소, underlay 규칙 적용)
   - 실패 시 circuit v2 시그널링 연결을 만들고 DCUtR. grace 5초 대기
   - **같은 목적지에 대한 동시 direct dial / DCUtR 시도는 peer별 singleflight로 합침**. 최종 fwd 대체 여부는 각 요청의 정책으로 따로 판단
   - 실패한 peer는 기억해 두고, 30초 동안은 동기 시도를 다시 하지 않음 (direct 연결이 생기면 지움)
3. 여전히 direct가 없을 때
   - 정책에 `allow_fwd`가 없으면 (기본) → 실패 (SOCKS reply `0x04 Host unreachable`, `gomesh dial`은 exit code)
   - `allow_fwd: <class>`가 있으면 → class를 만족하는 릴레이 경로로 fwd. 경로는 탐색 결과(6.2)로 정하고, 우선순위는 릴레이 status의 여유 대역폭 등
   - 즉 **fwd는 프론트엔드 정책(listener, `cli`) 단위 opt-in**, 처음 만나는 peer에는 DCUtR 성립을 먼저 시도함
   - fwd를 허용하는 세션은 **direct 시도가 이미 실패한 peer면 기다리지 않고 바로 fwd**로 감. direct 재시도(dial, DCUtR, fwd 경유 펀칭)는 30초 주기로 백그라운드에서 함. 새 세션마다 dial·DCUtR grace만큼 늦어지지 않게 하기 위함
   - 동기 시도가 방금 실패해 fwd로 열었을 때도 백그라운드에서 **fwd 경유 펀칭**(4.5)을 시도함. 성공하면 이후 세션은 direct
4. 세션은 수립된 경로에 고정. 이후 DCUtR나 펀칭이 성공해도 이전(migration)하지 않음
- 시간 상수 (코드 상수, v1에서는 설정 항목 아님): `DirectDialTimeout` 1.5초 (DCUtR 내부), DCUtR grace 5초, **세션 수립 전체 deadline 12초**, direct 재시도 주기 30초, 백그라운드 펀칭 20초. DCUtR의 `DirectDialTimeout`과 세션 전체 deadline은 별개

### 4.3 DCUtR 설정
- 기관망 경계를 넘는 경우에도 **TCP DCUtR 강제가 기본** (경계 QUIC 금지 유지). 기관망 ↔ NAT 뒤 외부 노드 TCP punch 25/25 성공 [실측 3]. 단, 테스트한 NAT 조합에 한한 결과임
- `holepunch.DirectDialTimeout(1500ms)`: 기본값(10s)에서는 성립까지 5–10초, 1.5초로 하면 약 2.5초 [실측 3]
- `observedaddrs.ActivationThresh = 1` (기본 4): 소규모 메시에서는 관측자가 릴레이뿐이라 기본값으로는 NAT 뒤 노드의 공인 주소가 활성화되지 않음
  - 기본값이 4인 이유는 (1) 검증되지 않은 관측 주소로 인한 주소 오염 방지, (2) NAT 매핑 유형 확인
  - (1)은 ConnectionGater가 registry 멤버만 허용하므로 크게 줄어들지만 사라지지는 않음. 침해된 멤버가 잘못된 주소를 알려 불필요한 dial이나 가용성 저하를 일으킬 수 있음. **peer ID 인증과 주소 신뢰는 별개**로 봄
  - (2)는 남음: symmetric NAT 노드도 주소를 광고하고, punch가 실패한 뒤 fwd로 넘어감 (시간 손실만)
- **NAT 뒤 노드의 릴레이 연결 전송 방식**: 관측 주소는 릴레이와 연결한 전송 방식으로만 얻고, 현재 libp2p dial 경로로는 같은 릴레이와 TCP·QUIC 연결을 동시에 유지할 수 없음 (프로토콜 자체의 제약은 아님) [실측 3]
  - 연결 가능한 릴레이가 2개 이상이면 **TCP 릴레이 하나, QUIC 릴레이 하나 이상으로 나눠 붙음** → 두 관측 주소 모두 확보
  - TCP 릴레이 선택: 이미 TCP로 붙어 있는 릴레이가 있으면 그대로 유지. 없으면 **underlay 규칙상 TCP로 dial할 수 있고 이 호스트에서 경로가 있는** 릴레이 중 연결·TCP 재시도 대기 중이 아닌 것. 아직 연결 안 된 릴레이를 먼저 고름. 규칙으로 막힌 릴레이를 TCP 릴레이로 고르면 실제로 붙는 릴레이가 모두 QUIC이 되어 TCP 관측 주소가 생기지 않고, 경계 너머 펀칭(DCUtR, fwd 경유 모두)이 불가능해짐 (e2e에서 확인)
    - 경로 확인: UDP `connect`로 라우팅만 조회 (패킷 없음). IPv6가 없는 호스트에서 IPv6 전용 릴레이를 고르면 실패한 뒤 역할이 이미 QUIC으로 붙은 릴레이로 넘어가 TCP 연결이 끝내 생기지 않았음 (DSM ↔ aws-jp에서 확인)
    - 역할을 받은 릴레이가 QUIC으로만 붙어 있으면 그 연결을 끊고 TCP로 다시 붙음 (swarm은 피어당 연결을 하나만 유지). 연결에 열린 스트림이 없을 때만 하고, reservation은 바로 다시 잡음. TCP가 실패하면 그 릴레이는 TCP 역할에서 최대 10분 제외
    - 연결할 때는 gater가 그 dial 동안 선호 전송 방식 주소만 허용 (`underlay.Gater.Only`). swarm은 피어스토어의 주소를 모두 dial하고 identify가 넣은 QUIC 주소를 먼저 고르므로, 주소 목록만 넘겨서는 재연결이 TCP로 가지 않음
  - 릴레이가 1개뿐이면 TCP (기관망 노드와의 punch에 TCP가 필수)
- symmetric NAT 상대: 기관망 노드(stateful 방화벽, 사실상 포트까지 보는 필터링)와는 punch 불가로 간주. symmetric ↔ symmetric도 불가. 이런 쌍은 `allow_fwd` 필요
  - libp2p DCUtR는 포트 예측을 하지 않음

### 4.4 연결 유지
- **connection과 reservation은 별개 상태로 관리**
  - fwd에 필요한 것은 릴레이와 목적지 사이의 **사용 가능한 연결**
  - reservation은 DCUtR용 (circuit 시그널링 연결을 받을 수 있게 함)
  - 연결 재수립, reservation 갱신, backoff, 연결 보호를 각각 관리
- 일반 노드: 모든 relay 노드에 **연결 + reservation 상시 유지**. 닿지 않는 릴레이는 backoff하며 계속 재시도
- 릴레이끼리: **연결만 상시 유지** (reservation 없음). 다단 fwd와 탐색의 전제. underlay 규칙이 허용하면 QUIC 우선
- 상시 연결은 connmgr `Protect`로 보호 (connection manager가 임의로 정리하지 않도록)
- 릴레이가 아닌 노드끼리는 상시 연결하지 않음. 활성 세션이 없는 direct 연결은 idle timeout 후 정리
- keepalive [실측 6]
  - **QUIC keepalive 10초** (libp2p 기본 15초. 기관망 방화벽 UDP 유휴 만료가 약 18초라 여유 확보). `quicreuse` 설정으로 조정
  - TCP는 yamux keepalive 기본 30초 유지 (기관망 TCP 유휴 만료 20–30분)
- 노드마다 닿는 릴레이가 다를 수 있음 (예: 기관망에서 특정 릴레이 IP 차단) [실측 2]. 릴레이끼리의 완전 연결은 운영 목표이지 보장된 불변조건이 아님. 부분 장애를 정상 상태로 취급

### 4.5 fwd 경유 홀펀칭
- DCUtR는 circuit v2 연결로 시그널링하므로 **두 노드가 같은 릴레이에 붙어 있어야** 함. 공통 릴레이가 없는 쌍(예: `A–r1`, `r2–B`)은 fwd로만 이어짐
- 그런 쌍도 fwd 경로가 있으면 **열린 fwd e2e 채널을 시그널링 통로로** 펀칭할 수 있음. DCUtR와 같은 교환을 e2e 채널 안에서 함 (세션 종류 `/gomesh/punch/1`, fwd 채널 안에서만 받음)
  ```
  A → B  connect {A의 공인 주소}       A는 타이머 시작
  B → A  connect {B의 공인 주소}       A: rtt = 경과 시간
  A → B  sync                          B는 즉시 dial, A는 rtt/2 뒤 dial
  ```
  - 양쪽 모두 simultaneous connect로 dial (A는 server, B는 client 역할. DCUtR와 같음). TCP 동시 개방에서 보안 핸드셰이크의 시작 측을 정하기 위함
  - 한 채널에서 최대 2회 시도
- 주소: 자기 listen 주소와 관측 주소 중 공인 주소(circuit 제외), 최대 16개. **인증된 e2e 채널 안에서만** 오가고 status로 공개하지 않음
- underlay 규칙은 양쪽이 각자의 dial·accept에 그대로 적용함 (기관망 경계 너머 QUIC 금지 유지 → 경계 너머는 TCP로만 성립)
- 시그널링 경로는 relay_policy의 `control` class (status 질의와 같음)
- 응답 측 동시 처리 4개 상한. 넘치면 거부
- 결과는 metrics의 `fwd_punch_success` / `fwd_punch_failure`

## 5. 애플리케이션 레벨 중계 (`/gomesh/fwd`)

### 5.1 동작
```
 A ── /gomesh/fwd {target, src, hops[]} ──> R ── /gomesh/fwd-in {src} ──> B
 A <═══════════════ e2e Noise XX (A↔B, peer ID 상호 인증) ═══════════════> B
 R은 두 스트림을 양방향으로 이어붙이며 token bucket으로 shaping
```
- R은 이미 연결을 유지 중인 peer에게만 전달 (`WithNoDial`. 일반 노드는 4.4에 따라 릴레이에 상시 연결되어 있음)
- **인증**
  - 송신 측: `SecureOutbound(expectedPeer)`가 상대 static key와 기대한 target peer ID의 일치를 검증함 (불일치면 handshake 실패)
  - 수신 측: 3장의 admission 순서를 따름. `src`는 인증 전까지 주장일 뿐이며, ACL은 **인증된 peer ID**로 판단
  - `fwd-in`은 registry 릴레이에게서 온 것만 받음
- e2e Noise로 릴레이는 페이로드를 볼 수 없음 (통신 쌍 메타데이터는 보임). circuit v2와 같은 수준
- fwd가 circuit v2 대비 추가하는 것: 세션별 릴레이 선택, 릴레이 측 shaping, 다단 경로
- 대역폭·세션 제한은 릴레이 로컬 구성(`relay_service.limits`)으로 릴레이가 직접 강제
- 릴레이 측 자원 제한 (코드 상수 또는 `relay_service.limits`)
  - 최대 헤더 크기 4KiB (3장)
  - 다음 구간 스트림 오픈 deadline, e2e handshake deadline (목적지 측)
  - 최대 대기(pending) 세션 수, 출발 peer별 동시 세션 수
  - fwd 세션 idle timeout: 길게 잡음 (borg처럼 오래 유휴인 서비스와 호환)
  - libp2p Resource Manager의 연결·스트림·메모리 제한 설정
- 비용: 이중 암호화(구간 + e2e) CPU, 세션당 수립 지연(스트림 오픈 + Noise XX ≈ 경로 RTT 1.5–2배) [실측 5]
- **fwd 목적지가 릴레이 자신이면** 그 릴레이가 직접 세션을 처리함 (status 질의 등)
- 재시도: 경로 설정 단계(handshake 전)의 실패는 다음 후보 경로로 재시도. **목적지에서 서비스 실행이 시작된 뒤에는 자동 재시도하지 않음**

### 5.2 다단 릴레이 (릴레이 수는 보내는 쪽이 정함)
- 릴레이는 `hops`에서 다음 단계를 꺼내 `/gomesh/fwd`로 넘기고, 비어 있으면 목적지로 `/gomesh/fwd-in`
- `src`: 클라이언트에게서 직접 받은 첫 릴레이는 헤더 값을 무시하고 실제 상대 peer ID로 채움. registry의 `relay.enabled` 노드에게서 받은 경우에만 헤더 값을 전달. 거짓이어도 목적지의 e2e 검증(3장 admission 3단계)에서 걸림 [실측 5b]
- 다음 단계는 registry의 relay 노드만 허용 (릴레이가 일반 노드에게 새로 dial하지 않음)
- 루프 방지: 경로 안에 같은 peer가 두 번 나오면 거부 (자기 자신 포함)
- **경로 길이는 보내는 쪽 로컬 설정** `forwarding.max_relay_hops` (기본 3). 릴레이와 목적지는 프로토콜 상한(릴레이 8개)으로 깨진 요청만 거름
  - 단수는 릴레이 자원과 무관함: 릴레이 하나가 세션 하나에 쓰는 자원(스트림 두 개를 잇고 바이트를 넘김)은 경로 길이와 상관없고, 대역폭·세션 수·출발 peer별 세션 수는 각 릴레이가 자기 한도로 막음
  - 단수 제한이 막던 다른 것들도 이미 막혀 있음: 루프는 중복 peer 거부, 긴 헤더는 4KiB 상한, 긴 경로가 대기 슬롯을 오래 잡는 것은 세션 수립 deadline(12초)
  - 단수의 비용(지연, 처리량, 끊길 확률)은 세션을 연 쪽이 짐. 그래서 registry나 릴레이 설정이 아니라 보내는 쪽이 정하고, 노드마다 달라도 됨
- **구간마다 전송 방식이 독립적**: 각 구간의 출발 노드가 자기 underlay 규칙으로 정함. 예: `A -TCP(udpwall)- R1 -QUIC- R2 -QUIC- B` [실측 5b]
- `allow_fwd` class는 경로상의 **모든 릴레이**가 만족해야 함. 각 릴레이는 자기 제한을 각자 적용
- 얻는 것: 공통으로 닿는 릴레이가 없는 쌍의 도달성, 첫 구간 이후 QUIC 사용, 장거리 구간을 릴레이 사이 회선에 맡김
- 비용: 지연은 구간 RTT의 합, 처리량은 가장 약한 구간이 결정, 중간 구간이 끊기면 세션도 끊김

### 5.3 세션당 fwd 스트림 1개 (v1)
- 물리 연결은 구간당 1개(libp2p 연결 위 yamux 스트림)이므로 세션당 비용은 수립 지연뿐
- (릴레이, peer) 쌍 단위로 묶어 내부 다중화하면 수립 지연은 줄지만, 릴레이가 세션 단위 제한을 걸 수 없고 흐름 제어가 이중이 됨
- 경로 선택 결과를 3장의 스트림 추상화로 감싸서, 나중에 다중화로 바꿔도 상위 코드는 그대로 둠

## 6. 노드 상태 조회와 탐색

### 6.1 status 서비스
- **모든 노드가 제공** (`/gomesh/status/1`, fwd 경로에서는 e2e 채널 안의 세션 종류 `status`)
  - **경로 탐색(6.2)과 버전 확인에 필요한 것만** 담음: 빌드 버전(VCS revision), 현재 연결(상대, direct/circuit, 전송 방식, 연결 시각), reservation 현황, 홉 수별 열린 세션 수, registry revision, 캐시 기동 여부, 마지막 registry fetch 성공 시각
  - 릴레이 추가: `relay_service.limits`와 현재 사용량(세션 수, 방향별 전달 바이트)
- 조회는 일반 세션과 같은 경로(direct, fwd, 다단 fwd)로 감. 조회 전용 경로 없음
- 권한: 기본은 registry 멤버 전체 허용(탐색이 모든 노드에서 돌아야 하므로). inbound ACL `services: [status]`로 제한 가능
- 요청 rate와 응답 크기에 상한

### 6.1.1 metrics 서비스
- **대시보드용**. status와 분리한 이유:
  - 권한: 호스트 정보와 "누가 누구와 통신하는지"는 소유 노드에게만 보여야 함. status는 탐색 때문에 멤버 전체에 열려 있어야 함
  - 비용: 탐색은 세션 수립 경로에 있음. 큰 응답이나 수집 작업이 끼면 fwd 세션 수립이 느려짐
  - 호환: status는 버전이 다른 노드끼리 파싱하는 프로토콜이라 자주 바꾸지 않음. metrics는 대시보드만 읽으므로 항목이 자주 늘어도 됨
- 내장 서비스 `metrics` (`/gomesh/service/1` 위의 서비스 이름). 구성의 서비스 이름으로 `status`, `metrics`는 쓸 수 없음
- 권한: **inbound 규칙에 `services: [metrics]`가 있어야** 허용 (기본 거부). 자기 노드는 control socket으로 항상 조회
- 내용: 서비스별 상태, 이 노드를 거쳐 가는 세션 목록(최대 256), 경로 종류별 누적 세션 수, DCUtR·fwd 경유 펀칭 성공·실패, 데몬 CPU 시간·Go 메모리, 호스트 정보
- 호스트 정보는 데몬이 15초마다 백그라운드로 수집해 두고, 요청에는 마지막 값을 돌려줌 (속도 값은 직전 15초 평균). Linux에서 권한 없는 계정으로 읽히는 것만:
  - `/proc`: CPU 사용률·load·모델, 메모리·스왑, OOM kill, 가동 시간, NIC 바이트·에러·드롭, 디스크 I/O
  - `/proc/self/mountinfo` + statfs: 디스크 파일시스템 용량 (장치당 한 번, 하위 디렉터리 bind mount 제외, 네트워크 파일시스템 제외, 최대 64개)
  - `/proc/mdstat`: md RAID 상태, degraded 여부, 재구성 진행률
  - ZFS 모듈이 있으면 1분마다 `zpool list -Hp`와 `zpool status -p`(텍스트 파싱. JSON 출력은 OpenZFS 2.3부터): 풀별 health, 용량, 단편화, scrub·resilver 상태, 장치 트리와 장치별 에러 수, 데이터 에러 요약. `zpool`이 없으면 kstat의 풀 상태만
  - 읽지 못한 항목은 `errors`에 남김
- `--nodaemon`(outbound 전용)은 수집하지 않음. Linux가 아닌 OS는 호스트 이름·OS·CPU 개수만

### 6.2 탐색 (릴레이 트리워킹)
- **직접 연결된 릴레이에서 시작해, status 응답에 나온 연결을 따라 넓혀 가는 너비 우선 탐색**
  - 1단계: direct 연결된 릴레이들에 병렬 질의
  - d+1단계: d단계 릴레이가 direct로 붙어 있다고 보고한 릴레이 중 처음 보는 것. **그것을 보고한 릴레이까지의 경로를 거쳐** fwd로 질의함 (보고한 릴레이가 여럿이면 차례로 시도). 연결돼 있다고 들은 경로로만 묻으므로 헛시도가 없음
  - 단계마다, 목적지와 direct로 연결된 릴레이가 있으면 그 릴레이까지의 경로를 후보로 냄 (여유 대역폭 순). 후보를 모두 시도해도 안 될 때만 다음 단계로 넓힘 → 가까운 경로가 있으면 일찍 끝남
  - 깊이 상한은 `forwarding.max_relay_hops`. 그보다 먼 릴레이는 경로에 쓸 수 없으므로 묻지 않음
  - 릴레이끼리 일부 연결이 끊겨도 다른 릴레이를 거쳐 닿음 (예: `A–r1–r2–r3–B`에서 r1–r3이 끊긴 경우 3단 경로)
- **재귀 방지**: 탐색용 질의는 이미 발견한 경로로만 보내고 경로 탐색을 다시 부르지 않음. 그래서 릴레이가 목적지인 경우(status 질의 등)도 특별 규칙 없이 같은 탐색으로 처리함
- 릴레이 여부는 registry의 `relay.enabled`로만 판단. 탐색은 registry 릴레이로만 넓혀 가므로, 일반 노드가 status에서 무엇을 주장해도 탐색과 경로에 끼어들 수 없음
- 질의: relay_policy의 `control` class, 단계별 deadline(1.2초 × 깊이), 동시성 상한 8
- 단계별 결과는 15초 TTL로 캐시하고 registry가 바뀌면 버림. **힌트로만 취급**: 실제 스트림 개설이 실패하면 다음 후보를 시도
- 탐색으로 안 되면(질의가 거부된 경우 등) 연결된 릴레이 1단, 연결된 릴레이 + 아무 릴레이 2단을 차례로 시도. 성공한 경로는 캐시
- 비용: 2단 이상 경로가 필요하면 단계마다 왕복이 하나씩 늘어남
- `gomesh status --all`: 각 노드까지 경로를 정해 모든 노드에 병렬 질의 → 전체 연결 구조와 현황 출력
- 보류 (필요하면 추가): 릴레이끼리 "붙어 있는 노드" 현황을 미리 퍼뜨려 탐색 지연을 없애는 방식. 설정이 아닌 일시적 현황이라 split-brain 문제는 없음

## 7. 운영 / CLI
- `gomesh keygen`: identity 키 생성 + peer ID 출력
- `gomesh status [<alias>]`: 자기 노드(또는 지정한 노드)의 status
- `gomesh status --all`: 전체 연결 구조와 노드별 현황
- `gomesh metrics [<alias>|--all]`: metrics 서비스 조회 (6.1.1)
- `gomesh registry [--json]`: 데몬이 쓰고 있는 registry 평문과 fetch 상태(마지막 성공·시도, 실패 이유). 봉인된 source의 내용을 확인하는 통로
- `gomesh dial`, `gomesh rsh`: 2.2 참고
- 메트릭(`gomesh metrics`): 경로 종류별 세션 수(릴레이 수별: direct / fwd 1단 / 2단 / …), DCUtR 성공·실패, fwd 경유 펀칭 성공·실패, 호스트 정보. 릴레이 사용량은 status

## 8. 구현 순서 (v1)
세션·경로 추상화를 먼저 안정화하고 프론트엔드를 그 위에 얹음. revoke의 핵심 자료구조(세션 색인, admission 락)는 초기 단계에서 구현함.

1. identity, registry(로드, 캐시, 스냅샷, revision 처리), ConnectionGater, direct TCP / service 세션, CLI(`dial` / `rsh` / control socket)
2. 세션 수명 관리(세션 색인, 스트림 추상화), inbound ACL, admission, revoke 동기화
3. 연결 매니저(연결·reservation 분리, `Protect`), DCUtR, keepalive, singleflight, 세션 수립 deadline
4. fwd (한 단계 → 두 단계), e2e Noise, shaping, timeout, 오류 코드
5. status, 릴레이 트리워킹 탐색, TTL 캐시, 대체 경로 시도, fwd 경유 펀칭
6. SOCKS5 (CONNECT, UDP ASSOCIATE), TCP 포워딩, DNS
7. 핫 리로드 통합, 메트릭, 장애 복구와 운영 테스트
- 이후: macOS / Windows 클라이언트

## 9. 남은 검증 항목
- symmetric NAT 상대의 실제 동작 (테스트 노드 없음, 현재는 가정)
- fwd 경유 펀칭의 NAT 조합별 성공률 (기관망 ↔ 포트 보존 NAT 한 쌍만 확인)
- 여러 흐름이 동시에 있을 때의 shaping 정확도 (PoC는 단일 흐름 위주)
- fwd 처리량 저하의 원인 (이중 암호화 CPU 비용은 추정. CPU profiling으로 확인 필요)
- QUIC keepalive 10초에서 기관망 장시간 유지
- 실제 borg가 넘기는 ssh 옵션·인자 형태와 `gomesh rsh` 파서의 호환성
- `resolvectl`의 별도 포트 지정과 loopback DNS / TUN 연동
