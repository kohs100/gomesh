# 채택하지 않은 선택지

검토했지만 채택하지 않았거나 뒤로 미룬 설계 선택지와 그 이유를 기록함. 같은 제안이 다시 나왔을 때 판단 근거로 씀.
현재 설계는 [spec.md](spec.md), 실측 근거는 [measurements.md](measurements.md).

## 채택하지 않음

| 선택지 | 이유 | 관련 |
|---|---|---|
| registry를 메시 내부에서 전파 (gossip) | 네트워크 분할 시 split-brain 등으로 복잡해짐. 중앙 배포로 단순화 | spec §1.2 |
| registry에 관리자 서명 (ed25519, `trusted_keys`) | 소유 도메인의 HTTPS 인증서 검증으로 대체 | spec §1.2 |
| registry 캐시와 별도의 영속 high-water mark (캐시가 사라진 뒤의 롤백 방지) | 단순화 원칙에 비해 과함. 캐시 revision으로 충분 | 설계 리뷰 |
| registry에 릴레이 대역폭·세션 제한값 | 릴레이 로컬 구성에서 정하고 status로 조회. registry는 최소화 | spec §0, §1.4 |
| registry에 `min_version` 등 버전 정보 | registry 최소화. 프로토콜 ID 버전과 모르는 헤더 필드 무시로 충분 | spec §3 |
| 로컬 구성 태그를 추가로 광고 (`node.tags`) | 과한 설계라 취소. 신뢰 규칙(권한 판단에는 registry 태그만)까지 따라붙어 복잡해짐 | – |
| registry 변경을 범용 reconcile 구조로 처리 (상태 제약을 끊임없이 맞춤) | 구현·동시성 비용이 큼. "새 결정에만 적용" + revoke 예외 처리로 대체 | spec §1.3 |
| underlay deny 규칙 변경 시 기존 연결도 종료 | "새 결정에만 적용" 원칙 유지. 엄격한 차단이 필요해지면 재검토 | 설계 리뷰 |
| timeout 등을 설정 블록(`routing:`)으로 노출 | v1에서는 코드 상수. 설정 항목을 늘리지 않음 | 설계 리뷰, spec §4.2 |
| circuit v2를 relayed 데이터 경로로 사용 | 현재 libp2p dial 경로에서는 peer당 relayed 연결이 사실상 1개라 세션별 릴레이 선택 불가, shaping 없음, stock limit에 걸리면 연결 전체 reset | measurements 실측 1 |
| 같은 릴레이와 TCP·QUIC 연결을 동시에 유지 (NAT 뒤 노드의 관측 주소 확보용) | 공개 API로 불가 (첫 연결 반환 시 나머지 dial ctx가 취소됨). go-libp2p fork는 피함. 릴레이별 전송 방식 고정으로 대체 | measurements 실측 3.2 |
| 경계 너머 QUIC을 저대역폭(control) 세션에만 허용 | libp2p는 상대당 연결 하나에 세션을 얹으므로, QUIC 연결이 잡히면 이후 bulk 세션도 그 위로 올라감 | spec §4.3 |
| 경계 너머 대상은 처음부터 fwd 필요로 간주 | TCP DCUtR가 실측에서 25/25 성공해서 불필요 | measurements 실측 3 |
| 세션 migration (DCUtR 성공 후 진행 중 세션을 direct로 이전) | 복잡도 대비 이득이 작음. 세션은 수립된 경로에 고정 | spec §4.2 |
| TUN 기본 경로를 메시로 돌리는 L3 exit | 데몬 자신의 연결이 TUN으로 빨려 드는 라우팅 루프(fwmark는 CAP_NET_ADMIN 필요), IPv4 TUN, DNS 처리까지 범위가 커짐. 원격 SOCKS(`socks5-remote` + exit 서비스)로 대신함 | spec §0, §2.2 |
| exit 서비스의 목적지 ACL (사설망·loopback·메타데이터 주소 기본 거부, 포트 제한) | tailscale exit node처럼 출구 노드의 내부망 접근까지 허용하는 쪽으로 결정. 접근 제어는 inbound `services` 규칙으로 누가 쓰는지만 판단 | spec §2.2 |
| DNS 프론트엔드 대신 `/etc/hosts` 생성 | 핫 리로드가 반영되지 않음. DNS 구현 비용이 작아서 DNS로 감 | spec §2.2 |
| 탐색 bootstrap 규칙 (릴레이로 가는 경로는 탐색하지 않고 연결된 아무 릴레이를 거쳐 1단) | 릴레이끼리 일부 연결이 끊기면 2단 이상 떨어진 릴레이에 닿지 못함. 트리워킹은 이미 발견한 경로로만 질의해서 재귀가 생기지 않으므로 특별 규칙이 필요 없음 | spec §6.2 |
| 모든 릴레이에 병렬 status 질의 | 직접 닿지 않는 릴레이는 경로를 맞혀 봐야 함 (위 bootstrap). 트리워킹으로 대체 | spec §6.2 |
| fwd 단수 상한을 registry나 릴레이 설정에 둠 | 단수는 릴레이 자원과 무관함 (릴레이당 세션 비용은 같고, 대역폭·세션 수는 릴레이가 각자 제한). 비용은 세션을 연 쪽이 지므로 보내는 쪽 로컬 설정으로 둠 | spec §5.2 |
| 처음 만나는 peer에도 fwd 먼저, direct는 백그라운드 | 오래 가는 세션(bulk)이 느린 fwd 경로에 고정됨. 처음에는 DCUtR를 기다리고, 실패가 확인된 peer에만 fwd 먼저를 적용 | spec §4.2 |
| fwd 경유 펀칭용 주소를 status로 공개 | 메시 전체에 주소가 노출됨. 인증된 e2e 채널 안에서만 교환 | spec §4.5 |
| control socket을 listener의 일종으로 취급 | control socket은 관리 통로일 뿐. CLI 세션 정책은 `cli.policy`로 분리 | spec §1.4 |

## 미룸 (필요가 확인되면 추가)

| 선택지 | 미룬 이유 | 관련 |
|---|---|---|
| (릴레이, peer) 쌍 단위 fwd 다중화 | 세션 수립 지연은 줄지만 릴레이가 세션 단위 제한을 걸 수 없고 흐름 제어가 이중이 됨. 스트림 추상화로 나중에 교체 가능하게 해 둠 | spec §5.3 |
| 릴레이끼리 "붙어 있는 노드" 현황을 미리 퍼뜨림 | 필요할 때 묻는 병렬 탐색으로 충분. 일시적 현황이라 split-brain 문제는 없음 | spec §6.2 |
| registry에 릴레이 도달성 제약 기술 | status 기반 탐색과 후보 순차 시도로 대체 | spec §6.2 |
| symmetric NAT 판정 후 DCUtR 건너뛰기 (여러 릴레이의 관측 포트 비교) | 릴레이별 전송 방식 고정과 충돌해서 릴레이 3개 이상 필요. 실패해도 시간 손실뿐 | spec §4.3 |
| 릴레이가 1개뿐일 때 `AddrsFactory`로 다른 전송 방식 주소 추정 | 포트 보존 NAT에서만 맞음. 미검증 | spec §4.3 |
| IPv4 오버레이 주소 (`100.64.0.0/10` 등) | IPv4 전용 앱의 TUN 사용용. registry 변경이 필요 | spec §2.2 |
| macOS / Windows 클라이언트 | 후순위 | spec §0 |
