# control socket 프로토콜

데몬(`gomesh serve`)이 같은 호스트의 CLI와 도구에 여는 관리 통로. `gomesh status`, `metrics`, `registry`, `dial`, `rsh`(`--nodaemon` 없이)가 이것을 씀. 대시보드처럼 데몬에 붙는 별도 프로그램도 이 프로토콜을 따르면 됨.

## 1. 소켓

- Unix stream 소켓. 경로는 로컬 구성 `control.socket`. CLI는 환경 변수 `GOMESH_CONTROL_SOCKET`으로 바꿀 수 있음 (기본 `/var/lib/gomesh/control.sock`)
- 권한은 파일 권한뿐: 모드 0660, 그룹 `control.group`(기본 `gomesh`). 그룹 멤버는 모두 같은 권한이고 요청 종류별 구분은 없음
  - 그룹 멤버는 이 노드의 이름으로 세션을 열 수 있음 (inbound 규칙은 상대 노드가 이 노드를 보고 판단함)
  - registry 요청은 평문 registry를 돌려줌. 같은 내용이 데몬 계정 소유의 캐시 파일에도 평문으로 있음
- 한 소켓 경로에 데몬은 하나: `<socket>.lock`을 flock으로 잡음. 남은 소켓 파일은 응답이 없을 때만 지우고 새로 만듦
- 연결마다 따로 처리하므로 여러 클라이언트가 동시에 붙을 수 있음 (예: borg가 dial 세션을 쥐고 있는 동안 다른 연결로 status 조회). 동시 연결 수 제한은 없음
- 한 연결에는 요청 하나. 응답을 보내면(서비스 세션은 세션이 끝나면) 데몬이 연결을 닫음. 요청을 더 보내려면 새로 연결함

## 2. 프레이밍

- **헤더**: 길이(unsigned varint, protobuf/Go `binary.Uvarint`와 같음) + JSON 바이트. 최대 4096바이트
- 클라이언트는 연결 직후 요청 헤더 하나를 보냄. 13초 안에 오지 않으면 데몬이 닫음
- 응답 형식은 요청 종류마다 다름 (아래). registry·status·metrics 응답은 헤더가 아니라 **JSON 텍스트 하나**(끝에 줄바꿈)이고 그 뒤 연결이 닫힘. 그래서 4 KiB 제한이 없음 (CLI는 32 MiB까지 읽음)

## 3. 요청

```json
{"registry": false, "status": false, "metrics": false, "all": false, "alias": "", "service": ""}
```

없는 필드는 false나 빈 문자열과 같음. 데몬은 아래 순서로 첫째로 맞는 것을 처리함.

| 조건 | 종류 |
|---|---|
| `registry: true` | 3.1 registry |
| `status: true` | 3.2 status, `metrics: true`도 있으면 metrics |
| 그 밖 | 3.3 서비스 세션 (`alias`, `service` 필수) |

### 3.1 registry

데몬이 지금 쓰고 있는 registry와 fetch 상태. source가 봉인돼 있어도 데몬이 푼 평문을 돌려줌.

요청: `{"registry": true}`

응답:

```json
{
  "self": "oci",
  "revision": 5,
  "source": "https://gomesh.ster.email/registry.yaml",
  "started_from_cache": false,
  "last_success": "2026-12-16T15:40:02.1+09:00",
  "last_attempt": "2026-12-16T15:40:02.1+09:00",
  "last_error": "",
  "document": "version: 1\nrevision: 5\n..."
}
```

- `self`: registry에서 이 노드의 alias (peer ID로 찾음)
- `last_success`: 마지막으로 fetch에 성공한 시각. 같은 revision을 다시 받은 경우도 포함
- `last_attempt`, `last_error`: 마지막 시도와 그 실패 이유. 성공했으면 `last_error`는 빠짐. 받은 registry가 거부된 경우(revision 역행, 같은 revision인데 내용이 다름, 자기 주소 변경 등)도 실패로 기록됨
- `document`: 받아들인 registry 원문(평문 YAML). 캐시 파일과 같은 내용

CLI: `gomesh registry`는 fetch 상태를 `#` 주석으로 앞에 붙인 YAML을, `gomesh registry --json`은 위 JSON을 출력함.

### 3.2 status / metrics

요청:

```json
{"status": true, "alias": "hetzner"}
{"status": true, "metrics": true, "all": true}
```

- `alias`가 비었거나 자기 alias면 자기 노드. 그 밖에는 메시를 거쳐 그 노드의 status(또는 metrics) 서비스에 물음
  - 경로는 일반 세션과 같고(direct, fwd, 다단 fwd) relay_policy의 `control` class를 씀
  - 상대의 inbound 규칙이 적용됨: status는 기본 허용, metrics는 `services: [metrics]` 규칙이 있어야 함 (spec 6.1, 6.1.1)
  - 자기 노드는 메시를 거치지 않으므로 규칙과 관계없이 답함
- `all: true`면 `alias`는 무시하고 registry의 모든 노드에 물음 (동시 8개)
- 데몬은 요청 전체에 55초를 씀

응답:

```json
{"nodes": {"hetzner": {...}}, "failures": {"dsm": "PATH_FAILED: ..."}}
```

- `nodes`: 물은 alias를 키로 한 status 또는 metrics. 키는 응답한 노드가 주장하는 이름이 아니라 물은 alias
- `failures`: 답을 못 받은 노드와 이유. 이유는 3.3의 실패 코드 형식(`DENIED`, `PATH_FAILED: ...` 등). 모두 성공했으면 빠짐
- status와 metrics의 필드는 spec 6.1, 6.1.1 참고. 버전이 다른 노드가 섞이면 필드가 없거나 더 있을 수 있으므로 모르는 필드는 무시해야 함

CLI: `gomesh status [<alias>|--all]`, `gomesh metrics [<alias>|--all]`. `--all`이 아닐 때 `failures`가 있으면 종료 코드 1.

### 3.3 서비스 세션 (dial)

`alias` 노드의 서비스 `service`로 세션을 열고, 이 연결을 그 세션의 바이트 스트림으로 씀. `gomesh dial <peer> <service>`, `gomesh rsh --service <service> <host>`가 이것을 씀.

요청: `{"alias": "camel-hdd0", "service": "borg"}`

응답 헤더(2장의 헤더 형식): `{"code": "OK"}` 또는 `{"code": "...", "message": "..."}`

| code | 뜻 | CLI 종료 코드 |
|---|---|---|
| `OK` | 세션이 열림. 스트림 시작 | |
| `BAD_REQUEST` | `alias`나 `service`가 비었음 | 1 |
| `PATH_FAILED` | 경로 실패 (direct 실패, fwd 경로 없음, 모르는 alias 등). `message`에 이유 | 2 |
| `DENIED` | 상대 inbound 규칙이 거부 | 3 |
| `NO_SUCH_SERVICE` | 상대에 그런 서비스 없음 | 4 |
| `CONNECT_REFUSED` | 상대가 서비스 백엔드를 시작하지 못함 | 4 |

- 세션의 경로 정책은 로컬 구성 `cli.policy` (프론트엔드의 `policy`와 같은 형식)
- 세션 수립에 최대 12초. 그 뒤로는 시간 제한 없음

`OK` 뒤의 스트림:

- **클라이언트 → 데몬**: 바이트 그대로. 클라이언트가 쓰기 방향을 닫으면(`shutdown(SHUT_WR)`) 세션의 쓰기 방향도 닫힘
- **데몬 → 클라이언트**: 청크 단위
  - 청크: 길이(2바이트 big-endian, 1–32768) + 그만큼의 데이터
  - 끝: 길이 0(`00 00`) 다음 1바이트. `00` = 상대가 정상적으로 닫음(EOF), `01` = 세션이 reset됨 (CLI 종료 코드 5)
  - 끝 표시 없이 연결이 끊기면 데몬이 중간에 종료된 것

예: 응답 `hi` 후 정상 종료 = `00 02 68 69 00 00 00`

TCP 포트로 가는 세션과 UDP는 control socket으로 열 수 없음. 그것은 프론트엔드(listener)의 일.

## 4. 호환

- 요청에 모르는 필드가 있으면 무시함. 그래서 새 요청 종류를 모르는 옛 데몬은 그 요청을 서비스 세션 요청으로 보고 `BAD_REQUEST`로 답함 (registry 요청이 그 예)
- 응답 JSON에는 필드가 늘 수 있음. 클라이언트는 모르는 필드를 무시해야 함
