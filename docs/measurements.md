# gomesh PoC 실측 기록

설계 결정은 [spec.md](spec.md)에 있고, 이 문서는 그 근거가 된 실측 결과를 기록함. 측정 도구는 저장소의 `poc/`.
모든 실측은 2026-12-06, go-libp2p v0.52.0.

## 테스트 환경

실제 호스트 이름과 주소는 저장소 밖(`test_environment.md`, gitignore)에 둠. 이 문서에서는 역할 이름으로 씀.

| 역할 | 위치 | 사양 | 용도 |
|---|---|---|---|
| 로컬 | 기관망 내부 | x86_64, 공인 IPv4 (NAT 없음), IPv6 기본 경로 없음, firewalld | 클라이언트 |
| 내부 노드 | 기관망 내부 | x86_64, firewalld | 내부 노드 |
| 릴레이 A | 외부 VPS | Rocky 9 aarch64, 1:1 NAT, 4001 TCP/UDP 개방 | 릴레이 |
| 릴레이 B | 외부 VPS | Rocky 9.4 x86_64, NAT 없음, 4001 TCP/UDP 개방 | 릴레이 |
| 릴레이 C | 외부 VPS | Ubuntu 24.04 x86_64, NAT 없음, 4001 TCP/UDP 개방 | 릴레이 (기관망에서 닿지 않음, 실측 2) |
| NAT 노드 | 외부, NAT 뒤 | Synology DSM 7.1 x86_64 커널 4.4, 포트 보존형 NAT | NAT 뒤 노드 |

- **기관망 경계를 넘는 UDP(QUIC)는 고대역폭으로 쓰지 않음.** 경계를 넘는 QUIC은 연결/ping까지만 하고 처리량은 TCP로 측정함
  - 이유: 기관망이 경계를 넘는 UDP 트래픽에 패널티를 줌 (registry의 `udpwall` 규칙이 있는 이유와 같음)
  - TCP는 이 제한 대상이 아님. 기관망 안에서만 오가는 QUIC도 제한 대상이 아님

### PoC 도구 (`poc/`)
| 도구 | 용도 |
|---|---|
| `poc/main.go` | loopback 4노드 시나리오 (연결 선택, circuit v2 제약, fwd) |
| `poc/nettest` | 언더레이 TCP/QUIC 연결, RTT, 처리량 |
| `poc/hptest` | DCUtR 성공률. `relay` / `target <port> <relay>...` / `client <relay> <target> tcp\|quic [trials] [MiB]`. `HP_DDT`로 `DirectDialTimeout` 지정. quic 모드는 대용량 전송을 거부하며, `HP_ALLOW_QUIC_BULK=1`은 기관망 경계를 넘지 않는 경로에서만 사용 |
| `poc/fwdtest` | `/gomesh/fwd` 처리량, 릴레이 shaping, 다단 경로. `FWD_HOPS`(추가 릴레이), `FWD_KEY`(고정 identity) |
| `poc/natidle` | NAT/방화벽 TCP·UDP 유휴 만료 측정 (TCP keepalive 끔). `UDP_ASSURED=1`이면 양방향 |

## 실측 1: loopback PoC — 연결 선택과 circuit v2 제약 (`poc/main.go`)
구성: A(클라이언트), B(목적지), R1(stock limit 릴레이), R2(limit 해제 릴레이), 모두 loopback.

| 테스트 | 결과 |
|---|---|
| T1: R1 경유 연결이 있는 상태에서 R2 경유 `Connect` | 에러 없이 기존 R1 연결을 반환. 연결을 새로 주입하는 공개 API 없음 |
| T2: stock limit 릴레이로 1MiB | 약 96KiB 지점에서 **연결 전체 reset** |
| T3: 릴레이 연결 + `WithForceDirectDial`로 direct 추가, 연결 골라 `conn.NewStream()` + multistream select | 공존 가능, 원하는 연결에 스트림 배치 가능. `Limit=nil` 릴레이는 `limited=false`로 무제한 전송 |
| T4: 앱 레벨 중계 + e2e Noise | A↔B libp2p 연결 없이 세션별 릴레이 지정 가능, peer ID 인증 통과, 릴레이 shaping 정확 (4MiB/s 설정에서 8MiB 1.99s) |

코드 확인 사항
- `swarm.dialPeer` → `bestAcceptableConnToPeer`: 기존 연결이 있으면 반환. 유일한 예외는 `WithForceDirectDial`(기존이 릴레이 연결일 때만 direct dial 진행). 그래서 "릴레이 → direct 추가"는 되고 "릴레이 A → 릴레이 B 추가"는 안 됨
- swarm 내부는 peer당 연결 여러 개를 담을 수 있음 (`conns.m[p]`는 slice). 묶는 건 dial 경로뿐
- circuit v2 relay에는 대역폭 shaping이 없음 (`RelayLimit`은 시간/데이터량만)
- circuit v2도 릴레이 위에서 A↔B 보안 핸드셰이크를 하므로 릴레이에 페이로드가 노출되지 않음 (DERP와 같은 수준)

## 실측 2: 언더레이 연결과 도달성 (`poc/nettest`)

| 경로 | 연결 | RTT | 처리량 |
|---|---|---|---|
| 로컬 → 릴레이 A TCP | 33ms | 7–9ms | 201 Mbps (32MiB) |
| 로컬 → 릴레이 A QUIC | 22ms | 5ms | (측정함*) |
| 내부 노드 → 릴레이 A TCP | 37ms | 6ms | 239 Mbps (32MiB) |
| 내부 노드 → 릴레이 A QUIC | 18ms | 6ms | (측정함*) |
| 로컬 → 릴레이 B TCP | 421ms | 약 100ms | 70 Mbps (16MiB) |
| 로컬 → 릴레이 B QUIC | 202ms | 약 97ms | 연결/ping만 |
| 로컬, 내부 노드 → 릴레이 C TCP/QUIC | **timeout** | – | – |
| 릴레이 A, 릴레이 B, NAT 노드 → 릴레이 C TCP | OK | 110–142ms | – |

\* 경계 UDP 제약을 공유받기 전에 측정함 (32MiB × 2). 이후로는 하지 않음

- 릴레이 A에서 관측한 상대 주소가 기관망 공인 IP 그대로 → 기관망 쪽 NAT 없음
- **inbound**: 릴레이 A → 로컬:4001 TCP/QUIC 모두 timeout(DROP). 내부 노드 → 로컬:4001은 `no route to host`(호스트 firewalld REJECT). 두 내부 호스트 모두 firewalld active라 경계 방화벽과 호스트 방화벽을 분리하지 못함. 어쨌든 **내부 노드는 외부에서 dial할 수 없음**
- **릴레이 C 차단 범위**
  - 릴레이 C 호스팅 사업자의 AS 전체 차단은 아님: 같은 사업자의 speedtest 서버 7곳은 내부에서 TCP 443 모두 열림. 릴레이 C와 같은 /16의 다른 주소도 열림
  - 내부 → 릴레이 C는 다른 오버레이 VPN으로도 direct 연결이 안 되고 중계로만 됨. 릴레이 B는 direct
  - → **기관망이 릴레이 C의 IP를 TCP·UDP 모두 차단**했을 가능성이 높음 (IP 평판 기반 차단 등). 릴레이 C ufw 규칙은 sudo가 없어 확인하지 못함

## 실측 3: DCUtR hole punching (`poc/hptest`)

### 3.1 1차: 릴레이 A, NAT 뒤 대상 NAT 노드 (NAT 노드는 릴레이 A에 TCP로 연결)
| 경로 | 결과 | 성립 시간 | 처리량 (8MiB) |
|---|---|---|---|
| 로컬 → NAT 노드 TCP | 5/5 | 5.3s / 10.3s | 215–513 Mbps |
| 내부 노드 → NAT 노드 TCP | 5/5 | 5.3s / 10.3s | 205–476 Mbps |
| 로컬 → NAT 노드 QUIC (NAT 노드를 QUIC으로 연결, 연결/ping만) | 5/5 | 0.1–5.3s | – |

- 대조: 릴레이 A에서 NAT 노드로 punch 없이 dial → timeout (NAT 노드는 실제 NAT 뒤)
- 양쪽 로그 모두 Outbound → TCP simultaneous open이 실제로 일어남
- 5초 단위 지연 원인 (소스 확인): punch를 시작하는 쪽이 먼저 상대 공인 주소로 direct dial을 시도하는데, 내부 노드는 inbound가 DROP이라 타임아웃까지 기다림. 첫 punch 라운드가 실패하면 한 라운드가 더 붙음
- `observedaddrs.ActivationThresh`(기본 4)를 1로 낮춰야 NAT 뒤 노드의 공인 주소가 활성화됨. 관측자는 IPv4는 IP, IPv6는 /56 단위로 셈 (`getObserver`)

### 3.2 전송 방식별 관측 주소
- NAT 노드를 TCP로만 릴레이에 붙이면 관측 주소는 `tcp/4101` 하나뿐이고 **QUIC punch 0/3 실패**
- 같은 릴레이에 TCP·QUIC 연결 두 개를 유지하려는 시도: `NoDelayDialRanker`로 두 주소를 동시에 dial해도 QUIC 하나만 남음
  - 원인 (소스 확인): 주소별 dial이 요청 ctx를 쓰는데 `dialPeer`가 첫 연결로 반환하면서 `defer cancel()`로 그 ctx를 취소 → 핸드셰이크 중이던 TCP dial이 끊김 (`swarm_dial.go:257`, `dial_worker.go:273,298`)
  - dial worker 자체는 동시에 완료된 연결을 모두 `addConn`함 → 우연히 동시에 끝날 때만 둘 다 남음
- reservation은 peer 단위(릴레이당 1슬롯)이고 전송 방식별 개념이 없음

### 3.3 2차: 릴레이별 전송 방식 고정 (NAT 노드 → 릴레이 B TCP, 릴레이 C QUIC)
- 관측 주소 `<NAT 공인 IP>/tcp/4101`, `/udp/4101/quic-v1` **둘 다 확보**
- 관측 주소는 identify 후 몇 초 뒤에 활성화됨 (시작 5초 시점 출력에서는 아직 없었음)

| client → NAT 노드 | 경유 릴레이 | 전송 방식 | DDT 기본 | DDT 1.5s | 처리량 (8MiB) |
|---|---|---|---|---|---|
| 로컬 | 릴레이 B | TCP | 5/5, 약 6.0s | 5/5, 약 2.6s | 232–570 Mbps |
| 로컬 | 릴레이 B | QUIC (연결/ping만) | 5/5, 약 6.0s | 5/5, 약 2.5s | – |
| 내부 노드 | 릴레이 B | TCP | – | 5/5, 약 2.6s | 168–506 Mbps |
| 릴레이 A (1:1 NAT + 보안 규칙) | 릴레이 B | TCP | 5/5, 0.7–1.8s | – | 461–555 Mbps |
| 릴레이 A | 릴레이 C | QUIC | 5/5, 약 1.9s | – | 234–278 Mbps |

- 외부끼리는 기본값에서도 빠름: 릴레이 A의 공인 주소는 관측 주소라 광고가 늦어 사전 direct dial을 건너뛰는 것으로 보임
- 1차 + 2차 합계: 기관망 → NAT 노드 **TCP 25/25, QUIC(ping만) 10/10**
- 한계: NAT 노드는 포트 보존형 NAT라 유리한 조건. symmetric NAT는 미검증

## 실측 4: 기관망 내부 ↔ 내부 (로컬 → 내부 노드, 신호 교환은 릴레이 A)

| 전송 방식 | 결과 | 성립 시간 | 처리량 (32MiB) |
|---|---|---|---|
| TCP | 5/5 | 약 0.25s | 약 935 Mbps (회선 속도) |
| QUIC | 6/6 | 약 1.75s | 약 932 Mbps (기관망 안에서만 오가는 경로라 측정함) |

- 대조: punch 없이 dial하면 TCP `no route to host`(REJECT), QUIC timeout → 실제 punch
- TCP가 빠른 이유: 사전 direct dial이 REJECT로 즉시 실패. QUIC은 DROP이라 `DirectDialTimeout`(1.5s)을 기다림
- 방화벽에 구멍을 뚫지 않고도 내부끼리 direct 연결됨

## 실측 5: `/gomesh/fwd` (로컬 → 릴레이 A → NAT 노드, TCP, e2e Noise, `poc/fwdtest`)

| 릴레이 제한 | 처리량 | 세션 수립 |
|---|---|---|
| 없음 | 342–368 Mbps (32MiB × 3) | 14–18ms (빈 세션 20회 중앙값 14ms) |
| 20 Mbps | 20.0 Mbps (16MiB × 2) | 14–17ms |
| 100 Mbps | 99.5–99.8 Mbps (64MiB × 2) | 15–19ms |

- 릴레이 token bucket 제한은 정확함
- 무제한 약 350 Mbps는 릴레이 A(ARM VM)의 이중 암호화 CPU 비용으로 추정 (같은 구간 direct TCP는 400–500 Mbps)
- 세션 수립은 경로 RTT의 1.5–2배 수준
- 헤더는 uvarint 길이 + 바이트로 정확히 읽음 (bufio 과다 읽기 문제 회피)

### 5b. 다단 fwd `로컬 -TCP- 릴레이 A -QUIC- 릴레이 C -QUIC- NAT 노드`
- 기관망에서 릴레이 C로는 직접 닿지 않지만, 릴레이 A를 거쳐 릴레이 C에만 붙어 있는 NAT 노드까지 도달 → **도달성 연결 확인**
- 구간별 전송 방식이 릴레이 로그로 확인됨 (TCP → QUIC → QUIC). `src`가 끝까지 원래 클라이언트로 전달되고 e2e Noise 성공
- 대조: 릴레이 A 한 단계로만 보내면 실패 (NAT 노드는 릴레이 A에 붙어 있지 않음)
- 세션 수립 304ms (20회 모두 304–305ms. 릴레이 A↔릴레이 C, 릴레이 C↔NAT 노드 RTT 각각 약 140ms), 처리량 60–84 Mbps (32MiB × 3)
- 실험 중 발견: 두 번째 릴레이가 첫 릴레이를 릴레이로 인식하지 못하면 `src`를 첫 릴레이 ID로 덮어써서 e2e Noise가 실패함 (보안 규칙대로 동작). 구현에서는 릴레이 집합을 registry `relay.enabled`로 판단

## 실측 6: NAT/방화벽 유휴 만료 (`poc/natidle`, 서버 릴레이 B / 릴레이 A)

| | 기관망 방화벽 (로컬) | NAT 노드 가정용 NAT |
|---|---|---|
| UDP | **약 18초** (18s 유지, 19s부터 만료) | 약 28–31초 |
| TCP | **20–30분 사이** (1200s 유지, 1800s 만료) | 30분 이상 |

- UDP는 단방향(한 번 보내고 대기)과 양방향(응답을 받은 뒤 대기) 결과가 같음
- 로컬 호스트 conntrack은 `nf_conntrack_udp_timeout=30`이라, 18초는 기관망 방화벽 값
- libp2p 기본값: QUIC `KeepAlivePeriod` 15초, yamux keepalive 30초
