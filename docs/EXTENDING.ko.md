# magi — 확장 가이드

[English](EXTENDING.md) · [한국어](EXTENDING.ko.md) · [↑ Docs](README.ko.md)

magi가 기본으로 하지 않는 일을 하게 만드는 실전 안내서입니다. 에이전트에게 없는 툴을 쥐여주거나, 팀이
함께 쓰는 기억을 만들거나, 내 코드를 루프 안에 넣는 것. 처음 붙여보는 사람을 전제로 단계별로 적었고,
각 단계가 어긋났을 때 무엇이 보이는지도 함께 적었습니다.

### 어느 수단을 쓸 것인가

확장 방식은 네 가지이며, 추가하려는 구성 요소가 **실제로 실행되는 위치**에 따라 적절한 수단을 선택합니다:

```mermaid
flowchart TD
    Q{무엇을 추가하나?}
    Q -->|이미 MCP 서버로<br/>존재하는 툴| MCP["§1 — MCP 서버<br/><i>자기 프로세스로 돈다</i>"]
    Q -->|팀이 공유해야 할<br/>지식| EXP["§2 — 경험 저장소<br/><i>git 기반 디렉토리</i>"]
    Q -->|내 코드:<br/>툴·훅·서브에이전트| LUA["§3 — Lua 플러그인<br/><i>magi 안에서, 샌드박스로</i>"]
    Q -->|턴 앞뒤에 도는<br/>셸 명령| HOOK["훅 → MANUAL §하네스<br/><i>셸 명령으로 돈다</i>"]

    style LUA fill:#fff3e0,stroke:#e8820c
    style MCP fill:#e8f4ff,stroke:#2c7fb8
    style EXP fill:#e8f6ec,stroke:#2f9e44
```

| 수단 | 사용 시점 | 저장/설정 위치 |
|---|---|---|
| **MCP 서버** (§1) | 그 능력이 이미 MCP 서버로 있거나, 별도 프로세스로 격리하고 싶을 때 | `config.toml`의 `[mcp.*]` |
| **경험 저장소** (§2) | 세션 하나보다 오래 살고 팀에 닿는 교훈·스킬·위키를 원할 때 | 디렉토리(원하면 git 저장소) |
| **Lua 플러그인** (§3) | 내 툴·라이프사이클 훅·컨텍스트 주입·슬래시 명령·서브에이전트를 원할 때 | `<config>/plugins/<이름>/` |
| **훅** | 턴이나 편집 앞뒤로 셸 명령이 돌아야 할 때 | `config.toml`의 `hooks` |

트랜스포트 관련 관심사(인증 헤더, TLS, 프록시, 재시도 등)는 플러그인이나 MCP 서버가 아니라 Go `http.RoundTripper` 심(`openai.WithHTTPClient`) 계층에서 처리합니다. [`ARCHITECTURE.ko.md`](ARCHITECTURE.ko.md) §11을 참고하십시오.

아키텍처 개념은 [`ARCHITECTURE.ko.md`](ARCHITECTURE.ko.md) §11 및 §7에, 구현된 확장의 사용법은 [`MANUAL.ko.md`](MANUAL.ko.md) §7, §9, §10에 기술되어 있습니다.

---

## 0. 설정 파일과 우선순위 (공통)

두 기능 모두 `config.toml`로 켭니다. 로딩 순서(`cmd/magi/main.go`):

1. **전역**: `<config>/config.toml`
   - macOS: `~/Library/Application Support/magi/config.toml`
   - Linux: `~/.config/magi/config.toml`
2. **프로젝트**: `<workdir>/.magi/config.toml` (팀이 repo에 커밋 → 워크플로가 repo를 따라다님)

병합 규칙:

| 키 | 병합 방식 |
|---|---|
| `hooks`, `allow`, `deny`, `allow_domains`, `disabled_tools` | **append**(전역 + 프로젝트) |
| `experience_dir`, `profile`, `sandbox` 등 스칼라 | 프로젝트가 **override** |
| `[mcp.*]` 맵 | **키 단위 병합** — 같은 키는 프로젝트가 override |

> 파일이 없어도 에러가 아닙니다. 둘 다 없으면 기본값으로 동작.

---

## 1. MCP 서버 추가

MCP(Model Context Protocol)는 파일시스템 서버, GitHub 클라이언트, 사내 서비스 등 magi 외부의 기능을 에이전트에 연동하는 표준 프로토콜입니다. 설정에 서버를 선언하면 magi가 프로세스를 구동하거나 원격 엔드포인트에 접속하여, 모델에 내장 기본 툴(`read`, `bash` 등)과 동일한 단일 목록으로 도구를 노출합니다.

```mermaid
flowchart LR
    A[에이전트가 호출<br/>mcp__github__create_issue] --> R[magi의 툴 레지스트리]
    R -->|원래 이름으로<br/>포워딩| S["당신의 MCP 서버<br/><i>stdio 프로세스 또는 HTTP</i>"]
    S -->|결과| R --> A
    S -.->|죽거나 끊기면| X[그 툴들이 레지스트리에서<br/>자동으로 빠진다]

    style S fill:#e8f4ff,stroke:#2c7fb8
    style X fill:#fff3e0,stroke:#e8820c
```

MCP 서버는 **stdio 또는 HTTP 전송(Streamable HTTP)**으로 연결되고, 핸드셰이크 후 서버가
보고한 툴이 빌트인 툴과 **같은 레지스트리에 자동 등록**됩니다. 등록 이름은 **네임스페이스**됩니다 —
`mcp__<서버라벨>__<원격툴명>`(예: `[mcp.filesystem]`의 `read` → `mcp__filesystem__read`). 레지스트리는
이름으로 덮어쓰므로, 네임스페이싱이 없으면 서버의 `read`/`write`/`list` 툴이 **빌트인을 shadow**하거나
두 서버가 서로를 덮어씁니다. 네임스페이스가 그걸 막아 줍니다. 실제 호출은 원격 원본 이름으로 전달됩니다. stdio
서버 프로세스가 죽거나 HTTP 서버 연결이 끊기면 해당 툴은 자동 제거됩니다 (`internal/adapter/mcp/`).

### 1.1 선언

`config.toml`에 `[mcp.<name>]` 블록을 추가합니다. `<name>`은 관리용 라벨이자 **툴 이름의 네임스페이스**
(`mcp__<name>__<원격툴명>`)로 쓰이므로, 짧고 툴 이름 문자셋([A-Za-z0-9_-])에 맞는 이름이 좋습니다(그 외 문자는 `_`로 치환).

**stdio 전송** (로컬 프로세스 spawn):
```toml
# 예: 파일시스템 MCP 서버
[mcp.filesystem]
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "."]

# 예: 환경변수가 필요한 서버 (예: GitHub)
[mcp.github]
command = "npx"
args = ["-y", "@modelcontextprotocol/server-github"]
env = ["GITHUB_PERSONAL_ACCESS_TOKEN=ghp_xxx"]   # "KEY=VALUE" 문자열 배열
```

**HTTP 전송** (원격 또는 로컬 HTTP 서버):
```toml
# 예: HTTP로 실행 중인 MCP 서버
[mcp.remote]
url = "http://localhost:3000/mcp"

# 예: 커스텀 헤더와 환경변수 사용
[mcp.authenticated]
url = "${MCP_SERVER_URL}"  # 환경변수에서 읽기
[mcp.authenticated.headers]
Authorization = "Bearer ${MCP_API_TOKEN}"
X-Client-ID = "magi-client"
X-Environment = "${DEPLOY_ENV}"
```

필드 (`config.MCPServer`):

| 필드 | 타입 | 설명 |
|---|---|---|
| `url` | string | HTTP 엔드포인트 (Streamable HTTP 전송). `url`이 있으면 `command` 무시. `${VAR}` 환경변수 확장 지원 |
| `headers` | map[string]string | HTTP 커스텀 헤더 (HTTP 전송용). `${VAR}` 환경변수 확장 지원 |
| `command` | string | 실행할 바이너리 (PATH에서 찾음, stdio 전송용) |
| `args` | []string | 인자 (stdio 전송용) |
| `env` | []string | `"KEY=VALUE"` 형식. **프로세스 환경에 append**됨(기존 env 유지, stdio 전송용) |

> **전송 선택**: `url` 필드가 있으면 HTTP 전송, 없으면 stdio 전송을 사용합니다.

> **환경변수 확장**: HTTP `url`과 `headers` 값에서 `${ENV_VAR}` 패턴은 런타임에 환경변수로
> 대체됩니다. 변수가 없거나 빈 값이면 원본 그대로 유지됩니다. 시크릿을 config에 하드코딩하지
> 않고 환경변수로 주입할 수 있습니다.

> **HTTP vs HTTPS**: 둘 다 지원됩니다. 테스트·개발 환경에서 `http://`를 사용할 수 있고,
> 프로덕션에서는 `https://`를 권장합니다.

> ⚠️ **시크릿 주의**: `env`에 토큰을 직접 적으면 `config.toml`에 평문 저장됩니다. 프로젝트
> `.magi/config.toml`을 repo에 커밋한다면 토큰을 넣지 말 것 — 전역 `config.toml`에 두거나,
> 래퍼 스크립트가 OS 키체인/`MAGI_*` env에서 읽어 자식에 넘기게 하라.

### 1.2 검증

1. 서버 바이너리를 **수동으로 먼저 실행**해 설치/PATH를 확인한다(예: `npx -y <pkg>` 가
   stdin 대기 상태로 멈추면 정상 — Ctrl+C로 종료).
2. magi 기동. 등록 실패는 stderr로 나옵니다:
   ```
   magi: mcp "github": <사유>
   ```
   (spawn 실패·핸드셰이크 실패·tools/list 실패 등) — 이 줄이 없으면 등록 성공.
3. TUI에서 **`/tools`** 로 등록된 툴 목록 확인. MCP 툴은 §1.1이 말한 대로
   **`mcp__<서버라벨>__<원격툴명>`** 으로 뜬다 — 예전엔 접두사 없이 등록돼 서버끼리, 또는
   서버가 빌트인을 조용히 덮어썼습니다. 헤드리스라면 `magi -p "사용 가능한 툴을 나열해줘"`.

### 1.3 동작 & 주의

- 권한: MCP 툴 호출도 일반 툴과 동일한 권한 모드(`ask`/`auto`/`allow`/`deny`)·정책 엔진을
  거친다 — 그리고 모든 MCP 툴은 `mcp__` 네임스페이스로 식별되는 **위험 툴**로 취급됩니다:
  `ask`·`auto`에선 호출마다 확인을 받고, `deny`에선 거부되며, `allow`에선 실행됩니다. 외부
  서버가 호출로 무엇을 하는지 magi가 증명할 수 없으므로 "먼저 묻는다"가 모드 이름에 맞는
  기본값입니다. 신뢰하는 툴은 allow 규칙(`allow = ["mcp__github__search(**)"]`)으로 프롬프트를
  건너뛸 수 있고, 모달의 "always"도 평소처럼 세션에 적용됩니다. 위험한 툴은 `deny` 규칙으로
  아예 막을 수도 있습니다.
- **이름 충돌**: 서버 라벨이 이름에 들어가므로 서로 다른 서버의 같은 툴 이름은 충돌하지 않고,
  서버의 `read`/`write`/`list`가 빌트인을 가리지도 않습니다. 남는 충돌은 **같은 라벨을 두 번 쓴
  경우**뿐이며, 그건 `[mcp.<name>]`이 맵이라 설정 병합 단계에서 이미 하나로 합쳐집니다.
- 서버가 도중에 죽으면 그 툴들만 레지스트리에서 빠지고 세션은 계속됩니다.
- **툴이 그림으로 답할 수도 있습니다.** `image` 콘텐츠 블록은 디코딩 후 8MB로 제한되고(결과
  텍스트는 64KB에서 잘리는데, PNG의 절반은 그림의 절반이 아니므로 그림은 텍스트 옆에 자기
  상한을 갖고 실립니다) **데몬 데이터 디렉토리의 세션들 옆에** 기록됩니다 — 턴이 끝나면
  지워지는 턴 스크래치가 아닙니다. 사후 로그 뷰어에서 확인할 수 있도록 세션 저장소에 보존됩니다. 세션 로그에는 파일 경로가 기록되고 실제 바이너리는 파일로 저장됩니다. 모델 레지스트리에 비전 입력 지원이 명시된 모델에만 이미지가 직접 프롬프트로 전달되며, 비지원 모델에는 이미지가 도착했다는 사실과 저장 경로 안내만 결과 텍스트로 전달됩니다. 디스크 공간 부족 등으로 이미지를 저장할 수 없는 경우 빈 문자열 대신 오류 사유가 결과에 기록됩니다. 30일이 경과한 오래된 이미지는 기동 시 자동으로 정리되며, 파일이 삭제된 후에도 로그 레코드에는 원본 파일명과 MIME 형식 정보가 보존됩니다.

### 1.4 런타임으로 붙이기 — 서버가 곧 애플리케이션인 경우

정적 설정(`config.toml`)에 선언하는 방식은 **운영자가 사전에 설치한** 서버에 적합하며, 데몬 프로세스의 수명 주기 동안 유지됩니다. 그러나 에디터 플러그인, 프레젠테이션 슬라이드 애드인 등 사용자가 활성화한 애플리케이션 자체가 도구 서버 역할을 하는 환경에서는 이러한 정적 방식이 적합하지 않습니다. 해당 서버는 애플리케이션 자체의 생명주기에 따라 기동 및 종료되므로, 기동 시점에 정적 설정 파일을 읽는 방식으로는 유연하게 대응할 수 없습니다.

이러한 애플리케이션은 데몬 도메인 소켓을 통해 런타임에 동적으로 자신을 연결합니다.

| 메서드 | 인자 | 하는 일 |
|---|---|---|
| `mcp-attach` | `name`, `url`, `headers`(선택) | HTTP MCP 서버에 접속해 툴을 `mcp__<name>__<tool>`로 등록하고, **등록된 툴 이름들**로 답합니다 |
| `mcp-detach` | `name` | 그 서버와 툴을 제거하고, 제거할 것이 있었는지를 답합니다 |

Go에서는 `daemon.Client.AttachMCP` / `DetachMCP`입니다. 이 문의 성질 다섯 가지는 의도된
것입니다.

- **URL을 받고 커맨드라인은 절대 받지 않습니다.** 안전의 근거가 이 문은 아무것도 spawn하지
  않는다는 데 있기 때문입니다 — 옆에 선 `[mcp.*]` 섹션이 플러그인에게 거부되는 이유가 바로 그
  섹션은 이 기계가 실행할 커맨드라인을 적는다는 데 있습니다. 시그니처에 사는 근거는 나중에
  편의에 밀려 사라지지 않습니다. 프로세스를 띄워야 하는 호출자에게 필요한 것은 여기 필드
  하나가 아니라 다른 문입니다.
- **런타임 전용이고, 설정에는 아무것도 쓰지 않습니다.** 오늘 오후에 있었던 서버가 매일 아침
  데몬이 걸어 보는 줄로 남으면 안 됩니다. 재시작한 데몬은 잊었고, 애플리케이션은 그걸 알아채면
  다시 붙습니다.
- **응답은 ack가 아니라 증거입니다.** `ok`를 받은 호출자는 핸드셰이크가 됐다는 것만 알고,
  `mcp__ppt__render, mcp__ppt__open`을 받은 호출자는 이제 무엇을 부를 수 있는지 알며, 빈 목록을
  받은 호출자는 서버가 붙었으나 내놓는 것이 없음을 압니다. ack 하나는 서로 다른 세 상황을 하나로
  뭉갭니다.
- **detach는 제거할 것이 있었는지를 알립니다.** 자기 크래시 뒤에 다시 붙는 애플리케이션은 지금
  치우는 중인지 이미 깨끗했는지를 알고 싶어 하고, "이미 깨끗함"은 실패가 아니라 정상적인
  답입니다. 운영자가 설정에 적은 이름에 대해서는 **거부됩니다**. 이 문은 자기가 붙인 것만
  소유하며, 운영자의 서버는 재시작 전에는 여기서 되돌려 놓을 수 없습니다.
- **붙이기 전에 물으십시오.** 이 문은 빌드의 성질이 아니라 엔진의 선택적 능력이라서, `about`은
  *이* 데몬이 받아 줄 때만 `tool-servers`를 광고합니다. 컴패니언 목록을 그리는 애플리케이션은
  메서드를 불러 산문으로 된 거부를 읽는 대신 그 답으로 어디에 붙을 수 있는지를 정합니다.

붙고 나면 다른 MCP 툴과 똑같습니다. 이름 규칙도 `mcp__` 그대로고, 위험 툴 취급과 권한 프롬프트도
§1.3과 같습니다.

### 1.5 트러블슈팅

| 증상 | 원인/조치 |
|---|---|
| `mcp "x": exec: "cmd": not found` | `command`가 PATH에 없음 → 절대경로 지정 또는 설치 |
| 등록은 됐는데 `/tools`에 없음 | 서버가 `tools/list`에서 빈 목록 반환 → 서버 설정/인자 확인 |
| 호출 시 인증 에러 | `env` 토큰 누락/오타 → 1.1의 env 형식(`"KEY=VALUE"`) 확인 |
| 조용히 아무 일도 없음 | `[mcp.*]`가 잘못된 파일에 있음 → §0 경로/우선순위 재확인 |

---

## 2. 공유 경험 저장소

팀 전체의 지식을 보존하고 공유하는 저장소입니다. 에이전트가 기록한 교훈, 도출된 스킬, 컴패니언이 최신 상태로 유지하는 위키 문서를 저장합니다. 실체는 로컬 디렉터리(선택적으로 git 저장소 연동)이며, 지식의 공유 범위는 세 가지 계층(Tier)으로 구분됩니다.

```mermaid
flowchart TD
    W["컴패니언이 쓴다<br/>remember{…}"] --> T{scope}
    T -->|project<br/><i>기본값</i>| P["&lt;워크스페이스&gt;/.magi/experience<br/>이 워크스페이스와, 이걸 클론한 사람"]
    T -->|team| TE["&lt;config&gt;/teams/&lt;이름&gt;/experience<br/>그 팀을 선언한 이 머신의 모든 컴패니언"]
    T -->|global| G["&lt;config&gt;/experience<br/>이 사람이 돌리는 모든 magi"]
    P & TE & G --> R[["recall_memory가 셋 다 읽는다<br/>— 예산은 하나"]]

    style P fill:#e8f6ec,stroke:#2f9e44
```

기본 공유 범위를 프로젝트(가장 좁은 범위)로 제한하는 이유는, 특정 프로젝트의 지식이 전역으로 무분별하게 승격되어 무관한 타 프로젝트의 프롬프트 컨텍스트를 오염시키는 문제를 원천 차단하기 위함입니다.

### 지식이 모델에 닿는 경로

세션 시작 시 디렉터리의 **메모리·스킬을 키워드로 회수해 시스템 프롬프트에 주입**한다(D13).
`remember` 툴은 새 학습을 그 디렉터리에 **바로** 쓰고, 디렉터리를 git repo로 두면 팀이 공유합니다
(`internal/adapter/experience/git/store.go`).

> ⚠️ **정직한 한계**: 여기서의 "RAG"는 **임베딩 벡터/시맨틱 검색이 아니라 단어 겹침
> (term-overlap) 스코어링**입니다. 시맨틱 검색이 필요하면 별도 ContextProvider/MCP 서버로 붙여야 합니다.

> ⚠️ **2026-08-07 정정.** 이 절은 `remember`가 `pending/` 리뷰 큐에 넣고 사람이 승급시킨다고
> 적고 있었습니다. **그런 큐는 없다** — `Propose`는 `memories/`·`skills/`에 직접 쓰며, 리뷰 게이트를
> 걷어낸 이후로 계속 그랬습니다. 의도된 것입니다: 학습을 쓰기만 하고 되읽지 못하는 실행은 write-only다.
> 리뷰는 **사후**에 합니다 — 콘솔의 *경험* 화면이 세 층의 모든 항목을 도달 범위와
> 함께 보여주고 잘못된 것을 잊게 할 수 있으며(MANUAL §12), 스토어의 `git log`가 감사 기록입니다.

### 2.0 세 개의 층, 그리고 교훈이 어디로 가는가

스토어는 **세 층**이다(`internal/adapter/experience/layered`). 교훈이 어디까지 넘어가느냐를
결정하는 건 오직 이 층 선택입니다:

| 층 | 경로 | 도달 범위 |
|---|---|---|
| project | `<workspace>/.magi/experience` | 그 워크스페이스만 — repo에 들어가므로 클론한 사람도 함께 |
| team | `<config>/teams/<name>/experience` | 이 기계에서 그 팀을 선언한 모든 컴패니언 |
| global | `<config>/experience`(또는 `experience_dir`) | 이 사람이 돌리는 모든 magi, 모든 프로젝트 |

팀 층이 있는 이유는, 팀이 아는 것 대부분이 한 프로젝트의 것도 모든 프로젝트의 것도 아니기
때문입니다: 네 컴패니언이 공유하는 관례는 워크스페이스를 넘고 팀에서 멈춥니다. 팀을 선언하지 않은
컴패니언이 `team` 스코프로 기여하면 **project**로 떨어집니다. global로는 절대 가지 않습니다 — 저자가
요청한 것보다 교훈을 넓히는 것은 읽어서 되돌릴 수 없는 유일한 방향입니다.

⚠ **한 기계의** 디렉토리입니다. 한 팀에 기계가 둘이면 서로 만나지 않는 스토어가 둘 생깁니다.
[`UI.ko.md`](UI.ko.md) §7 참조.

회수는 세 층을 **하나의** 예산 안에서 합칩니다 — 층을 늘려도 주입 컨텍스트가 넓어지지 않습니다.
기여는 `Scope`로 라우팅되고 기본은 **project**(더 좁은 범위)입니다. global로 올린 사실은 한 프로젝트의
진실을 다른 프로젝트의 프롬프트에 흘리고, 몇 주 뒤엔 아무도 원인을 못 찾기 때문입니다.

### 2.1 디렉터리 만들기

기본 위치는 `<config>/experience`. 팀 공유하려면 별도 git repo를 만들고 `experience_dir`로
가리킵니다.

```bash
mkdir -p /path/to/team-experience/{memories,skills}
cd /path/to/team-experience && git init   # (선택) git이면 기여가 자동 commit됨
```

```toml
# config.toml
experience_dir = "/path/to/team-experience"   # 생략 시 <config>/experience
```

레이아웃:

```
<dir>/
  memories/*.md   # 메모리 — 파일 전체가 회수 대상 텍스트
  skills/*.md     # 스킬 — 첫 줄 = 설명, 이후 = 본문
```

### 2.2 메모리·스킬 파일 형식

- **메모리** (`memories/<무엇이든>.md`): **파일 전체 텍스트**가 회수 단위. 프론트매터 불필요.
  태그를 넣고 싶으면 본문에 `tags: a, b` 한 줄을 두면 그 단어들도 매칭에 들어갑니다.
  ```markdown
  이 repo의 통합 테스트는 MAGI_E2E_* env가 있어야 동작한다.
  없으면 t.Skip 되므로 CI 녹색이 곧 통과를 뜻하지 않는다.

  tags: testing, e2e, ci
  ```
- **스킬** (`skills/<이름>.md`): **첫 줄 = 설명**, 나머지 = 본문. 파일명(확장자 제외)이 스킬
  이름이 됩니다.
  ```markdown
  릴리스 컷 절차
  1. CHANGELOG 갱신 2. vX.Y.Z 태그 3. goreleaser가 CI에서 빌드…
  ```

### 2.3 회수 동작

- 매 세션 시작 시 사용자 프롬프트를 질의로 써서 **메모리 top 5 + 스킬 top 3**을 term-overlap
  점수로 골라 주입한다(`Retrieve`). 점수 0(겹치는 단어 없음)은 제외.
- 파일을 늘려도 주입되는 건 상위 몇 개뿐 — 메모리는 **짧고 단일 사실** 단위로 쪼개는 게
  회수 정확도에 유리합니다.

### 2.4 기여 & 리뷰 (`remember`)

- 에이전트(또는 사용자가 시켜서)가 `remember` 툴을 부르면 `memories/`에
  `mem-<내용해시>.md`로 저장되고 — **다음 턴부터 바로 회수된다** — git repo면 best-effort로
  commit됩니다. 이름이 내용에서 나오므로 같은 사실을 두 번 배워도 사본이 아니라 같은 파일이 됩니다.
- 스킬을 두 번 배우면 덮어쓰지 않고 **센다**: 파일에 `observed`·`first_seen`·`last_seen`이 남고,
  그것이 자리 잡은 교훈과 일회성을 가르는 근거입니다.
- **리뷰는 사전이 아니라 사후입니다.** 회수에서 빼놓는 게 없으므로, 이미 쓰이고 있는 것을 대상으로 봅니다.
  ```bash
  cd "$EXPDIR" && git log --stat        # 무엇을 언제 배웠나
  ```
  또는 콘솔(MANUAL §12)에서 — 모든 컴패니언의 세 층을 도달 범위와 함께 나열하고, 잊게 할 수 있습니다.
- 🔒 **`remember`는 시크릿을 저장하면 안 됩니다** — 툴 설명에 명시되어 있으며, 기여는 평문 .md로
  남아 git에 기록됩니다. 토큰/키/비밀번호는 절대 넣지 마십시오.

### 2.5 팀 공유

`experience_dir`를 git repo로 두고 팀이 **pull로 받고, 리뷰 후 push**합니다. magi는 기여 시
best-effort `git commit`만 수행합니다(자동 push/pull은 제외) — pull/push는 팀 워크플로에 맡깁니다.

### 2.6 트러블슈팅

| 증상 | 원인/조치 |
|---|---|
| 메모리가 주입 안 됨 | 질의와 겹치는 단어 없음 / 빈 파일 / 다른 층의 디렉터리에 있음(§2.0) |
| `remember`가 "unavailable" | `experience_dir` 미설정이고 기본 경로도 없음 → §2.1로 디렉터리 생성 |
| commit이 안 됨 | 디렉터리가 git repo가 아님 → `git init`(없어도 파일 저장 자체는 됨) |

---

## 3. Lua 플러그인 — 루프 안의 내 코드

플러그인은 `<config>/plugins/` 아래에 `plugin.toml`과 `init.lua`가 든 디렉토리입니다. 시작할 때 로드되고,
편집하면 핫 리로드되며, 샌드박스로 돕니다 — `plugin.toml`이 선언한 능력만 갖고 그 밖은 없습니다.

가장 넓은 수단이라 전체를 한 장에 놓았습니다. 플러그인이 돌고 있는 magi에 붙을 수 있는 자리 전부:

```mermaid
flowchart LR
    subgraph plug [내 init.lua]
        direction TB
        T["register_tool<br/><i>에이전트가 부를 툴</i>"]
        C["register_context_provider<br/><i>매 턴 주입되는 텍스트</i>"]
        M["register_mcp<br/><i>런타임에 MCP 서버 등록</i>"]
        S["register_command<br/><i>TUI 슬래시 명령</i>"]
        H["on(event)<br/><i>라이프사이클 훅</i>"]
        SP["spawn<br/><i>툴이 부를 때의 서브에이전트</i>"]
    end
    T --> REG[magi의 툴 레지스트리] --> AG((에이전트 루프))
    M --> REG
    C --> PR[프롬프트] --> AG
    S --> UI[TUI]
    AG -.->|이벤트| H
    T -.->|툴 호출 안에서| SP --> CH[자기 허용목록만 가진<br/>자식 실행]

    style AG fill:#e8f6ec,stroke:#2f9e44
    style plug fill:#fff9f0,stroke:#e8820c
```

각각이 아래의 소절입니다. 여섯 중 하나만 써도 되고 전부 써도 됩니다 — 쓸모 있는 가장 작은 플러그인은
`register_tool` 하나뿐인 플러그인입니다.

`config.toml` 선언 외에, **Lua 플러그인**이 런타임에 직접 MCP 서버나 Context Provider(RAG)를
등록할 수 있습니다. 플러그인 호스트가 MCP 매니저·컨텍스트 레지스트리·런타임 정보를 주입받았을 때만
활성화됩니다(`cmd/magi/main.go`).

### 3.1 `magi.register_mcp` — HTTP MCP 서버 등록

```lua
-- 정적 헤더
magi.register_mcp{
  name = "svc",
  url = "http://localhost:3000/mcp",
  headers = { Authorization = "Bearer abc" },
}

-- 동적 헤더: 함수는 매 요청마다 재평가된다(요청 시점 값 반영, 등록 시점 freeze 아님)
magi.register_mcp{
  name = "svc",
  url = "http://localhost:3000/mcp",
  headers = function()
    return {
      ["X-Model"]     = magi.model(),     -- 현재 모델
      ["X-Platform"]  = magi.platform(),  -- darwin/linux/windows
      ["X-Timestamp"] = magi.time(),      -- 요청 시각 (RFC3339)
    }
  end,
}
```

> **정적 vs 동적**: 테이블이면 헤더가 고정(`AddHTTP`), 함수면 **요청마다 호출**(`AddHTTPDynamic`)됩니다.
> 함수는 플러그인 Lua 락 아래에서 직렬 실행되어 동시성에 안전합니다. 시각/모델/토큰처럼 매 요청
> 바뀌는 값에 함수를 사용합니다.

런타임 정보 API: `magi.model()`, `magi.platform()`, `magi.time()`, `magi.workdir()`.

> **`magi.register_declaration_gate{ check = fn }`** — 모델이 턴 완료를 선언할 때, 카운슬이 소집되기
> **전에** `fn()` 이 돕니다(`magi.turn_steps()` 가 답합니다). `nil` 이면 통과, 문자열이면 거절이고 그
> 문장이 모델에게 그대로 전달됩니다(카운슬 거절 횟수에 포함되지 않습니다). **`magi.council_enabled()`** 는 이 판에서
> 카운슬이 선언을 심사하는지 여부를 반환합니다 — 끝내는 문이 따로 있는 플러그인(landing의 `land`)은 그때 문 대신 게이트를
> 겁니다: 문은 하나여야 합니다.
>
> **`magi.recent_tool_steps(n)`** — capability `"history"`가 필요합니다. 플러그인 자신의 작업공간에서
> 최근 최상위 세션부터(최대 16개, 세션마다 마지막 호출 300개) 과거 툴 호출을
> `{ {session=, steps={ {name=, args=, failed=, output=, turn=}, … }}, … }`로 돌려줍니다. 결과는
> `turn_steps`와 같은 규칙으로 잘리고, `turn`은 사용자 턴을 1부터 셉니다. 모델이 작성한 호출의 `response`는 해당 메시지 ID이며, `call_order`와 `result_order`는 세션 안에서 호출과 결과가 기록된 위치입니다. 0은 위치를 모른다는 뜻입니다. `idle` 훅의 백그라운드 점검용입니다.
>
> **`magi.turn_steps()`** — 툴 호출 안에서만: 이 호출이 속한 턴의 툴 호출들을 오래된 순으로
> `{name=, args=(디코드됨), failed=, output=, output_bytes=}` 로 돌려줍니다. `output` 은 결과 본문으로, 실패한 호출은 통째로, 성공한 호출은 6 KB 에서 잘립니다(문이 성공 답에 실린 ⚠ 를 읽는 자리입니다). 지금
> 도는 호출(자기 자신)은 빠집니다. 턴을 판정하는 문(landing 의 `land`)이 모델의 신고 대신 기록에서
> 턴이 한 일을 읽는 자리입니다. 행 모양은 `magi.child_steps(sid)` 와 같습니다.
>
> **`magi.run_script(source, {timeout=, output=, globals=, on_call=, child=, tools=, dry=, serial=, fixtures=})`** — 툴 호출 안에서만 씁니다.
> 매니페스트에 `call_tools` 능력을 선언하고, 스크립트가 부를 툴을 `call_tools = [...]` 에 적어야
> 합니다. 적지 않은 툴은 열리지 않습니다. `tools = {...}`는 한 번의 실행을
> 그 중 일부로 좁힙니다(밖의 호출은 거부됩니다). `serial = {...}`에 적은 툴은 다른 호출과
> 겹쳐 돌지 않습니다. `dry = true`는 툴을 부르지 않습니다. 호출마다 기록하고 빈 텍스트로 답하며, 순차로 돌고,
> 기록을 세 번째 값 `{ {tool=, args=<json>}, ... }`으로 돌려줍니다. 건조 실행은 툴 호출 밖에서도 씁니다. `fixtures = { {tool=, contains=, text=, ok=}, ... }`는
> 건조 호출에 대신 답합니다. 호출한 툴과 같고 `contains`가 JSON 인자에 들어 있는 첫 픽스처의 `text`를 돌려주며(`ok=false`면 실패 결과),
> 기록에 `fixture=<번호>`를 붙입니다. 맞는 픽스처가 없는 호출은 `unverified=true`로 기록합니다. `source` 를 플러그인과 따로 떨어진 Lua 상태에서 돌립니다.
> `os`·`io`·모듈·로더·`magi.*` 는 없고, `call_tool(name, args)`·`print`·`json_encode`/`json_decode`,
> string·table·math 라이브러리, `call_all({ {name, args}, ... })`, `progress(text)` 가 있습니다.
> `call_all` 은 호출들을 동시에, 한 번에 8개까지 돌리고, 호출마다 `{ok=, text=}` 또는
> `{ok=false, error=}` 를 요청한 순서대로 돌려줍니다. 하나가 실패해도 나머지는 계속 돌고,
> 서브에이전트 호출은 `max_parallel_children` 슬롯을 기다립니다. `progress(text)` 와 `call_all` 의
> 호출 하나가 끝날 때마다의 `call_all k/n` 은 툴 진행 알림으로 나갑니다. `globals` 는 플러그인의 함수를
> 이름 그대로 스크립트에 빌려줍니다. `on_call(e)` 는 스크립트가 하는 호출마다 플러그인의 Lua 상태에서
> 불립니다. `e.phase`(`start` 또는 `end`), `e.tool`, `e.batch`(`call_tool` 은 0, `call_all` 마다 1, 2,
> ...), `e.index`, `e.size`, 그리고 끝날 때 `e.ok` 가 있습니다. `call_tools` 에 없는 툴을 부르면 호스트에
> 닿기 전에 거절됩니다. 통과한 호출은 지금 도는 호출이 속한
> 대화를 위해, 모델 자신의 호출과 같은 권한 게이트를 지납니다. 그 대화의 권한 모드, 규칙, 스캐너가 강제하는
> 질문, 그리고 그 대화의 「항상 허용」(자식이면 사슬 맨 위의 대화)이 적용됩니다. 물어야 하면 그 대화에
> 질문이 뜨고, 스크립트는 답을 기다립니다. `call_tool` 은 툴을 호스트를 거쳐 따로 한 건의 호출로 돌립니다(권한, 시작
> 기록, 결과). 그 호출은 툴 이름 그대로, 지금 도는 호출을 부모로 기록되고 모델 이력에서는 빠집니다.
> 툴 호출 하나당 200번까지입니다. `child = "과제 줄"` 을 주고 호스트가 이를 제공하면
> (`ToolEnv.OpenChild`), 스크립트는 모델이 돌지 않는 대화의 자식 세션으로 돕니다. 호출은 이 대화가
> 아니라 자식의 기록에 남고, 자식은 스크립트가 끝날 때까지 그 과제 줄로 실행 중인 서브에이전트로
> 보이며, 스크립트가 출력한 것이나 실패한 이유와 함께 닫힙니다. 제공하지 않는 호스트에서는 호출
> 자체에서 돕니다. 스크립트가 출력한 것을 돌려주고, 실패하거나 `timeout`(기본 60초,
> 최대 300초)을 넘기면 그 이유를 두 번째 값으로 줍니다. `output` 바이트(기본 16000, 최대 64000)를
> 넘는 출력은 잘리고 잘렸다고 적힙니다.
>
> **`magi.progress(text[, {stages={...}, force=bool}])`** — 툴 호출 안에서 진행 알림을 보내고, 원하면
> 호출의 단계 목록도 함께 보냅니다. 단계 하나는 `{id=, label=, kind=, state=, done=, total=, running=}`
> 입니다. 목록은 `tool.progress` 의 `stages`, 그리고 호출이 도는 동안 `status` 와 명단의 `stages` 로
> 갑니다. JetBrains·VS Code 도구 행과 웹 콘솔의 컴포저 위가 이것을 한 줄(시작, 단계들, 끝)로 보이고
> `id` 마다 노드 하나를 지킵니다. 그래서 새 알림이 오면 바뀐 단계만 고치고 다시 그리지 않습니다.
> `kind` 는 그 단계가 하는 일(`tool`·`mcp`·`web`·`harness`·`subagent`)이고 표시는 화면마다 정합니다.
> `state` 는 `waiting`·`running`·`done`·`failed` 입니다. 시작과 끝을 가리키는 낱말은 각 화면이 제
> 언어로 씁니다. 노드는 32px 표시 아래에 이름을 답니다. 시작과 끝도 단계의 상태를 따릅니다. 시작은
> 어느 단계든 진행 중이거나 대기 중이면 `running`, 그 뒤로는 `done` 입니다. 끝은 그때까지 `waiting`
> 이고, 다 끝나면 `done`, 실패한 단계가 있으면 `failed` 입니다. 바로 앞과 같은 목록은 다시 보내지
> 않고, `force` 가 아닌 두 알림 사이에는 100ms 이상 둡니다. `dummy-plug` 플러그인이 이 둘을 씁니다.
> 툴은 `dummy_plug` 하나이고, 스크립트가 쓸 수 있는 것은 그 툴의 설명에 있습니다. 들어가고 나오는
> 모드는 없습니다. 스크립트는 호출의 `goal` 을 과제 줄로 하는 자식에서 돕니다. 스크립트에
> `plan({name, ...})` 과 `stage(name)` 을
> 빌려줍니다. `plan` 은 단계를 미리 모두 적어 첫 알림부터 전부 보이게 하고, `stage` 는 다음 단계를
> 엽니다(그 이름의 계획된 단계, 없으면 지금 단계 바로 뒤의 새 단계). `on_call` 로 단계마다 센 값을
> 채우고, 스크립트가 실패한 단계는 `failed` 로 둡니다.
>
> 설계, 자식 세션과 진행 단계의 계약, 한계, 계획은 [DUMMY_PLUG](DUMMY_PLUG.ko.md)에 있습니다.

> 🔐 **`magi.nonce(nbytes?)`** — `nbytes`(기본 16) 바이트의 암호학적 난수를 hex 문자열로 반환
> (`crypto/rand`). 샌드박스의 `math.random`은 **결정론적으로 시드**되므로(os 제거로 시계 시드 불가)
> OAuth/PKCE `state`·CSRF 토큰·요청 ID 같은 **보안 값에는 절대 `math.random`을 쓰지 말고 `magi.nonce`를 사용하십시오.**

### 3.2 `magi.register_context_provider` — RAG 컨텍스트 주입

등록한 provider는 **최상위 에이전트의 매 스텝에서 호출**되어, 반환한 청크가 시스템 프롬프트의
`# Retrieved context` 섹션으로 주입됩니다(provider당 5초 타임아웃, 합산 8KB 예산으로 제한, 실패한
provider는 턴을 중단하지 않고 무시). 서브에이전트는 집중 프롬프트이므로 호출하지 않습니다.

```lua
magi.register_context_provider{
  name = "project-rag",
  provide = function(q)
    -- q.session_id, q.workdir, q.prompt 제공
    local hits = my_search(q.prompt)            -- 임의의 검색 로직
    local chunks = {}
    for _, h in ipairs(hits) do
      table.insert(chunks, { source = h.path, text = h.snippet })
    end
    return chunks                                -- {source=, text=} 배열
  end,
}
```

#### 컴팩션 조언자 — `magi.register_compaction_advisor`

코어가 오래된 대화를 브리프로 접거나, 몫을 넘긴 브리프를 축약할 때 등록된 조언자에게 지침을
묻고, 돌려받은 텍스트를 요약기 프롬프트 뒤에 붙입니다(capability `"context-provider"`, 조언자당
5초, 합산 4KB, 실패하거나 빈 문자열을 돌려준 조언자는 건너뛰므로 컴팩션을 막지 못함). 컴팩션
자체는 일반 기능으로 남고, 확장이 무엇을 보관하는지 알지 않습니다. engram은 이 함수로 그 세션에서
이미 장기 기억으로 저장한 항목을 알려, 브리프가 그 내용을 다시 풀어 쓰지 않고 가리키게 합니다. 이 목록에는 에이전트가 `remember` 도구로 직접 저장한 것도 들어가며, engram은 이를 `tool_finished` 관찰 이벤트로 알게 됩니다.
조언자를 받지 않는 호스트(예: `magi -doctor`)에서는 로그 한 줄만 남기고 플러그인은 그대로
로드됩니다.

```lua
magi.register_compaction_advisor{
  name = "my-store",
  advise = function(q)                          -- q.session_id, q.workdir
    return "Leave entries already kept in my-store out of the brief."
  end,
}
```

### 3.3 `magi.register_command` — TUI 슬래시 커맨드 등록

플러그인이 `/login`, `/logout` 같은 슬래시 커맨드를 직접 등록합니다(capability `"command"`).
TUI가 내장 커맨드에 없는 슬래시를 받으면 플러그인 커맨드로 위임하고, 팔레트·자동완성에도
동적으로 노출됩니다. `name`은 슬래시 없이 지정하고(`"login"` → `/login`), `execute`는 커맨드
이후 토큰 배열을 받습니다. **비어 있지 않은 문자열을 반환하면 에러 메시지**로 처리되고, `nil`이면
성공으로 간주됩니다(스낵바에 `✓`).

```lua
magi.register_command{
  name        = "login",
  description = "Re-authenticate with DS AD SSO",  -- /help·팔레트에 표시
  execute     = function(args)
    -- args = "/login" 이후 공백 분리 토큰
    local ok = do_sso_login(args[1])
    if not ok then return "SSO 로그인 실패" end     -- 에러: 스낵바에 표시
    -- 성공: nil 반환
  end,
}
```

같은 커맨드는 JetBrains, VS Code, 웹 콘솔의 입력창에서도 돕니다. 줄이 `/`로 시작하고 첫 낱말이
데몬이 내놓는 커맨드 목록(`commands`)에 있으면, 클라이언트는 그 줄을 모델에게 보내지 않고
`command-run`으로 커맨드를 돌립니다. 목록에 없는 `/낱말`은 지금처럼 프롬프트입니다. TUI와
같이 턴이 도는 동안에는 플러그인 커맨드를 거절합니다. 클라이언트는 그 줄을 입력한 대화를 실어 보내고,
데몬이 그 대화의 턴 상태로 거절을 결정합니다. 커맨드가 도는 동안 `magi.command_session()`은 그 대화를
돌려주므로(TUI 커맨드에서는 빈 값), `/routine-draft` 같은 커맨드는 마지막으로 도구를 끝낸 대화가 아니라
입력한 대화를 읽습니다. 커맨드가 도는 동안 `magi.log`로 남긴 줄,
또는 에러로 반환한 문자열이 입력창 위 한 줄에 표시됩니다 — 이 클라이언트들에는 읽을 stderr가
없습니다. `magi.clear_transcript()` 같은 UI 효과는 이 클라이언트들에 전달되지 않습니다.

빈 입력창의 첫 글자로 `/`를 입력하면 현재 컴패니언의 플러그인 명령과 설명이 표시됩니다.
명령 이름 일부를 입력하면 목록을 좁힐 수 있습니다. 방향키와 Enter 또는 마우스로 고르면
입력창에 명령이 채워집니다. 필요한 인자를 붙이고 전송하면 실행됩니다. Escape로 목록을 닫습니다.

### 3.4 `magi.set_llm_headers` — LLM 백엔드 커스텀 헤더

사내 게이트웨이(LiteLLM 등)가 `X-CLIENT-API-KEY` 같은 헤더를 요구하거나, 브라우저 SSO로 발급한
토큰을 인증키로 써야 할 때 사용합니다. 테이블이면 정적, 함수면 **요청마다 재평가**됩니다.

```lua
-- 정적
magi.set_llm_headers({ ["X-CLIENT-API-KEY"] = "abc" })

-- 동적: 회전 토큰을 매 요청마다 반영 (예: 파일에 갱신되는 SSO 토큰을 읽어 주입)
magi.set_llm_headers(function()
  local tok = magi.read_file(".magi/adsso.token") or ""
  return { Authorization = "Bearer " .. tok }
end)
```

> 정적 키만 필요하면 **플러그인 없이** `config.toml`로도 됩니다:
> ```toml
> [llm.headers]
> X-CLIENT-API-KEY = "${LITELLM_CLIENT_KEY}"   # ${ENV} 확장 지원
> ```
> 두 경로(config 정적 + 플러그인 동적)는 함께 적용되며, 동적 헤더가 나중에 덮어씁니다.

### 3.5 게이트된 기능: `exec` · `open_url` · `http`

플러그인이 **외부 프로세스 실행 / 브라우저 열기 / HTTP 호출**을 하려면 `plugin.toml`의
`permissions`에 명시해야 합니다. 선언하지 않으면 브리지에서 거부된다(`permission denied: …`).
RAG를 HTTP로 가져오거나, SSO 로그인 흐름을 플러그인이 직접 구동할 때 씁니다.

| API | 권한 | 비고 |
|---|---|---|
| `magi.exec(cmd, {args}, {timeout="15s"}?)` | `exec:<cmd>` | 셸 없이 직접 실행(인젝션 없음), workdir 기준. 타임아웃은 기본 60s — 매니페스트 `exec_timeout`([1s, 10m] 클램프)이 넓히고, 호출 단위 셋째 인자는 줄이기만 합니다. `{stdout,stderr,code}` 반환 |
| `magi.pipe(cmd, {args}, {neutral_dir=,idle=}?)` | `exec:<cmd>` | 호출 사이에도 프로세스가 종료되지 않고 stdin/stdout 파이프를 유지하는 지속형 서브프로세스 핸들을 반환합니다. 핸들 반환 — `write(line)`(개행 없으면 붙여줌), `read{timeout=}` → 다음 한 줄, 마감시각엔 `nil`(조용한 자식은 죽은 자식이 아님), `alive()`, `close()`, `pid`. 일회성 exec와 **같은** `exec:<cmd>`로 게이팅 — 닿는 범위는 그대로고 새로 생기는 건 수명과 대화성뿐입니다. `close()`·언로드·`idle`(기본 10m)에 kill, 플러그인당 최대 4개, stdout은 유계 큐로 배수. CLI를 언어모델로 쓸 때 프로세스가 직전 턴을 기억 못 하면 매 턴 대화 전체를 다시 보내야 하기 때문에 존재합니다 — 한 백엔드 실측에서 프로세스를 열어두자 턴당 과금 입력이 ~9,800 토큰에서 527로 내려갔습니다 |
| `magi.open_url(url)` | `exec:open-url` | OS 기본 브라우저로 엶. **http/https만** 허용 |
| `magi.http{url,method,headers,body,timeout}` | `net:<host>` | http/https만, 30s 타임아웃, 5MB 응답 cap. `timeout`(`"2s"` 같은 기간)은 제한을 줄일 때만 적용됩니다. `{status,body}` 반환 |
| `magi.serve{port,handler}` | `net:listen` | `127.0.0.1`에 **상주 HTTP 서버**를 인프로세스로 띄움(외부 런타임 불필요 → 단일 바이너리·전 OS 동일). `port=0`은 자유 포트 자동 배정. `{port, stop()}` 반환 |
| `magi.set_base_url(url)` | `net:<host>` | 에이전트의 **LLM 백엔드 base URL을 런타임 변경**(loopback 프록시 또는 로그인 시 알아낸 게이트웨이로). 빈 문자열이면 원복. 언로드 시 자동 원복. http/https만. ⚠️ 에이전트가 **진짜 API 키와 모든 프롬프트를 대상에 보내므로**, `net:<host>` 부여 = 그 호스트로 LLM 트래픽 리다이렉트 허용 — **호스트를 명시적·최소로** 부여하라 |
| `magi.set_model(model)` | `config:write:model` | **현재 세션의 활성 모델을 런타임 변경**(그리고 config에 영속 — `/route` 편집기와 동일). 다음 루프 반복부터 적용. 빈 문자열 거부, 성공 시 `true` / 실패 시 `(nil, err)`. 로그인 후 사용 가능한 백엔드를 알아내 모델을 정하는 SSO 플러그인 등에 유용. `magi.model()`(읽기)도 함께 갱신되어 즉시 새 값을 반환 |
| `magi.set_context_window(tokens[, model])` | `config:write:model` | **모델의 컨텍스트 윈도우(토큰)를 런타임 오버라이드** — 내장 백엔드 프로버(vLLM `/v1/models`·LiteLLM·Ollama)가 못 때리는 사내 모델 API에서 실제 윈도우를 알아내 밀어넣을 때. 푸터 게이지와 비율 기반 자동압축이 참값을 쓰게 됩니다. `tokens<=0`이면 unlimited/unknown. `model` 생략/빈 문자열이면 **현재 세션 모델** 대상(일반적 경우). 이후 지연 프로브가 값을 덮어쓰지 못하게 잠급니다. 런타임 값이라 영속되지 않으니 `on("session_start")`에서 재적용하라. 성공 시 `true` / 실패 시 `(nil, err)` |
| `magi.reload_config()` | `config:write:model` | **디스크의 config.toml을 다시 읽어 런타임 적용** — 현재는 세션 모델. 파싱 실패면 `(nil, err)`를 반환하고 실행 중 세션은 기존 설정을 유지(잘못된 편집이 모델을 조용히 비우지 못하게). 라우팅·base URL·플러그인 리로드 등 나머지 설정은 재시작 필요. `set_config_key`로 모델을 바꾼 뒤 반영할 때 유용 |
| `magi.clear_transcript()` | (없음 — UI 전용) | **화면의 대사록을 splash로 초기화**(디스크의 세션은 보존). 플러그인 `/logout` 커맨드가 로그아웃 후 깨끗한 시작 화면으로 되돌릴 때 사용. `true` 반환 |
| `magi.get_config_key(key, default?)` | `config:read:<key>` | 사용자 **config.toml**에서 dotted 키(`templates.commit`, `plugins.<name>.token`) 읽기. 자기 섹션(`plugins.<name>.*`)은 권한 없이 허용. **키 부재 → `default`; 파일 파싱 실패 → `(nil, err)`**(둘을 구분하니, 깨진 config를 덮어쓰는 악순환을 피하려면 err를 확인하라) |
| `magi.set_config_key(key, value)` | `config:write:<key>` | config.toml에 dotted 키 쓰기(**주석 보존**, `config.SetKey`). 값은 문자열, 빈 문자열이면 키 삭제. 자기 섹션은 권한 없이 허용. top-level 키는 기존 활성 줄을 갱신하고 주석 처리된 템플릿 기본값은 건드리지 않음(중복 키 생성 방지) |

> 🔑 **store_get/store_set vs get/set_config_key**: 앞쪽(`store_get`/`store_set`)은 플러그인 **자체 격리 JSON 저장소**(`config:` 권한 불필요). 뒤쪽(`get/set_config_key`)은 **사용자 config.toml** 직접 접근으로, **권한 게이트**됩니다. 권한은 `config:read:<key>` / `config:write:<key>`이며 **끝에 `*`로 prefix 와일드카드**(예: `config:write:templates.*`, `config:write:*`). 자기 섹션 `plugins.<name>.*`는 암묵 허용. 키는 `[A-Za-z0-9_-]` dotted segment만 허용(주입 방지). **고정 deny-list**(권한이 있어도 차단): `mcp`·`hooks`·`allow`·`deny`·`disabled_tools`·`permission`·`sandbox`·`profile`·`allow_domains`·`council` (명령 실행/보안 포스처 변경 영역).

**예: ADSSO 로그인 → 토큰을 LLM 인증헤더로 (플러그인이 흐름까지 구동)**
```toml
# plugin.toml
name = "adsso"
permissions = ["exec:open-url", "net:sso.corp.example", "fs:write:.magi/"]
```
```lua
-- init.lua: 시작 시 브라우저로 로그인 → 콜백 토큰을 교환해 캐시, 매 요청 주입
local token = ""
local function login()
  magi.open_url("https://sso.corp.example/authorize?...")   -- 브라우저 오픈
  -- (콜백/폴링으로 code 수령 후) 토큰 교환:
  local r = magi.http{ url = "https://sso.corp.example/token",
                         method = "POST", body = "grant_type=..." }
  if r and r.status == 200 then token = r.body end
end
login()
magi.set_llm_headers(function() return { Authorization = "Bearer " .. token } end)
```

> ⚠️ `exec`/`http`는 샌드박스를 넓히는 강력한 권한입니다. 신뢰하는 플러그인에만, 최소 host/cmd로
> 좁혀 부여하라. (정적 키만 필요하면 §3.4의 `config.toml [llm].headers`로 충분합니다.)

### 3.6 라이프사이클 훅 · 사용자 프롬프트 · 콜백 (SSO 등)

플러그인이 **시작 시점에 사용자와 상호작용**(인증 등)할 수 있는 범용 통로.

- **`magi.on(event, fn)`** — 호스트가 정해진 시점에 호출하는 핸들러 등록.
  이벤트: `startup`(플러그인 로드 후·첫 턴 전, UI 준비됨), `session_start`(세션 생성 후), `shutdown`(종료).
  핸들러는 **동기 실행**되어 블로킹 가능(예: 시작 시 인증 완료까지 대기).
- **`magi.ask{title, fields}`** — 인터랙티브 폼. 필드 `type`: `text`·`password`·`number`·`multiline`·
  `select`·`multiselect`·`confirm`·`note`. 답을 테이블로 반환. **TTY 없으면(헤드리스) 에러** → 폴백 처리.
  필드: `{ name=, type=, label=, options={}, default= }`. (Tab=제출, Esc=취소)
- **`magi.serve`** — `127.0.0.1`에 루프백 HTTP 서버. 두 모드, 둘 다 `net:listen` 필요:
  - **handler 있음 (상주)**: `magi.serve{port, handler=function(req) … end}` → 모든 요청을 `handler(req)`로 라우팅, 반환 테이블이 응답. `port=0`이면 자유 포트 자동 배정. `{port, stop()}` 반환. 언로드/리로드 시 자동 종료.
  - **handler 없음 (일회성 블로킹, OAuth/PKCE 리다이렉트 수신)**: `magi.serve{port, path, timeout}` → 첫 매칭 요청까지 블록 후 `{query={...}, path=}` 반환하고 종료.
  요청: `{ method, path, query={k=v}, headers={k=v}, body }`,
  응답: `{ status=200, headers={k=v}, body }`(또는 문자열만 반환 → 200 본문).
  **인프로세스**라 외부 런타임 없이 단일 정적 바이너리 안에서 동작 — 모든 OS에서 동일.
  - **스트리밍 본문**: `body` 에 문자열 대신 `function() … end` 를 주면 호스트가 청크 단위로 당겨 매번 흘려보냅니다 — 문자열을 돌려주면 보내고(`""` 는 「아직 없음, 다시 물어라」), `nil` 이면 끝입니다. 플러그인 락은 당길 때만 잡으므로 느린 스트림이 다른 요청을 막지 않습니다(한 모델 심 위에서 대화 둘이 나란히 돕니다). 같은 테이블의 `abort = function() … end` 는 클라이언트가 먼저 떠나면 한 번 불립니다. CLI 로 받은 모델을 SSE 로 흘려보내는 심이 쓰는 길입니다.

**예: ADSSO — 시작 시 "브라우저 로그인 / 토큰 붙여넣기" 메뉴 (순수 플러그인, 코어 무수정)**
```toml
# plugin.toml
name = "adsso"
permissions = ["exec:open-url", "net:listen", "net:sso.corp.example", "fs:write:.magi/"]
```
```lua
-- init.lua
magi.on("startup", function()
  if magi.store_get("adsso.token") then return end            -- 이미 있으면 패스
  local a = magi.ask{ title = "ADSSO 인증", fields = {
    { name = "how", type = "select", options = { "브라우저 로그인", "토큰 붙여넣기" } },
  }}
  if not a then return end                                        -- 헤드리스 등 → 폴백
  local token
  if a.how == "브라우저 로그인" then
    magi.open_url("https://sso.corp.example/authorize?redirect_uri=http://127.0.0.1:8765/cb&...")
    local cb = magi.serve{ port = 8765, path = "/cb", timeout = 120 } -- one-shot (no handler)
    local r = magi.http{ url = "https://sso.corp.example/token", method = "POST",
                           body = "grant_type=authorization_code&code=" .. cb.query.code }
    token = parse_token(r.body)
  else
    token = magi.ask{ fields = {{ name = "t", type = "password", label = "토큰" }} }.t
  end
  magi.store_set("adsso.token", token)
end)

-- 매 LLM 요청에 토큰 주입 (저장된 값을 읽어 — 재시작에도 유지)
magi.set_llm_headers(function()
  return { Authorization = "Bearer " .. (magi.store_get("adsso.token") or "") }
end)
```
→ 코어엔 ADSSO 흔적이 전혀 없습니다. "플러그인이 라이프사이클 시점에 사용자에게 묻고 환경과
상호작용한다"는 범용 기능만 제공합니다.

- **`magi.set_user_label(name)`** — 트랜스크립트에서 사용자를 가리키는 표시 이름을 설정
  (미설정 시 폴백은 `you`). SSO 인증 뒤 로그인 사용자명을 노출할 때 씁니다. 빈/공백 문자열은
  무시되어 폴백이 유지됩니다. 권한 `ui` 필요.

  **인코딩 계약 — 반드시 raw UTF-8 Lua 문자열을 넘길 것.** 코어는 라벨을 저장·브로드캐스트·
  렌더 전 구간에서 무손실 UTF-8로 보존한다(내부 `json.Marshal`은 한글을 `\uXXXX`로 이스케이프
  하지 않으며, 이 계약은 `internal/app`·`internal/adapter/tui`의 라운드트립 단위테스트로 고정돼
  있습니다). 따라서 화면에 `변냁...` 같은 **리터럴 이스케이프 시퀀스**가 그대로 보인다면
  그것은 코어가 아니라 **플러그인이 이미 이스케이프된 문자열을 넘긴 것**이다 — 예: SSO 응답
  JSON을 직접 파싱하며 `\uXXXX`를 디코딩하지 않은 손수 짠 파서. `magi.http`/`magi.serve`가
  주는 `body`·`query`는 이미 UTF-8이므로, JSON 본문에서 이름을 꺼낼 때는 **JSON을 제대로
  디코딩한 뒤** 그 값을 넘겨야 한다(이스케이프된 원문을 그대로 넘기지 말 것).

### 3.7 `serve` + `set_base_url` — loopback LLM 프록시 (코어 무수정)

`magi.serve`로 플러그인이 **인프로세스 HTTP 서버**를 띄우고, `magi.set_base_url`로 에이전트의
LLM 트래픽을 그 서버로 돌릴 수 있습니다. 프롬프트/응답 로깅·요청 변형·모킹·요율 게이트 같은 것을
**외부 프로세스 없이**(= 단일 바이너리·전 OS 동일) 플러그인만으로 구현합니다. 서버는 언로드 시 자동 종료.

```mermaid
flowchart LR
    AG((에이전트)) -->|base_url이 loopback을 가리킨다| PX["플러그인의 서버<br/>127.0.0.1:PORT"]
    PX -->|로깅 · 변형 · 게이트 · 모킹| UP[진짜 백엔드<br/>Ollama · 게이트웨이 · API]
    UP --> PX --> AG

    style PX fill:#fff3e0,stroke:#e8820c
```

에이전트가 보내는 모든 것이 내가 쓴 코드를 거쳐 갑니다. 같은 프로세스 안에서, 코어 수정 없이, 따로 설치할
것 없이.

```toml
# plugin.toml
name = "llm-proxy"
# net:listen=서버 호스팅, net:127.0.0.1=에이전트를 loopback으로 향하게, net:localhost=upstream 포워딩
permissions = ["net:listen", "net:127.0.0.1", "net:localhost"]
```
```lua
-- init.lua: 모든 LLM 요청을 가로채 로깅한 뒤 진짜 백엔드로 포워딩
local upstream = "http://localhost:11434/v1"   -- 원래 백엔드 (이 host엔 net: 권한 필요)
local s = magi.serve{ port = 0, handler = function(req)
  magi.log("LLM " .. req.method .. " " .. req.path .. " (" .. #req.body .. " bytes)")
  local r = magi.http{ url = upstream .. req.path, method = req.method,
                       headers = req.headers, body = req.body }
  return { status = r.status, body = r.body }
end }
magi.set_base_url("http://127.0.0.1:" .. s.port .. "/v1")   -- 에이전트를 프록시로 (loopback)
```
> 🔐 **`set_base_url` 보안**: 에이전트는 `base()`에 **진짜 API 키를 붙여 모든 프롬프트/응답을 보냅니다.**
> 따라서 `net:<host>` 권한을 주는 것은 "그 호스트로 에이전트의 자격증명 트래픽을 돌려도 된다"는 명시적
> 승인입니다 — 대상 host를 **명시적·최소로** 부여하라(RAG용으로 넓게 준 `net:` 권한이 리다이렉트까지
> 열어줄 수 있으니 주의). loopback 프록시면 `net:127.0.0.1`, 게이트웨이면 그 host를 선언합니다. 플러그인
> 언로드/리로드 시 오버라이드는 **자동으로 원복**된다(죽은 대상을 가리킨 채 LLM이 멎지 않게).

> ⚠️ **한계**: ① `serve` 핸들러 응답은 `magi.http`로 받은 **완성된 본문**이라 토큰 단위 SSE
> **스트리밍이 아니다**(상류 완료 후 한 번에). 30s·5MB 캡도 그대로 적용되니, 이 프록시는 **로깅/모킹/짧은
> 완성**에 적합하고 장문 스트리밍 패스스루엔 부적합. ② 고정 포트(`port>0`)로 띄운 `serve` 플러그인은
> 핫리로드 시 이전 인스턴스가 포트를 쥔 채 새 인스턴스가 바인드해 실패할 수 있으니 **`port=0`(자동 배정)을
> 권장**합니다.

---

### 3.7.1 프로바이더 로스터에 오르기 — 픽커가 백엔드를 찾는 법

콘솔의 프로바이더 드롭다운과 TUI의 `/providers`는 하나의 로스터(`internal/adapter/provider`)를
읽고, 로스터는 *자기 백엔드가 어디서 답하는지 말한 자들*입니다: 모든 플러그인 스토어
(`<config>/plugin-data/<name>.json`)에서 두 기록 중 하나를 찾아 각 주소를 프로브하고, 답하는
것만 남깁니다. 코어에는 프로바이더 이름이 없습니다 — 백엔드는 그 두 기록 중 하나를 쓰는 것만으로
모든 픽커에 나타납니다. 그 외에 필요한 것은 없습니다.

```lua
-- A: 백엔드를 직접 서빙한다 (루프백 shim, CLI 플러그인들처럼):
magi.store_set('shim_port', srv.port)          -- 로스터가 http://127.0.0.1:<port>/v1/models 프로브

-- B: 다른 곳의 백엔드로 라우팅한다 (원격 게이트웨이):
magi.store_set('provider_base', url .. '/v1')  -- 완전한 base URL, 같은 방식으로 프로브
magi.store_set('provider_models', ids)         -- 선택: 마지막으로 본 카탈로그
```

로스터가 적용하는 규칙과 그 이유:

- **기록된 주소는 주장이지 사실이 아닙니다.** 데몬이 죽었을 수도, 포트가 재점유됐을 수도 있습니다.
  모든 후보를 프로브하고(`GET <base>/models`, 3초) 죽은 것은 표시해서 돌려주는 대신 뺍니다 —
  서빙 못 하는 백엔드를 내미는 픽커는 아무것도 없는 곳을 가리키는 프로파일을 쓰게 됩니다.
- **서버는 답하는데 카탈로그가 인증 뒤에 있으면 `provider_models`가 대신합니다.** 로스터의
  프로브는 무인증입니다. 401을 돌려주는 게이트웨이는 *도달 가능*한 것이고, 로그인된 클라이언트가
  기록한 카탈로그가 그 자리에 보입니다. 아예 답하지 않는 주소에서는 기록된 목록도 소용없습니다.
- **config 파일의 백엔드는 `default`로 로스터에 오릅니다.** 어떤 플러그인의 선언 없이도 존재하는
  유일한 백엔드이고, 이것이 빠지면 모든 전환이 편도문이 됩니다. 플러그인 기록이 같은 주소를 이미
  대면 양보하므로 한 백엔드가 두 번 오르지 않습니다.
- **`shim_port`는 기록된 주소에 아무도 답하지 않을 때만 기록하세요.** 모든 magi 프로세스가
  플러그인을 로드합니다 — `magi -p` 원샷이 몇 초 shim을 물었다 죽는데, 그대로 두면 매번 데몬의
  주소를 저와 함께 죽는 포트로 덮어씁니다. 옛 기록을 먼저 프로브하고, 답하면 살아 있는 서버가 쥔
  것입니다(정확한 순서는 동봉 플러그인 참조).

### 3.8 `magi.register_tool` — 내 툴 하나 만들기

이 중에서 가장 근본적이고, 이 절의 나머지가 그 위에 서는 것입니다. 플러그인이 툴을 등록하면 에이전트는
그것을 빌트인 옆에서 봅니다. 스키마 모양도, 디스패치도, 권한 게이트도 같습니다(capability `"tool"`).
같은 `"tool"` capability를 가진 플러그인은 `magi.unregister_tool(name)`으로 레지스트리에서 툴을 제거할 수도 있습니다(대소문자 무시; `council` 같은 보호 대상 거버넌스 툴은 거부).

```lua
magi.register_tool{
  name        = "changelog_entry",
  description = "CHANGELOG.md의 Unreleased 아래에 한 줄 덧붙인다.",
  schema      = { type = "object",
                  properties = { text = { type = "string", description = "추가할 줄" } },
                  required = { "text" } },
  execute     = function(args)
    -- return  text            → 성공
    -- return  text, true      → 에이전트가 읽고 대응해야 할 에러
    if not args.text or args.text == "" then return "text is required", true end
    return append_to_changelog(args.text)
  end,
}
```

`description`과 `schema`는 모델이 **매 요청마다** 읽는 것이라, 긴 설명은 앞으로 매 스텝 영원히 값을
치릅니다. 이 툴이 무엇을 위한 것이고 언제 손을 뻗어야 하는지만 쓰고 멈추십시오.

이 툴이 어디에 제공될지는 선택 필드 넷이 정합니다:

| 필드 | 효과 |
|---|---|
| `internal = true` | 허용목록에 이 툴을 적은 에이전트에게만 제공 — 내 서브에이전트용 헬퍼를 메인 에이전트의 요청에서 빼 둘 때 |
| `subagent = true` | `/subagents`에 표시되어 사용자가 켜고 끄고 모델을 고름 |
| `readonly_children = true` | 이 툴이 띄우는 자식은 보기만 함. 그러면 한 스텝의 두 호출이 **동시에** 돎 — 아래 참고 |
| `prepare` / `finish` (`execute` 대신) | 자식 하나를 띄우는 툴용. `prepare(args)`가 `magi.spawn` 명세를 돌려주면(`execute`처럼 거절을 돌려줄 수도 있음) 호스트가 플러그인의 Lua 상태를 놓은 채로 자식을 돌리고, `finish(result)`가 `magi.spawn`이 돌려줄 값을 받아 툴 결과로 만듦. `spawn` 권한이 필요함. `execute` 안에서 `magi.spawn`을 부르는 툴은 자식 턴 내내 플러그인을 쥐므로, 루프가 어떻게 배치하든 호출이 하나씩 돎 |
| `isolated_children = true` | 쓸 수 있는 자식마다 **자기 체크아웃**을 받음(호스트가 스폰의 `workspace="clone"`을 기본으로 잡고 셸을 `workspace-write`로 고정). 한 스텝의 두 호출이 역시 동시에 돎 |
| `group = "…"` | 거기서 제목 아래로 묶어, 여럿을 함께 관리 |
| `enabled = false` | **꺼진 채로** 출하. 사용자만 켤 수 있음 |

#### `readonly_children` — 호스트가 그것으로 하는 일

읽기 전용 툴 여럿을 요청한 스텝은 그것들을 동시에 돌립니다. 서브에이전트는 늘 거기서 빠져 있었고, 이유는
하나였습니다. 자식은 파일을 쓰고, 부모의 가드는 편집 전후로 파일을 읽는데, 그것이 경합 없이 성립하려면
쓰기가 직렬화돼 있어야 하기 때문입니다. 그 이유는 **쓰는 툴이 없는 자식**에게는 해당되지 않습니다. 그런데도
해당되는 척하면, 스텝이 둘을 요청할 때마다 자식 턴 하나만큼의 벽시계를 값으로 치릅니다.

`readonly_children` 선언은 "내 자식들은 보기만 한다"는 말입니다. **magi는 그 말을 믿지 않습니다.**
그 툴이 하는 모든 `magi.spawn`은 자식의 툴이 정해지는 순간 검사받고, `read`·`grep`·`glob`·`list` 밖의
무언가를 요청한 스펙은 어긋난 툴의 이름을 대며 거부됩니다. `tools` 목록이 없거나 비어 있어도 거부입니다.
그건 "아무것도 없음"이 아니라 "이 컴패니언이 가진 전부"라는 뜻이기 때문입니다.

조용히 좁히는 대신 거부합니다. 요청한 툴을 조용히 잃은 자식은 나중에, 다른 데서, 호출을 봐서는 아무도 알 수
없는 이유로 실패합니다.

```lua
magi.register_tool{
  name = "scout", subagent = true, readonly_children = true,
  description = "트리를 읽고 거기 무엇이 있는지 보고한다. 아무것도 바꾸지 않는다.",
  schema = { type = "object", properties = { about = { type = "string" } }, required = {"about"} },
  execute = function(args)
    local r = magi.spawn{
      system = SCOUT, prompt = args.about,
      tools  = {"read", "grep", "glob", "list"},   -- 이 밖의 것은 거부된다
      max_steps = 25, timeout = 300,
    }
    return r.text
  end,
}
```

`plugins/examples/crew`가 자기가 띄우는 리뷰어에 대해 이것을 선언합니다 — 원래 보기만 하던 자식입니다.

번들된 `explore` 플러그인(`plugins/explore`, 바이너리에 내장, 기본 켜짐)이 이 패턴의 실제 구현입니다. `explore` 도구는 질문 하나를 `read`·`grep`·`glob`·`list`만 가진 자식에게 넘기고, 자식이 찾은 것을 `경로:줄` 근거와 함께 돌려줍니다. 자식이 실패하면 사유를 담은 도구 오류로 돌아옵니다. 언제 쓸지는 도구 설명이 모델에게 알려 줍니다. 한두 개 파일은 직접 읽고, 읽거나 찾을 것이 많을 때만 질문 하나에 호출 하나씩, 한 스텝에 여러 번 불러 병렬로 돌리게 합니다. 쓰기와 편집은 메인 대화에 남습니다. 끄려면 `[plugins.explore] enabled = false`를 씁니다. `depth` 인자로 얼마나 깊이 찾을지 고릅니다. 하나를 찾을 때는 `quick`(8단계, 120초), 기본은 `normal`(24단계, 300초), 여러 파일에 걸친 흐름을 따라갈 때는 `thorough`(40단계, 600초)입니다. `[plugins.explore] model = "..."`를 주면 같은 백엔드의 더 싼 모델로 자식을 띄우고, 없으면 세션 모델을 씁니다. 자식은 `lean`으로 뜹니다. 시스템 프롬프트에는 자식 지침, 환경, 프로젝트 기억만 남고, 메인 대화용 지침(출력 형식, 컴패니언 소유·목적, 코딩 워크플로)은 빠집니다. 다음 두 가지는 이 도구만이 아니라 모든 서브에이전트 도구에 코어가 적용합니다. 결과는 서브에이전트의 말이라는 표시와 함께 부모에게 갑니다(머리말을 붙이고, 하네스 문법처럼 보이는 줄은 앞에 역슬래시를 넣어 무력화하고 그 수를 적으며, 최대 8000자). 그리고 한 스텝의 서브에이전트 호출은 `[limits] max_parallel_children`(기본 4) 자리 중 하나를 쓰고, 나머지는 거절되지 않고 자리가 날 때까지 기다립니다.

#### 같은 자식에게 이어서 묻기

한 번만 물을 때는 `reader`를 생략합니다. 전에 읽은 내용을 바탕으로 더 조사해야 한다면 모델이 `explore`에 대화를 남겨 달라고 요청할 수 있습니다. 다음 예에서는 첫 호출이 돌려준 `ref`를 두 번째 호출에 넣습니다.

```json
{"question":"턴을 취소하면 실행이 어디서 멈추나?","reader":{"action":"create","request":"cancel-1"}}
```
```json
{"question":"그중 데몬이 종료될 때도 실행되는 경로는?","reader":{"action":"resume","ref":"<ref>","request":"cancel-2"}}
```

자식은 자기 대화를 유지하고 현재 작업공간을 읽습니다. 부모의 대화와 프로젝트 기억은 가져오지 않습니다. 부모는 자식의 해석과 실행 지표, 도구 결과를 찾을 참조를 받습니다. 어떤 대화를 이어갈지는 모델이 고릅니다. 루틴을 학습하는 코드가 세션을 지정하지 않습니다.

- 새 질문마다 새로운 `request`를 줍니다(최대 128바이트). 같은 호출을 그대로 재시도하면 기록한 결과를 돌려줍니다. 실행 중이면 `running`이 돌아옵니다. `list`는 한 번에 5개를 보여 줍니다. 검색어 `query`와 0부터 세는 `page`를 줄 수 있습니다. 특정 실행은 `result`에 `ref`와 `run`을 줘서 찾습니다. 조회에는 질문이 필요 없습니다.
- 다른 가설을 시험하려면 `fork`에 원래 자식의 `ref`와 완료된 시점의 `seq`, 새 요청 ID와 질문을 줍니다. 그 시점까지의 대화만 복사합니다. 양쪽 모두 현재 파일을 봅니다. 자식이 `waiting`이면 `answer`에 `ref`, `run`, `question_id`, 새 요청 ID를 주고 `question`에 답을 씁니다. 더 쓰지 않을 때는 대기나 실행이 끝난 뒤 `archive`에 `ref`를 줍니다.
- 근거를 확인하려면 `evidence`에 `ref`, `run`, 발급된 `evidence` ID 하나를 줍니다. `first`와 `last`는 도구 출력의 첫 줄을 1로 셉니다. 기본 20줄이며 JSON 이스케이프를 고려해 최대 4096바이트까지 돌려줍니다. 알려진 인증 정보 패턴은 가립니다. 실패 여부는 `failed`, 잘렸는지는 `truncated`로 확인합니다. Git 리비전이 같아도 커밋하지 않은 변경은 있을 수 있습니다. 독립적으로 조사할 자식에게 이 관측만 넘기려면 `create`에 같은 참조와 범위를 줍니다.

참조는 부모가 같고 접근 조건과 모델 설정이 일치할 때만 쓸 수 있습니다. 저장소가 잠금을 지원해야 합니다. 훅을 설정했거나 범위를 제한한 비교를 할 때, 스크립트 안에서 호출할 때는 재개할 수 없습니다. 재시작 후 목록을 보거나 같은 요청을 다시 보내면 자식이 기록했지만 부모 기록에서 빠진 결과를 복구합니다. 질문을 전달한 뒤 결과를 남기기 전에 중단된 실행은 자동으로 반복하지 않습니다. 새로 시작하거나 앞서 완료한 시점에서 분기합니다.

참조를 알면 바로 이어갑니다. 모르면 `list`로 최근 조사부터 봅니다. `query`를 주면 저장된 주제와 해석에서 메모리 검색과 같은 유니코드 토큰화와 BM25로 순위를 매깁니다. 문구가 그대로 일치하면 가점을 주고, 겹치는 낱말이 너무 적으면 페이지를 나누기 전에 제외합니다. 목록에서 생략한 실행 지표와 근거 ID는 `result`로 확인합니다.

근거의 `file_metadata`와 `runtime_environment`에는 `match`, `changed`, `unknown` 중 하나가 표시됩니다. 파일 읽기에 성공하면 작업공간 안에서 크기·수정 시각·파일 모드를 비교합니다. 실행 환경은 운영체제·아키텍처·Go 버전·로캘·시간대 설정을 비교합니다. 둘 다 일치해도 내용이 그대로라는 보장은 없습니다. 재개하거나 분기할 때 선택한 실행의 파일 정보가 달라졌거나 확인할 수 없으면 자식에게 알립니다. 실행 환경의 일치를 확인할 수 없을 때도 알립니다.

로컬 검사는 `go test ./internal/app -run '^TestReader'`로 돌립니다. Council 시험에서는 모의 검토자 세 명에게 같은 생성 예산을 주고 관측을 공유한 경우와 각자 판단한 경우를 비교합니다. 근거 전달과 만장일치 집계를 검증합니다. 실제 모델의 비용 절감과 품질 향상은 아직 측정하지 않았습니다.

오프라인 재생은 `MAGI_READER_REPLAY`에 프로젝트별 로그 디렉터리를 경로 목록 구분자로 연결해 넣고 `go test ./internal/app -run '^TestReaderReplayLocal$' -count=1 -v`로 돌립니다. 부모·작업공간·모델이 같고 먼저 끝난 조사만 대상으로 최신순과 키워드 검색을 비교합니다. 도구와 인자, 결과가 같은 조회는 후속 조사마다 한 번만 셉니다. 겹친 출력의 바이트 수만으로 토큰 절감량이나 캐시 적중률, 모델의 선택을 예측할 수는 없습니다.

#### NERV에 전달하는 전문 세션 통계

NERV는 작업공간의 고정 세션에서 `MAGI_READER_STATS=1`과 절대 경로 `MAGI_DATA_DIR`을 설정합니다. 기본값은 내보내기 끔입니다. 부모가 조사 완료, 답변 대기 또는 중단을 기록하면 MAGI가 `$MAGI_DATA_DIR/reader-stats-v1/<run>.json`에 실행당 한 건을 씁니다. 재시도해도 기존 파일을 덮어쓰지 않습니다. 기록에 실패해도 조사 결과는 돌아오며 보고서의 집계가 실제보다 적을 수 있습니다.

1판에는 UTC 시각과 재사용 여부(`resume` 또는 `answer`)가 들어갑니다. 실행, 전문 세션, 질문, 근거 최대 8건은 각각 16진수 24자리 해시로 표시합니다. 성공한 read의 상위 디렉터리와 grep, glob, list의 검색 경로는 실행당 최대 16개까지 기록합니다. 같은 작업공간 경로에서는 부모가 바뀌어도 영역 해시가 같습니다. 해시로 원문을 조회할 수는 없습니다. 분기는 새 세션으로 세고, 중단된 실행도 보고된 사용량에 포함합니다. 사용량을 알면 입출력 토큰 합계를 싣고 두 단가가 모두 있으면 `estimated_usd`에 캐시 할인 전 예상 비용을 싣습니다.

#### `isolated_children` — 쓰는 자식을 위한 같은 거래

`readonly_children`은 쓰기를 빼앗아 동시성을 삽니다. `isolated_children`은 대신 격리로 삽니다. 선언하면,
쓸 수 있는 툴 목록을 가진 스폰마다 자기 클론을 받습니다 — 스펙에 다시 적었든 아니든, 자식의 워크스페이스가
정해지는 자리에서 호스트가 `workspace="clone"`을 잡습니다. 보기만 하는 자식은 공유 트리를 그대로 씁니다
(클론은 이미 가진 것의 더 낡은 판을 보려고 복사 비용을 치르는 일이니까요).

격리는 디렉터리만이 아닙니다. 자식의 파일 툴은 여느 워크디렉터리처럼 자기 체크아웃에 갇히고, **셸**은
`workspace-write` OS 샌드박스로 고정되며(macOS는 seatbelt, Linux는 bwrap — 둘 다 없는 플랫폼에서는
best-effort이고, 전역으로 더 엄한 샌드박스 설정이 있으면 그쪽이 이깁니다), 자식은 이 사실을 자기 시스템
프롬프트로 통보받습니다. 그리고 그 작업은 커밋 범위로 돌아와 `magi.merge_child`나 `magi.restore_child`를
기다립니다 — 자동으로 병합되는 일은 없습니다.

그런 자식 둘은 한 트리를 만질 수 없으므로, 툴을 두 번 부르는 스텝은 둘을 동시에 돌리고, 거기서 나온
`magi.spawn_all` 배치도 같은 식으로 팬아웃됩니다(무제한이 아니라, 호스트가 몇 개씩 돌리고 나머지는 줄을
세웁니다).

---

### 3.9 `magi.spawn` / `child_steps` / `restore_child` — 서브에이전트와 루프

magi가 싣는 것은 **이음매뿐입니다.** 플러그인이 서브에이전트를 선언하고 사용자가 켭니다
(`plugin.toml`의 `"spawn"` 능력, 툴 호출 안에서만 도달 가능). magi는 서브에이전트를 하나도 싣지
않습니다 — `plugins/examples/crew`가 어떻게 쓰는지 보여 주는 예시이고, 설치해야 씁니다.

```mermaid
flowchart TD
    P((부모 턴)) -->|내 툴을 호출| TL[register_tool<br/>subagent = true]
    TL -->|magi.spawn| CH["자식 실행<br/>내 시스템 프롬프트 · 과제는 그대로<br/>· 내가 나열한 툴만"]
    CH -->|자식의 텍스트| TL -->|툴 결과| P
    CH -.->|받지 '못하는' 것| NO["부모의 대화<br/><i>요약 단계가 없다 — 패러프레이즈된 브리프가<br/>채점 식별자를 잃게 만든 경로다</i>"]

    style CH fill:#fff3e0,stroke:#e8820c
    style NO fill:#f5f2ec,stroke:#8a8178,color:#6b625a
```

```lua
magi.register_tool{
  name = "scout", subagent = true, readonly_children = true,
  description = "트리를 읽고 무엇이 있는지 보고한다. 아무것도 바꾸지 않는다.",
  schema = { type = "object", properties = { about = { type = "string" } }, required = {"about"} },
  execute = function(args)
    local r = magi.spawn{
      system = SCOUT, prompt = args.about,
      tools  = {"read", "grep", "glob", "list"},   -- 이 밖의 것은 거부된다
      max_steps = 25, timeout = 300,
    }
    return r.text
  end,
}
```

**자식이 받는 것.** 내가 준 `system`, 내가 준 `prompt`를 **그대로**, AGENTS.md, 런타임 환경, 부모의
작업 디렉터리와 스크래치, 그리고 `tools`에 적은 툴 정확히 그것만. 부모의 **대화는 받지 않습니다** — 요약
단계가 없는데, 패러프레이즈된 브리프가 이 트리에서 채점 식별자를 잃게 만든 경로이기 때문입니다(6회 중
6회 재현). 툴 자신의 인자가 필터입니다. 호출자는 전체 맥락을 갖고 있고 무엇을 인자에 담을지 고르며, 그
뒤로는 아무것도 그것을 고쳐 쓰지 않습니다. 그것으로 부족하면 자식이 같은 트리를 직접 읽습니다.

**큰 내용은 가리키고, 붙여넣지 마십시오.** 자식은 같은 트리를 엽니다 — 부모의 작업 디렉터리, 또는 그
클론. 그래서 프롬프트 안의 경로는 자식이 직접 읽을 수 있는 것입니다. 파일을 `prompt`에 붙여넣으면 토큰을
두 번 물고, 툴 호출을 조립한 시점에서 내용이 늙기 시작하며, **자식이 무엇을 필요로 할지 알기 전에**
어느 줄이 중요한지 호출자가 정해 버리게 됩니다. 파일 대신 "실패하는 테스트는
`internal/app/loop_test.go`의 `TestRewind`"라고 쓰십시오. 인라인 텍스트는 경로가 없는 것에만 씁니다 —
지시 자체, 제약, 자식이 다시 돌릴 수 없는 명령의 에러 문자열.

서로 무관한 두 시스템이 독립적으로 같은 결론에 도달한 조언입니다. Anthropic의 리서치 하네스는
서브에이전트가 파일시스템에 쓰고 참조를 돌려주게 합니다 — **"전화 놀이"를 피하려고.** 다른 에이전트
CLI는 인라인 페이로드를 아예 금지하고 URI를 쓰게 합니다. 둘 다 호스트 변경 없이 했고, 여기서도 필요
없습니다. `prompt`는 이미 그대로 전달되므로 **무엇을 실을지는 전적으로 호출자의 선택**입니다.

`hand_off`(§3.11)에서는 반대가 성립하고, 그 차이를 헷갈리지 않는 게 중요합니다. 컴패니언은 **자기
워크스페이스에서, 어쩌면 다른 머신에서** 돕니다. 그래서 내 트리의 경로는 거기서 아무 뜻이 없습니다.
그쪽은 내가 쓴 말이 전부인 경우입니다.

**돌아오는 것.** `text`, `err`, `steps`, `session_id`.

**경계.** 자식은 60스텝·15분으로 클램프됩니다. 툴 호출 전체도 클램프됩니다 — 누적 자식 스텝과 벽시계 —
플러그인이 루프로 스폰할 수 있고, 그렇게 아무리 오래 돌아도 부모 루프에는 한 스텝이기 때문입니다. 거부는
어느 경계에 걸렸고 지금 어디쯤인지를 이름 대어 말합니다.

**스텝이 떨어진 자식에게는 가진 것을 묻습니다.** 마지막 텍스트는 늘 돌아왔습니다. 다만 잘린 실행에서 그
텍스트는 답이 아니라 한 스텝의 혼잣말이고, 호출자는 그것을 결과로 읽습니다. 그래서 예산을 다 쓴 자식은
마무리 프롬프트를 한 번 받습니다 — 무엇을 찾았고 무엇이 안 끝났는지 보고하라, 새 작업 금지, 툴 호출 금지 —
그리고 답할 스텝 둘을 받습니다. 무언가 말하면 그것이 `text`가 됩니다. 마무리는 살아 있는 컨텍스트가
필요하므로, 시계에 걸렸거나 부모 턴이 취소되어 멈춘 자식은 예전처럼 잘린 텍스트와 경계 사유를 `err`에
담습니다.

**자식은 스폰할 수 없습니다.** `Spawn` 훅을 아예 건네받지 않으므로, 재귀는 누군가 검사해야 하는 카운터가
아니라 **구조적으로** 불가능합니다.

**격리 — `workspace = "clone"`.** 자식은 저장소의 자기 체크아웃에서 일합니다(부모의 미커밋 작업까지
실어서, 자기 브랜치 위에서). 한 일 전부가 결과의 `base_commit..head_commit` 커밋 레인지가 되고,
`magi.merge_child(session_id)`가 그 레인지를 부모 트리에 워킹트리 변경으로 얹어 줍니다. 커밋은 아니고,
자동도 아닙니다. 반대 판정은 `magi.restore_child`. 항상 이걸 원하는 툴은 스폰마다 필드를 반복하는 대신
`isolated_children`을 선언한다(위 표).

**병렬 자식 — `magi.spawn_all{ {…}, {…}, … }`.** 각 항목은 `magi.spawn`이 받는 그 테이블입니다.
자식들은 동시에 돌고(몇 개씩 — 나머지는 호스트가 줄 세웁니다), 결과는 `magi.spawn` 반환 행의 순서 있는
목록이며 한 자식의 실패는 그 행만 실패시킵니다. 규칙 둘, 조용히 고치는 대신 소리 내어 거부합니다:
`review`는 여기서 안 받는다(여러 자식이 동시에 끝나면 Lua 인터프리터에 재진입합니다 — 끝난 뒤
`child_steps`를 읽고 판정하라), 그리고 부모의 공유 트리를 **쓸 수 있는** 자식이 둘 이상인 배치는 각각
`workspace="clone"`이 아니면 거부됩니다.

#### Looping

```lua
local task = args.requirement
for round = 1, 5 do
  local r = magi.spawn{ system = SYS, prompt = task, tools = {"read","edit","bash"} }

  local failures = {}
  for _, s in ipairs(magi.child_steps(r.session_id)) do
    if s.failed then failures[#failures+1] = s.name .. ": " .. s.output end   -- 요약이 아니라 원문
  end
  if #failures == 0 and r.err == "" then return r.text end

  for _, p in ipairs(magi.restore_child(r.session_id)) do
    if not p.restored then                      -- 말하라. 트리가 깨끗한 척하지 말 것
      failures[#failures+1] = "복원 실패 " .. p.path .. ": " .. p.reason
    end
  end
  task = task .. "\n\n앞선 시도가 실패했다:\n" .. table.concat(failures, "\n")
end
```

`restore_child`가 되돌리지 못하는 것은 파일이 아닌 전부입니다 — 설치된 패키지, 돌고 있는 서버, 마이그
레이션된 데이터베이스. magi의 어떤 격리 방식도 그것들을 되돌리지 않으며, 되돌리는 척하지도 않습니다.

### 3.10 나머지 브리지

| 함수 | 능력 | 하는 일 |
|---|---|---|
| `magi.analyze{text=, system=, model=, label=}` | — | 툴 없는 모델 왕복 한 번. 에이전트가 아니라 판단 하나가 필요한 플러그인용. `text`는 필수입니다. `label`은 데몬 로그의 `magi: analyze usage` 줄에 호출 이름으로 남습니다 |
| `magi.write_file` / `magi.read_file` / `magi.remove_file` | `fs:write` / `fs:read` | 워크디렉터리에 갇힌 파일 접근 |
| `magi.list_files(dir)` | `fs:read` | 한 디렉토리의 이름들(재귀 없음), 디렉토리는 끝에 `/`가 붙는다. 권한을 넓히지 않는다 — 이름은 `read_file`이 이미 주는 내용보다 적다 — 그리고 권한 밖 디렉토리는 빈 목록이 아니라 **거부**한다: "없다"와 "볼 수 없다"는 호출자를 정반대 행동으로 이끈다 |
| `magi.notify(text)` | — | 데스크톱 알림 |
| `magi.finish([session])` | `notify` | 부른 툴이 도는 턴을 끝낸다 — 툴 호출 안에서만, 제 세션만. 랜딩 플러그인의 `land` 가 받아 준 착지에서 부른다: 모델이 답을 이미 적었으면 그 단계에서 턴이 끝나고, 호출 없는 다음 단계를 기다리지 않는다(그 길로 모델이 land 를 일곱 번 되불렀다, 2026-09-07) |
| `magi.json_decode(text)` | — | JSON → Lua 테이블 |
| `magi.json_encode(v)` | — | Lua 값 → JSON, **키 정렬**. 정렬이 요점입니다 — `pairs()`는 테이블을 해시 순서로 돌아서, 손으로 쓴 인코더는 같은 스키마를 매번 다른 바이트로 만듭니다. 그 바이트가 심 프롬프트의 머리이고, 벤치 arm 셋이 프롬프트 캐시에서 0을 읽은 이유입니다. 복사본마다 반복되는 규칙 대신 구현 하나, 테스트 하나 |
| `magi.register_doctor_probes{…}` | — | `magi -doctor`에 접히는 환경 점검 |
| `magi.register_slot{target, id?, title?, description?, query?, execute?}` | — | 클라이언트 화면(`target = "knowledge"`)의 카드입니다. `query()`는 `{status, items, actions}`를 돌려주고, `execute(action_id)`는 단추 동작을 실행해 보여 줄 문구를 돌려줍니다. `execute`에서 낸 오류는 단추를 누른 사람에게 그대로 전달됩니다 |
| `magi.notify_slot_change(target?)` | — | 슬롯이 바뀌었음을 지켜보는 모든 세션에 알려, 열린 화면이 다시 조회하게 합니다 |
| `magi.propose_experience{…}` | — | 공유 경험 스토어에 메모리나 스킬을 제안 (§2.4) |
| `magi.approve{reason=, detail=}` | — | 툴 호출 안에서 대화의 권한 창으로 사람에게 승인을 묻습니다. 사람만 답할 수 있습니다. 「항상」 허가, 권한 모드, 헤드리스 실행, 답 없는 창은 승인으로 보지 않고, 「항상」·「영구」로 답해도 다른 것은 허가하지 않습니다 |
| `magi.sha256(s)` | — | 문자열의 sha256(16진수) |

---

## 더 보기

- 자체 **툴/훅**을 코드 없이 추가 → Lua 플러그인 (MANUAL §9, `plugins/examples/wordcount`)
- 셸 **라이프사이클 훅**(테스트/포맷 게이트) → MANUAL §하네스, `[[hooks]]`
- **포트/어댑터** 구조로 새 백엔드 구현 → ARCHITECTURE §3·§11

### 3.11 컴패니언 툴 (`companions`)

플러그인 툴은 아니고 `cmd/magi`가 등록합니다. 다만 플러그인 작성자가 그 옆에 무언가를 만들 가능성이
가장 큰 자리라 적어 둡니다: `companions`는 이 머신의 다른 magi를 나열하고(이름·역할·팀·지금 하는 일·
무엇을 배웠는지). 플릿 뷰가 읽는 데몬 기록을 그대로 읽습니다.

그중 하나에게 일을 넘기던 두 번째 툴 `ask_companion`은 제거됐다 — 받는 쪽을 자유 문자열로 지정하는데
누가 있는지의 목록이 모델에게 주어지지 않아, 모델이 그냥 추측했습니다. MANUAL §13.3 참고.



`builtin`에는 못 들어갑니다: `internal/app`이 builtin을, `internal/adapter/daemon`이 app을
임포트하므로, 데몬 레코드를 읽는 빌트인은 임포트 사이클을 닫아 버립니다. 데몬이 필요한 당신의 코드도 같은
제약을 받습니다 — `cmd`에서 등록하거나, 소켓으로 접근하라.

규칙은 [`MANUAL.ko.md`](MANUAL.ko.md) §13에 있습니다. 그 위에 무언가를 얹기 전에 알아야 할 하나는,
**넘겨받은 일은 두 번 넘어가지 않는다**는 것(허브가 자기 팀 안으로 넘기는 경우만 예외).
