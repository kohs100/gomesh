# gomesh-dash 출력: `/metrics`와 `/api/snapshot`

`gomesh-dash`가 HTTP로 내는 데이터의 형식과 의미. Prometheus로 수집하고 Grafana 대시보드와 경보를 만드는 쪽이 참고할 문서. 대시보드 자체의 실행 방법은 [README](../README.md#웹-대시보드-gomesh-dash), 대시보드가 데몬에서 데이터를 가져오는 방법은 [control.md](control.md).

## 1. 데이터 흐름

```
각 노드 데몬 ──(메시 세션: status, metrics 서비스)──▶ 대시보드 노드의 데몬
                                                         │ control socket
                                                     gomesh-dash  (interval마다 한 번 폴링, 기본 15초)
                                                         │ HTTP (기본 127.0.0.1:8090)
                                         /metrics  /api/snapshot  /api/events
```

- 대시보드는 `interval`마다 registry, `status --all`, `metrics --all`을 한 번 읽어 메모리에 둠. `/metrics`는 **마지막 폴링 결과**를 그대로 형식만 바꿔 냄. 수집 요청이 몇 번 오든 노드를 다시 조회하지 않음
  - 그래서 Prometheus `scrape_interval`은 대시보드 `-interval`보다 짧게 잡아도 새 값이 없음. 같게(15초) 잡으면 됨
  - 값의 실제 시각: 메시 지표는 `gomesh_dash_poll_timestamp_seconds`, 호스트 지표는 노드별 `gomesh_host_sample_timestamp_seconds`(노드가 15초마다 샘플링). 샘플에 타임스탬프는 붙이지 않으므로 Prometheus에는 수집 시각으로 저장됨. 최대 30초 정도 늦은 값일 수 있음
- 다른 노드의 metrics는 그 노드의 inbound 규칙에 `metrics` 서비스가 있어야 읽힘(대시보드 노드의 태그 기준). 규칙이 없는 노드는 `gomesh_node_metrics_up 0`이고 호스트·프로세스 지표가 없음. status(연결, 세션, revision)는 registry 구성원이면 누구나 읽을 수 있어 규칙과 무관함

## 2. 접근

- 대시보드는 기본으로 `127.0.0.1:8090`에만 염. **오버레이 주소에 열지 않음**(그 포트에 닿는 누구나 모든 노드의 metrics를 보게 되어 metrics 규칙이 무의미해짐)
- Host 헤더 검사: `localhost`, `127.0.0.1`, `::1`과 `-allow-host`에 준 이름만 받음. 그 외에는 403
- 수집 방법
  - **대시보드와 같은 호스트의 Prometheus** (가장 간단):
    ```yaml
    scrape_configs:
      - job_name: gomesh
        scrape_interval: 15s
        static_configs:
          - targets: ['127.0.0.1:8090']
    ```
  - **다른 메시 노드의 Prometheus**: 그 노드에서 대시보드 노드의 오버레이 주소로 접속하면, 대시보드 노드의 데몬이 자기 `127.0.0.1:8090`으로 연결해 줌. 대시보드 노드의 inbound 규칙이 Prometheus 노드에 그 포트를 허용해야 하고(같은 규칙이 metrics를 허용하는 범위와 맞는지 확인), Host 헤더가 오버레이 주소가 되므로 대시보드를 `-allow-host <오버레이 주소 또는 이름>`으로 띄워야 함
    ```yaml
          - targets: ['[fd00:1234:5678::2:1]:8090']   # 대시보드 노드의 오버레이 주소
    ```
- 그 밖의 경로: `/`(웹 화면), `/api/snapshot`(JSON, 6절), `/api/events`(같은 JSON을 SSE로, 폴링마다 하나)
- 첫 폴링이 끝나기 전에는 `/metrics`, `/api/snapshot`이 503

## 3. 공통 규칙

- 지표 이름은 모두 `gomesh_` 접두사. 형식은 Prometheus 텍스트 형식 0.0.4
- 노드별 지표에는 `node` 레이블 = registry의 alias. 다른 노드를 가리키는 레이블(`peer`, `relay`)도 alias. registry에 없는 peer ID는 ID 그대로
- 단위는 접미사대로: `_bytes`, `_seconds`, `_ratio`(0..1). `_total`은 counter
- **counter는 노드 데몬이 재시작하면 0부터 다시 셈**(`gomesh_process_*`, `gomesh_sessions_opened_total`, `gomesh_dcutr_total`, `gomesh_fwd_punch_total`, `gomesh_relay_forwarded_bytes_total`). 호스트 counter(`gomesh_host_*_total`)는 호스트 재부팅 때 0이 됨. 어느 쪽이든 `rate()`/`increase()`가 처리함
- 노드가 응답하지 않은 폴링에서는 그 노드의 해당 지표가 **아예 빠짐**(0이 아님). Prometheus는 수집 결과에서 빠진 시계열을 바로 stale로 표시하므로 그래프가 끊김. 응답 여부는 `gomesh_node_up`, `gomesh_node_metrics_up`으로 봄
- 대시보드의 `-expect-down`으로 지정한 노드(데몬 없이 `--nodaemon`으로만 쓰는 호스트)는 `gomesh_node_info`만 있고 `gomesh_node_up`이 없음. 응답 없음 경보에서 자연히 빠짐
- 시계열 수: 노드 9개 기준 약 1,000개. 대부분 호스트의 파일시스템·NIC·디스크·ZFS 장치 수에 비례

## 4. 지표 목록

### 4.1 대시보드와 registry

| 지표 | 종류 | 레이블 | 의미 |
|---|---|---|---|
| `gomesh_dash_poll_timestamp_seconds` | gauge | | 마지막 폴링 시각 (Unix 초) |
| `gomesh_dash_poll_duration_seconds` | gauge | | 마지막 폴링에 걸린 시간. 응답 없는 노드가 있으면 그 노드의 제한 시간만큼 길어짐 |
| `gomesh_dash_poll_ok` | gauge | | 1 = registry, status, metrics 읽기가 모두 성공. 0이면 데몬이 죽었거나 control socket 권한 문제. 개별 노드 실패는 여기 반영되지 않음 |
| `gomesh_registry_revision` | gauge | | 대시보드 노드의 데몬이 쓰는 registry revision |
| `gomesh_registry_last_success_timestamp_seconds` | gauge | | 그 데몬이 registry를 마지막으로 받아온 시각 |

### 4.2 노드 (status: registry 구성원이면 항상 읽힘)

| 지표 | 종류 | 레이블 | 의미 |
|---|---|---|---|
| `gomesh_node_info` | gauge(항상 1) | `node`, `relay`(`true`/`false`), `tags`(쉼표로 이은 registry 태그), `version` | registry의 노드 목록. `version`은 데몬의 빌드(커밋 앞 12자, 수정본이면 `-dirty`). 응답하지 않았거나 버전을 안 알려 주는 옛 빌드면 빈 문자열 |
| `gomesh_node_up` | gauge | `node` | 1 = 마지막 폴링에 status 응답 |
| `gomesh_node_metrics_up` | gauge | `node` | 1 = 마지막 폴링에 metrics 응답. status는 되는데 0이면 그 노드에 metrics 규칙이 없거나 옛 빌드 |
| `gomesh_node_registry_revision` | gauge | `node` | 그 노드가 쓰는 registry revision |
| `gomesh_node_active_sessions` | gauge | `node`, `hops` | 그 노드가 끝점인 열린 세션 수, 경로의 릴레이 수별(`0` = direct). 세션 하나가 양쪽 노드에서 한 번씩 세어짐 |
| `gomesh_node_connections` | gauge | `node`, `peer`, `mode`, `transport` | 그 노드가 보고한 peer와의 libp2p 연결 수(보통 1, 동시 연결이면 2) |
| `gomesh_node_reservation` | gauge(1) | `node`, `relay` | 그 노드가 `relay`에 잡고 있는 relay reservation |

`gomesh_node_connections`의 레이블 값:

- `mode`: `direct`(직접 연결) 또는 `circuit-signaling`(relay circuit. hole punch 신호용이며 데이터 세션은 circuit을 쓰지 않음)
- `transport`: `tcp` 또는 `quic`. circuit이면 relay까지 가는 연결의 transport
- 연결은 양쪽이 각자 보고하므로 A→B와 B→A가 따로 있음. 한쪽만 있으면 그쪽만 연결을 보고 있는 상태(대개 막 생기거나 끊기는 중)
- 쌍 단위로 볼 때: `max by (node, peer) (gomesh_node_connections{mode="direct"})`를 두 방향에서 합치거나, 아래 7절 예시 참고

### 4.3 릴레이 (`relay=true` 노드만)

| 지표 | 종류 | 레이블 | 의미 |
|---|---|---|---|
| `gomesh_relay_active_sessions` | gauge | `node` | 그 릴레이가 전달 중인 세션 수(fwd) |
| `gomesh_relay_pending_sessions` | gauge | `node` | 설정 중인 전달 세션 수 |
| `gomesh_relay_forwarded_bytes_total` | counter | `node`, `direction` | 전달한 바이트. `to_opener` = 세션을 연 쪽으로 보낸 바이트(응답), `to_target` = 목적지 쪽으로 보낸 바이트 |

### 4.4 노드 데몬 (metrics: 규칙이 있는 노드만)

| 지표 | 종류 | 레이블 | 의미 |
|---|---|---|---|
| `gomesh_process_cpu_seconds_total` | counter | `node` | 데몬 프로세스의 CPU 시간 (user+system) |
| `gomesh_process_memory_bytes` | gauge | `node` | Go 런타임이 OS에서 받아 둔 메모리(`runtime.MemStats.Sys`). RSS보다 약간 큼 |
| `gomesh_service_active_sessions` | gauge | `node`, `service` | 그 노드의 로컬 서비스(설정의 `services`, 예: `borg`, `internet`)로 들어온 열린 세션 수. `metrics`는 내장 서비스라 목록에 없음 |
| `gomesh_sessions_opened_total` | counter | `node`, `hops` | 그 노드가 **연** 세션 수, 실제로 탄 경로의 릴레이 수별(`0` = direct 또는 자기 자신) |
| `gomesh_dcutr_total` | counter | `node`, `result`(`success`/`failure`) | relay circuit을 통한 hole punch(DCUtR) 시도 결과 |
| `gomesh_fwd_punch_total` | counter | `node`, `result` | 전달 경로로 신호를 주고받는 gomesh 자체 hole punch 시도 결과 |

### 4.5 호스트 (metrics: 규칙이 있는 노드만, Linux만)

데몬이 권한 없이 `/proc`, `/sys`, `statfs`, `zpool`으로 모은 값. 노드가 15초마다 샘플링하고 metrics 응답에 마지막 샘플을 실어 보냄.

| 지표 | 종류 | 레이블 | 의미 |
|---|---|---|---|
| `gomesh_host_info` | gauge(1) | `node`, `hostname`, `os`, `kernel`, `arch`, `cpu_model` | 호스트 설명. `cpu_model`은 arm64 등에서 빈 값일 수 있음 |
| `gomesh_host_sample_timestamp_seconds` | gauge | `node` | 노드가 이 호스트 값을 샘플링한 시각 |
| `gomesh_host_uptime_seconds` | gauge | `node` | 호스트 가동 시간 |
| `gomesh_host_collection_errors` | gauge | `node` | 수집에 실패한 항목 수 (예: `zpool`을 못 읽음). 0이 정상 |
| `gomesh_host_cpus` | gauge | `node` | 논리 CPU 수 |
| `gomesh_host_cpu_seconds_total` | counter | `node`, `mode`(`busy`/`idle`) | 부팅 이후 CPU 시간, 모든 CPU 합. `idle`에 iowait 포함 |
| `gomesh_host_load_average` | gauge | `node`, `period`(`1m`/`5m`/`15m`) | load average |
| `gomesh_host_memory_total_bytes` | gauge | `node` | 물리 메모리 |
| `gomesh_host_memory_available_bytes` | gauge | `node` | `MemAvailable` (스왑 없이 쓸 수 있는 양). ZFS ARC는 커널 버전에 따라 여기 포함되지 않아 사용량이 크게 보일 수 있음 |
| `gomesh_host_swap_total_bytes`, `gomesh_host_swap_free_bytes` | gauge | `node` | 스왑 |
| `gomesh_host_oom_kills_total` | counter | `node` | 커널 OOM killer가 죽인 프로세스 수 |
| `gomesh_host_filesystem_size_bytes` | gauge | `node`, `mount`, `fstype`, `source` | 파일시스템 크기 |
| `gomesh_host_filesystem_used_bytes` | gauge | 같음 | 사용량 |
| `gomesh_host_filesystem_avail_bytes` | gauge | 같음 | 일반 사용자가 쓸 수 있는 여유 공간(예약 블록 제외). `size ≠ used + avail`일 수 있음 |
| `gomesh_host_network_{receive,transmit}_bytes_total` | counter | `node`, `interface` | NIC 바이트 |
| `gomesh_host_network_{receive,transmit}_{errors,drops}_total` | counter | 같음 | NIC 오류, 드롭 |
| `gomesh_host_disk_read_bytes_total`, `gomesh_host_disk_written_bytes_total` | counter | `node`, `device`, `label` | 블록 장치 I/O 바이트. `label`은 device-mapper 이름(예: `rl-root`), 아니면 빈 값 |
| `gomesh_host_disk_io_time_seconds_total` | counter | 같음 | I/O가 진행 중이던 시간. `rate()`가 사용률(0..1) |
| `gomesh_host_md_degraded` | gauge | `node`, `array`, `level`, `state` | 1 = md 배열에서 멤버가 빠짐 |
| `gomesh_host_md_syncing` | gauge | 같음 | 1 = resync, recovery, check 진행 중 |
| `gomesh_host_zfs_pool_healthy` | gauge | `node`, `pool`, `health` | 1 = `ONLINE`. `health`는 `zpool` 표기 그대로(`DEGRADED`, `FAULTED`, `SUSPENDED` 등) |
| `gomesh_host_zfs_pool_size_bytes`, `gomesh_host_zfs_pool_allocated_bytes` | gauge | `node`, `pool` | 풀의 raw 크기·할당량(패리티 포함, `zpool list` 기준) |
| `gomesh_host_zfs_pool_fragmentation_ratio` | gauge | `node`, `pool` | 여유 공간 단편화 0..1 |
| `gomesh_host_zfs_device_errors` | gauge | `node`, `pool`, `device`, `state`, `kind`(`read`/`write`/`checksum`) | `zpool status`의 장치별 오류 수. `zpool clear`로 0이 되므로 counter가 아님 |

수집 범위:

- 파일시스템: 디스크 파일시스템만(ext2/3/4, xfs, btrfs, zfs, f2fs, vfat, exfat, bcachefs, jfs), bind mount 제외, 같은 장치는 한 번만, 최대 64개
- NIC: `lo`, `veth*` 제외
- 디스크: `loop`, `ram`, `zram`, `sr`, `fd`, `zd`, `nbd` 제외. 파티션이 아닌 장치 단위(`/sys/block`)
- ZFS: `zpool` 명령이 있으면 `zpool list`, `zpool status`로, 없으면 커널 통계로 풀 상태만. 60초마다 갱신
- macOS 등 Linux가 아닌 노드는 호스트 지표가 없음

## 5. 지표가 없거나 0일 때

| 상황 | 보이는 것 |
|---|---|
| 노드 데몬이 꺼짐, 경로 없음 | `gomesh_node_up 0`, `gomesh_node_metrics_up 0`, 나머지 지표 없음 |
| metrics 규칙이 없는 노드 | `gomesh_node_up 1`, `gomesh_node_metrics_up 0`, status 지표만 |
| 옛 빌드 노드 | `gomesh_node_info{version=""}`. 새 필드는 0으로 나옴(호스트 CPU·디스크 counter 등). 새 빌드로 바뀌는 순간 counter가 0에서 실제 값으로 뛰어 `rate()`에 한 번 튐 |
| 대시보드 노드의 데몬이 꺼짐 | `gomesh_dash_poll_ok 0`, 노드 지표 전부 없음 |
| 대시보드 자체가 꺼짐 | Prometheus의 `up{job="gomesh"} 0` |

## 6. `/api/snapshot`

웹 화면이 쓰는 JSON. Grafana의 JSON 데이터 소스 등으로 직접 읽을 수도 있으나, 시계열은 `/metrics`를 쓰는 편이 나음.

```json
{
  "polled": "2026-12-17T10:00:00+09:00",
  "took_seconds": 3.8,
  "interval_seconds": 15,
  "no_daemon": ["dsm"],
  "error": "",
  "registry": {
    "self": "hwhs", "revision": 5, "source": "https://…/registry.yaml",
    "started_from_cache": false, "last_success": "…", "last_attempt": "…", "last_error": "",
    "domain": "gomesh.example",
    "nodes": [{"alias": "oci", "peer_id": "12D3…", "ipv6": "fd…::1:1", "tags": ["owned"], "relay": true, "endpoints": 2}]
  },
  "status":  {"nodes": {"<alias>": { …status 응답 그대로… }}, "failures": {"<alias>": "<오류>"}},
  "metrics": {"nodes": {"<alias>": { …metrics 응답 그대로… }}, "failures": {"<alias>": "<오류>"}},
  "history": {"<alias>": {"t": [unix초…], "cpu": [0..1…], "mem": [0..1…]}}
}
```

- `status.nodes.<alias>`, `metrics.nodes.<alias>`의 내용은 데몬 응답 그대로이며 필드는 [control.md](control.md)와 [spec.md](spec.md) 6.1절. 응답하지 않은 노드는 `failures`에 오류 문자열로 있음
- `history`는 대시보드 메모리의 최근 1시간(240개). 재시작하면 비어 있음

## 7. 쿼리 예시

패널:

```promql
# CPU 사용률 (0..1)
sum by (node) (rate(gomesh_host_cpu_seconds_total{mode="busy"}[5m]))
  / sum by (node) (rate(gomesh_host_cpu_seconds_total[5m]))

# 메모리 사용률
1 - gomesh_host_memory_available_bytes / gomesh_host_memory_total_bytes

# 파일시스템 사용률 (df와 같은 계산)
gomesh_host_filesystem_used_bytes
  / (gomesh_host_filesystem_used_bytes + gomesh_host_filesystem_avail_bytes)

# NIC 처리량 (bit/s)
rate(gomesh_host_network_receive_bytes_total[5m]) * 8

# 디스크 사용률 (0..1)
rate(gomesh_host_disk_io_time_seconds_total[5m])

# 릴레이 전달량 (bytes/s), 방향 합
sum by (node) (rate(gomesh_relay_forwarded_bytes_total[5m]))

# direct로 연결된 노드 쌍 수 (양쪽 보고를 합쳐 쌍 하나로)
count(
  count by (a, b) (
    label_replace(label_replace(gomesh_node_connections{mode="direct"}, "a", "$1", "node", "(.*)"), "b", "$1", "peer", "(.*)")
      or
    label_replace(label_replace(gomesh_node_connections{mode="direct"}, "a", "$1", "peer", "(.*)"), "b", "$1", "node", "(.*)")
  )
) / 2

# 경로별로 연 세션 비율: 릴레이를 거친 비율
sum(rate(gomesh_sessions_opened_total{hops!="0"}[1h])) / sum(rate(gomesh_sessions_opened_total[1h]))

# hole punch 성공률
sum by (node) (increase(gomesh_fwd_punch_total{result="success"}[1d]))
  / sum by (node) (increase(gomesh_fwd_punch_total[1d]))
```

경보(웹 화면의 경보와 같은 기준):

```promql
# 노드 응답 없음 (expect-down 노드는 gomesh_node_up이 없어 자연히 빠짐)
gomesh_node_up == 0                                                    # for: 5m

# 대시보드가 데몬을 못 읽음 / 폴링이 멈춤
gomesh_dash_poll_ok == 0                                               # for: 5m
time() - gomesh_dash_poll_timestamp_seconds > 120

# 디스크: 80% 경고, 90% 위험
gomesh_host_filesystem_used_bytes
  / (gomesh_host_filesystem_used_bytes + gomesh_host_filesystem_avail_bytes) > 0.8

# 7일 안에 찰 파일시스템
predict_linear(gomesh_host_filesystem_avail_bytes[1d], 7 * 86400) < 0  # for: 1h

# ZFS, md
gomesh_host_zfs_pool_healthy == 0
gomesh_host_zfs_device_errors > 0
gomesh_host_md_degraded == 1

# OOM 발생
increase(gomesh_host_oom_kills_total[15m]) > 0

# registry revision이 대시보드 노드보다 뒤처진 노드
gomesh_node_registry_revision < on() group_left() gomesh_registry_revision   # for: 15m

# 노드 사이 빌드가 다름 (정보성)
count(count by (version) (gomesh_node_info{version!=""})) > 1

# 호스트 값이 오래됨 (노드의 샘플러가 멈춤)
time() - gomesh_host_sample_timestamp_seconds > 120
```

Grafana 변수 예시: `label_values(gomesh_node_info, node)`(노드 선택), `label_values(gomesh_host_filesystem_size_bytes{node="$node"}, mount)`.

## 8. 경보 규칙과 Grafana 대시보드 (`deploy/monitoring/`)

7절의 경보와 패널을 그대로 쓸 수 있게 만든 파일. 수집 job 이름은 `gomesh`로 가정함.

| 파일 | 넣는 곳 | 내용 |
|---|---|---|
| `prometheus-rules.yml` | `rule_files`에 포함 (예: `/etc/prometheus/rules/`) | 7절 경보 16개. `severity`는 `critical`/`warning`/`info` |
| `grafana/datasource.yaml` | `/etc/grafana/provisioning/datasources/` | Prometheus 데이터 소스, uid `prometheus`. `url`은 자기 Prometheus로 |
| `grafana/dashboards.yaml` | `/etc/grafana/provisioning/dashboards/` | `/etc/grafana/dashboards/gomesh`의 JSON을 `gomesh` 폴더로 |
| `gen_dashboards.py` | 실행 | 대시보드 JSON 두 개를 만듦 |

```
python3 deploy/monitoring/gen_dashboards.py -o /etc/grafana/dashboards/gomesh \
    --nodes aws-jp,conoha,hwhs,oci --default-node oci
```

- `--nodes`: 연결·reservation 행렬의 열 순서(registry alias). 빠진 노드도 표시는 됨. `--default-node`: Host 대시보드에서 처음 고를 노드
- **gomesh / Overview**: 폴링 상태, 경보 목록, 노드 표(상태·CPU·메모리·가장 찬 파일시스템·load·버전), 응답 이력, direct 연결 행렬, reservation 행렬, hole punch 성공률, 세션·릴레이, 노드별 CPU·메모리·load·NIC, 파일시스템 표(7일 뒤 여유 예측), ZFS·md
- **gomesh / Host** (`/d/gomesh-host?var-node=<alias>`): 노드 하나의 CPU, load, 메모리, 데몬 프로세스, 서비스 세션, OOM, 파일시스템, NIC(docker 브리지 제외), 디스크, ZFS·md
- provisioning된 대시보드는 UI에서 저장되지 않음. 스크립트를 고치고 다시 실행하면 Grafana가 30초 안에 반영
- Alertmanager가 없으면 경보는 Prometheus `/alerts`와 `ALERTS` 시계열(Overview 상단)에만 보임
- Prometheus를 새로 띄운 뒤 하루 동안은 `predict_linear(...[1d])`의 값이 의미 없음(파일시스템 예측, `GomeshFilesystemFillingUp`)
