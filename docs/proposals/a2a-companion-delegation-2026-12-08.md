# 제안: 컴패니언 위임(hand_off · fleet)을 A2A로 옮기는 방법

[↑ 아키텍처](../ARCHITECTURE.ko.md) · [머신 사이의 경계](fleet-boundary-2026-08-12.md)

> **상태: 설계 제안, 아무것도 구현하지 않음.** 대상 명세는 A2A(Agent2Agent) Protocol **v1.0.0**
> (<https://a2a-protocol.org/latest/specification/>, 2026-12-08 열람)이다.
>
> 이 문서는 **권고안을 내지 않는다.** 세 선택지를 같은 기준으로 비교하고, 어느 쪽을 고르든 정해야 하는
> 결정 사항을 늘어놓는다. 고르는 일은 리뷰에 남긴다.

## 표기 규칙

| 표기 | 뜻 |
|---|---|
| `path:line` | 이 문서를 쓰며 기준 커밋 `8613c169c`에서 직접 읽어 대조한 위치 |
| **(미검증)** | 코드나 명세와 대조하지 않은 주장. 추정이거나, 대조할 범위 밖이다 |
| **(제안 이름)** | 소스에도 A2A 명세에도 없는, 이 문서가 처음 붙인 이름 |
| §n.n | A2A v1.0.0 명세의 절 번호 |

---

## 0. 요약

- 현행 위임은 데몬 와이어의 세 메서드 `hand`·`hand-state`·`watch`로 이루어지고, 머신을 건널 때는
  일곱 메서드만 통과시키는 문(`--fleet-door` ssh 강제 명령, 또는 `--fleet-listen` mTLS 문)을 지난다.
- 이 세 메서드는 A2A의 `SendMessage`·`GetTask`·`SubscribeToTask`와 의미가 거의 1:1로 겹친다.
  **겹치지 않는 것**은 `CancelTask`(현행에 취소가 없음), `ListTasks`, Agent Card 발견, 그리고 A2A에
  없는 `looking` 플래그와 컴패니언 발행 연산(`capability*`)이다.
- 케이스 설명은 "무포트 원칙 대 A2A HTTP 전송"을 충돌 지점으로 들었다. 코드를 읽어 보니 **전제가 한 가지
  다르다**: 이미 옵트인 TCP 리스너(`--fleet-listen`, mTLS, HTTP POST)가 있고, 아키텍처 문서도 이를
  예외로 적고 있다(§2). 따라서 충돌은 "포트를 여느냐"보다 "**어떤 포트에서 무엇을, 누구에게** 노출하느냐"에
  가깝다.

---

## 1. 현행 경로

### 1.1 호출 흐름

```mermaid
sequenceDiagram
    participant M as 요청 측 모델
    participant T as hand_off 툴<br/>(companion.Hand)
    participant C as daemon.Client
    participant D as 문<br/>(--fleet-door / --fleet-listen)
    participant S as 수신 데몬<br/>(answerHand / streamWatch)
    participant E as Taker 엔진

    M->>T: hand_off(to, request, looking)
    T->>C: Hand(label, text, looking)
    C->>D: {"method":"hand", name, text, looking}
    D->>S: doorAllows 통과 후 유닉스 소켓으로 중계
    S->>E: Hand(ctx, label, request, looking)
    E-->>S: receipt
    S-->>C: {"ok":true, "out":receipt}
    C->>D: {"method":"watch", name:receipt}
    D->>S: 스트림 중계 (doorCarry / fleetWatchRelay)
    S->>E: Watch(ctx, receipt, say)
    E-->>C: Handover 프레임 반복 (Done/Answer 또는 Over/News)
    Note over C,S: watch가 끊기면 hand-state 폴링으로 내려간다
```

### 1.2 대조한 위치

| 무엇 | 위치 | 대조 결과 |
|---|---|---|
| `Handover` 구조체 (`done`,`answer`,`news`,`over`) | `internal/adapter/daemon/protocol.go:1172` | 일치. 필드는 넷뿐이며 "큐에서 대기 중"과 "처리 중"을 구분하는 필드는 **없다** |
| `Taker` 인터페이스 (`Hand`, `Handed`, `Watch`) | `internal/adapter/daemon/protocol.go:1183-1208` | 일치. `Watch`는 `:1208` |
| `hand`·`hand-state` 디스패치 | `internal/adapter/daemon/doors.go:166-167` | 일치. 둘 다 `answerHand`(`doors.go:732`)로 간다 |
| `watch` 디스패치 | `internal/adapter/daemon/streams.go:62` | `answers` 표가 아니라 `streams` 표에 있다(연결을 넘겨받아 프레임을 쓰기 때문) |
| 클라이언트 쪽 송신 | `internal/adapter/daemon/client.go:69`(hand), `:85`(watch), `:320`(hand-state) | 일치 |
| 요청 측 툴 | `internal/adapter/tool/companion/across.go:68`(`handAcross`), `:88`(`cl.Hand`), `:239`(`watchAcross`), `:275`(`cl.Watch`), `:331`(`ask` → `cl.Handed`) | 위치만 대조. ssh 경로와 TLS 경로를 고르는 규칙은 **(미검증)** |
| 와이어 `Request.Looking` | `internal/adapter/daemon/protocol.go:706` | 일치 (`json:"looking,omitempty"`) |
| 와이어 `Response.Handover` | `internal/adapter/daemon/protocol.go:908` | 일치 |
| 핸드셰이크 버전 `ProtoVersion = 1`, `Caps()` | `internal/adapter/daemon/protocol.go:1157`, `:1165`; `capsOf`는 `doors.go:1031` | 일치. `about` 응답의 `proto`·`caps` 필드(`protocol.go:915-916`)로 실린다 |

### 1.3 fleet 문: 허용 메서드 일곱 개

`cmd/magi/door.go:53`의 상수와 `:71-73`의 `doorAllows`가 같은 일곱 개를 허용 목록으로 갖는다.

```
about, hand, hand-state, watch, capabilities, capability, capability-call
```

- 허용 목록(allow-list)이지 거부 목록이 아니다. 새 메서드는 여기에 **명시적으로 추가하지 않으면 문을 건너지 못한다**
  (`door.go`의 주석이 이유를 적고 있다). A2A 메서드를 추가하는 모든 선택지가 이 지점을 건드린다.
- 같은 `doorAllows`를 mTLS 문도 호출한다(`cmd/magi/fleetnet.go:147`). 단, `exp-sync` 하나는 문이 직접
  답하는 머신 수준 메서드로 허용 목록보다 먼저 처리된다(`fleetnet.go` `fleetHandle` 내부).
- 참고: `fleetnet.go` 주석 두 곳(`:27`, `:117`)은 아직 "four methods"라고 적고 있고, `fleet-boundary-2026-08-12.md`
  §2도 네 개 시절의 기록이다. 현재 코드는 일곱 개다. 이 문서는 코드를 따른다.

### 1.4 신원과 승인: ed25519 + 수기 승인 목록

| 무엇 | 위치 | 대조 결과 |
|---|---|---|
| 머신 신원 키 생성 (ed25519) | `internal/adapter/identity/identity.go:108` | `ed25519.GenerateKey`. 서명·검증은 `:206`, `:243` |
| 지문 | `identity.go:99` (`FingerprintOf`), `:247` (`FingerprintOfKey`) | `SHA256:…` 형식 |
| 승인 목록 파일 `fleet-admitted` | `internal/adapter/identity/admitted.go` | authorized_keys 모양: `지문 라벨 [host:port]`. 사람이 손으로 넣고 지운다 |
| TLS 핸드셰이크 단계 검증 | `admitted.go:142` (`VerifyAdmitted`), `:173` (`VerifyAdmittedOrInviting`) | CA 없이 지문만 대조. 목록에 없는 상대는 핸드셰이크에서 실패해 **프로토콜·버전·컴패니언 목록을 아무것도 알 수 없다** |
| mTLS 리스너 설정 | `cmd/magi/fleetnet.go:80-90` | TLS 1.3 최소, `RequireAnyClientCert` + 위 검증 함수, `net.Listen("tcp", addr)` |

ssh 문 쪽 승인은 `authorized_keys`의 `command="magi --fleet-door",restrict,no-pty` 줄이다(`door.go` 머리 주석).

### 1.5 와이어 추가 전용(additive-only) 시험

`internal/adapter/daemon/wire_invariant_test.go:54`의 `TestWireStructsAreAdditiveOnly`가 `Request`,
`Response`, `cluster.Member`, `daemon.Info`의 JSON 필드 이름 목록을 고정한다. 필드를 **추가**하는 것은
허용되고, 목록에 있는 이름을 **지우거나 바꾸면** 실패한다(`requireFields`, `:39`). 이유는 시험 주석 그대로:
구버전 상대는 이 이름으로 읽고, `encoding/json`은 모르는 필드를 말없이 버려 "형식 오류"가 아니라
"그럴듯한 오동작"이 되기 때문이다.

이 시험은 세 선택지를 가르는 가장 단단한 제약이다. (가)·(나)는 이것을 지킬 수 있고, (다)는 깨야 한다.

---

## 2. 충돌 지점: 무포트 원칙과 A2A HTTP 전송

### 2.1 원칙이 실제로 말하는 것

- `docs/ARCHITECTURE.ko.md:49`: "**임의의 네트워크 포트를 열지 않습니다** — UI는 로컬 유닉스 도메인 소켓으로
  통신하고, 머신 간 통신은 ssh를 경유하므로 magi는 별도의 인증 자격증명을 직접 보관하거나 외부 포트를
  노출하지 않습니다."
- `docs/ARCHITECTURE.ko.md:1030-1036`: "머신을 건너는 문은 하나이고 그것은 ssh다 … magi는 머신 간에 자기
  포트를 열지 않고 자기 자격증명을 갖지 않습니다 — 보안 경계는 ssh(**또는 같은 일곱 메서드를 전달하는
  지문 고정 TLS 문**)다."

### 2.2 케이스 전제와 다른 점

`:1035-1036`의 괄호와 `cmd/magi/fleetnet.go:57-90`이 보여 주듯, **옵트인 TCP 리스너는 이미 있다.**
`--fleet-listen <addr>`(환경변수 `MAGI_FLEET_LISTEN`, `cmd/magi/main.go:435`)을 준 머신만 연다. 그 리스너는:

- HTTP/1.1 위 TLS 1.3, 경로 둘: `/fleet`(요청 하나 = POST 하나, `watch`만 응답 본문을 열어 둔 채 NDJSON
  스트림)과 `/fleet/join`(초대 소비) — `fleetnet.go:46`, `:50`, `:122-190`.
- 인증은 ed25519 자체서명 인증서 + 승인 목록 지문 고정. CA 없음.

그래서 A2A를 들여올 때 실제 질문은 셋으로 나뉜다.

| 질문 | 현행 답 | A2A가 요구하는 것 |
|---|---|---|
| 기본값에서 포트가 열리는가 | 아니오 (ssh만) | 표준 바인딩 셋(JSON-RPC·gRPC·HTTP+JSON)은 모두 HTTP(S) 위다(§9.1, §10.1, §11) |
| 열린다면 누구에게 보이는가 | 승인 목록에 있는 지문만. 낯선 상대는 핸드셰이크에서 끝 | §8.2는 `https://{domain}/.well-known/agent-card.json` 공개 발견을 첫 기제로 든다. 레지스트리와 "직접 설정"도 허용한다 |
| 서버 신원 확인 방식 | 지문 고정 | §7.2는 CA 검증을 **SHOULD**로 둔다 (MUST 아님) — 지문 고정은 문서화된 이탈로 남길 수 있다 |

§7.1("운영 배포는 암호화된 통신 MUST")은 ssh와 mTLS 둘 다 만족한다. 같은 머신의 유닉스 소켓은 네트워크를
건너지 않으므로 이 조항이 겨냥한 상황이 아니라고 해석한다 **(미검증 — 명세가 로컬 IPC를 따로 언급하지 않는다)**.

---

## 3. A2A v1.0.0 대응

### 3.1 연산 대응표 (§3.1, §5.3)

| A2A 연산 (§5.3 JSON-RPC 이름) | 현행 대응 | 차이와 결정할 것 |
|---|---|---|
| `SendMessage` | `hand` | `hand`는 즉시 영수증을 돌려주는 비차단이다. A2A는 **기본이 차단**(§3.2.2: `returnImmediately`가 거짓이면 종료·중단 상태까지 기다려야 MUST). 바인딩은 두 모드를 다 지원해야 한다. 거절(`Hand`의 error)을 `SendMessage` 오류로 낼지, `TASK_STATE_REJECTED` 태스크로 낼지 결정 필요 |
| `SendStreamingMessage` | `hand` 직후 `watch` (두 호출) | 한 호출로 합쳐야 한다. 스트림 첫 항목은 Task여야 한다(§3.1.2) |
| `GetTask` | `hand-state` | `Handover` → `Task` 변환(§3.2). 모르는 영수증 → `TaskNotFoundError`. `Taker.Handed` 주석이 이미 "이 영수증을 모름"과 "이 메서드를 모름"을 구분하는데, A2A에선 `TaskNotFoundError`(-32001)와 `MethodNotFound`(-32601)로 그대로 갈린다 |
| `SubscribeToTask` | `watch` | A2A는 첫 이벤트로 **현재 상태의 Task 스냅숏**을 MUST로 요구하고(§3.1.6), 종료된 태스크 구독은 `UnsupportedOperationError`(§3.1.6)다. 현행 `Watch`가 첫 콜백으로 현재 상태를 주는지, 종료된 영수증에 무엇을 하는지는 **(미검증)** |
| `CancelTask` | **없음** | `Taker`에 취소 메서드가 없다(`protocol.go:1183-1208`). `across.go`의 `cancel`은 로컬 context 취소일 뿐 원격 작업을 멈추지 않는다(`across.go:79-80`, `:240`). 새 의미론이 필요하다: 큐에 있는 조각만 취소할지, 돌고 있는 턴도 중단할지 |
| `ListTasks` | **없음** | §13.1에 따라 호출자 권한 범위로 잘라야 한다. "호출자" 단위(승인 목록 지문? 라벨?)를 정해야 한다 |
| Push notification 4종 | 없음 | `capabilities.pushNotifications: false`로 선언하면 `PushNotificationNotSupportedError`로 답해도 된다(§3.3.4). 웹훅은 HTTP POST를 상대에게 **역으로** 여는 것이라 무포트 원칙과 정면으로 부딪힌다 — 모든 선택지에서 미지원 선언을 전제로 비교한다 |
| `GetExtendedAgentCard` | 없음 | `capabilities.extendedAgentCard: false` → `UnsupportedOperationError`(§3.3.4) |

**§12.1 주의**: 사용자 정의 바인딩도 §3의 핵심 연산을 **모두** 구현해야 한다(MUST). 미지원 기능은 §3.3.4의
오류로 답하는 것까지가 "구현"이라고 읽는다 **(미검증 해석)**. 그래도 `CancelTask`와 `ListTasks`는
그 탈출구가 없다 — 둘 다 결국 무언가를 해야 한다.

### 3.2 데이터 대응: `Handover` ↔ `Task`

| `Handover` 상태 | `TaskState` (§4.1.3) | 담는 곳 |
|---|---|---|
| 영수증 발급 직후, 큐 대기 | `TASK_STATE_SUBMITTED` | — |
| 턴 진행 중 | `TASK_STATE_WORKING` | — |
| `done: true` | `TASK_STATE_COMPLETED` | `answer` → Artifact의 text Part (§3.7: 결과는 Message가 아니라 Artifact로 SHOULD) |
| `over: true` | `TASK_STATE_FAILED` | `news` → `status.message` |
| `Hand` 거절 (error) | `TASK_STATE_REJECTED` 또는 오류 | 결정 사항 D5 |
| (신규) 취소됨 | `TASK_STATE_CANCELED` | `CancelTask` 도입 시 |

- **SUBMITTED와 WORKING을 구분할 정보가 `Handover`에 없다.** 아키텍처 문서는 "영수증은 접수 시점, 로그
  위치는 시작 시점"이라고 적고(`docs/ARCHITECTURE.ko.md:1022-1023`), 큐 상한은 4다(같은 줄). 구분하려면
  `Handover`에 필드를 **추가**해야 한다 — 추가 전용이므로 허용된다. 필드 이름은 미정 **(제안 이름 후보: `queued`)**.
- `Done`과 `Over`를 하나로 합치지 말라는 `Handover` 주석(`protocol.go:1167-1171`)은 A2A에서도
  `COMPLETED`/`FAILED`로 자연히 지켜진다.
- `INPUT_REQUIRED`·`AUTH_REQUIRED`에 대응하는 현행 상태는 없다. 수신 측 컴파니언이 사람 승인을 기다리는
  상황(발행 레코드의 `waiting`)을 `INPUT_REQUIRED`로 올릴지는 범위 밖으로 둔다 **(미검증 — 그 상태가 영수증과
  연결되어 있는지 확인하지 않았다)**.

### 3.3 A2A에 없는 것

| 현행 | A2A에서 갈 곳 |
|---|---|
| `looking` (질문 선언, 수신자가 읽기 전용으로 강제) | A2A 확장(§4.6)으로 정의하고 `Message.extensions` + `metadata`로 싣는다. 확장 URI는 **(제안 이름)** `https://github.com/sayaya1090/magi/a2a/ext/looking/v1`. 강제는 지금처럼 수신자가 한다. 확장이 `required: true`가 아니면 모르는 상대는 무시한다(§4.6.3) — 질문이 **일로** 실행될 수 있다는 뜻이므로 `required: true`가 맞는지 결정 필요(D6) |
| 라벨(`Request.Name`, 누가 물었는가) | `Message.metadata`. 권한이 아니라 표시용이라는 현행 의미(`admitted.go` `Peer.Label` 주석)를 유지 |
| `capabilities`·`capability`·`capability-call` (발행 연산) | A2A에 대응 연산이 없다. Agent Card `skills`로 **설명**만 싣고, 호출은 현행 메서드로 남기는 안과 확장으로 정의하는 안이 있다(D7) |

### 3.4 Agent Card (§8, §4.4.1)

- `about`(`doors.go`의 `answerAbout`)이 주는 설명·버전·`caps`, 그리고 발행 레코드 `daemon.Info`(`can`, `does` 등
  — `wire_invariant_test.go` 고정 목록)가 Agent Card의 `name`·`description`·`version`·`skills`·`capabilities`의 재료다.
  필드별 대응은 구현 단계에서 확정한다 **(미검증 — `can`/`does`의 실제 내용 형식은 대조하지 않았다)**.
- §8.2 발견 기제 셋 중 **"직접 설정"과 "레지스트리/카탈로그"**는 현행 구조(승인 목록의 `host:port`, 발행 레코드,
  `cluster.json` 가십)에 그대로 맞는다. **well-known URI**만 HTTP 리스너를 요구한다.
- 카드 서명(§8.4, JWS)은 MAY다. 이미 머신마다 ed25519 키가 있으므로 서명은 가능하나, JWS `alg`에 EdDSA를
  쓰는 것이 A2A SDK들과 호환되는지는 **(미검증)**.

### 3.5 사용자 정의 바인딩의 식별과 요건 (§5.8, §12)

§5.8: 사용자 정의 바인딩은 URI로 식별하는 것이 SHOULD이고, `supportedInterfaces[].protocolBinding`에 그 URI를
쓴다. 호환이 깨지는 변경은 **새 URI**가 MUST다.

| 요건 (§12) | magi에서 채울 내용 |
|---|---|
| §12.1 핵심 연산 전부, 데이터 모델 동등, 문서화 | §3.1 표 전부. 바인딩 명세 문서가 별도로 필요 |
| §12.2 타입 대응 | JSON, camelCase(§5.5), enum은 문자열 이름, 타임스탬프 ISO 8601 UTC(§5.6.1). 현행 와이어 관례(소문자·카멜 혼용)를 그대로 쓰지 않는다 |
| §12.3 서비스 파라미터 (`A2A-Version`, `A2A-Extensions`) | NDJSON 한 줄에는 헤더가 없다. 요청 봉투에 필드를 둔다 **(제안 이름: `serviceParameters`)**. §3.6.2: 버전이 비어 있으면 서버는 **0.3으로 해석해야 MUST** — 우리 바인딩은 v1.0만 말하므로 빈 값을 `VersionNotSupportedError`로 돌려보내는 것이 안전하다 |
| §12.4 오류 대응 | 현행 `Response.Err`는 문장 하나다. A2A 오류 코드·`ErrorInfo.reason`을 담을 필드를 `Response`에 **추가**해야 한다 |
| §12.5 스트리밍 | 현행 `watch`처럼 연결을 넘겨받아 한 줄에 `StreamResponse` 하나. 순서 보장, 재연결은 `SubscribeToTask` 재호출(첫 이벤트가 스냅숏이므로 유실 없음), 종료는 스트림 닫힘 |
| §12.6 인증 | ssh 바인딩: 전송 계층(ssh 키 + 강제 명령)이 인증, Agent Card의 `securitySchemes`로는 표현할 표준 스킴이 없다 **(미검증 — OpenAPI 스킴 다섯 가지에 ssh가 없음을 §4.5.1에서 확인했으나, 확장으로 표현하는 관례가 있는지는 확인 안 함)**. mTLS 문: `mtlsSecurityScheme`(§4.5.6)로 선언 가능 |
| §12.7 카드 선언 | 바인딩 URI + 엔드포인트 URL |
| §12.8 상호운용 시험 | §5의 와이어 골든·혼합 버전 시험 |

바인딩 URI와 엔드포인트 URL 후보 — 전부 **(제안 이름)**:

| 바인딩 | `protocolBinding` | `url` 형식 |
|---|---|---|
| 로컬 유닉스 소켓 | `https://github.com/sayaya1090/magi/a2a/bindings/unix-ndjson/v1` | `unix:///<발행된 .fleet.sock 경로>` |
| ssh 문 | `https://github.com/sayaya1090/magi/a2a/bindings/ssh-door/v1` | `ssh://<host>/<socket>` (첫 줄 `doorOpen{socket}` 관례를 유지) |

---

## 4. 선택지

### 4.1 세 선택지

- **(가) A2A 데이터 모델 + 유닉스 소켓·ssh 사용자 정의 바인딩.** 기존 문(`--fleet-door`, `--fleet-listen`의
  `/fleet`)이 나르는 NDJSON 위에 A2A 연산을 새 메서드로 추가한다. HTTP 바인딩은 만들지 않는다.
- **(나) HTTP 바인딩 병행.** (가)에 더해 표준 바인딩(JSON-RPC 또는 HTTP+JSON) 하나를 연다. 여는 곳은 두 가지:
  (나-1) 기존 `--fleet-listen` 리스너에 경로 추가, (나-2) 별도 리스너.
- **(다) 전면 교체.** `hand`·`hand-state`·`watch`를 걷어내고 A2A 바인딩만 남긴다.

### 4.2 비교

| 기준 | (가) | (나) | (다) |
|---|---|---|---|
| 새 포트 | 없음 | (나-1) 없음, 기존 옵트인 포트 재사용 / (나-2) 하나 추가 | 바인딩 선택에 따름 |
| 무포트 원칙(`ARCHITECTURE.ko.md:49`, `:1030-1036`) 문구 수정 | 불필요 | (나-1) "같은 일곱 메서드"를 "허용 목록의 메서드"로 고쳐야 함 / (나-2) 원칙 자체 개정 | 개정 |
| 외부 A2A 클라이언트·SDK와 직접 통신 | 불가 (사용자 정의 바인딩은 표준 SDK가 모름) | 가능 — 단 승인 목록에 지문을 넣은 상대만 | 가능 |
| §8.2 well-known 카드 | 불가, 직접 설정·레지스트리로만 | 가능하나 승인된 상대만 볼 수 있음 (핸드셰이크가 먼저 거름) | 가능 |
| §7.2 CA 검증 SHOULD와의 관계 | 해당 없음(ssh) / 지문 고정 이탈 문서화 | 지문 고정 이탈을 **공개 표준 바인딩에서** 정당화해야 함. 일반 SDK가 자체서명 인증서 고정을 지원하는지 **(미검증)** | (나)와 같음 |
| `wire_invariant_test.go:54` 추가 전용 계약 | 지킴 | 지킴 | **깸** |
| 혼합 버전 운용 | 구 메서드 유지로 자연 지원 | 같음 | 전환 기간 동안 양쪽 모두 구현 필요, 끝나면 구버전과 단절 |
| `door.go:53` 허용 목록 변경 | A2A 메서드 추가 | 같음 + HTTP 경로의 허용 규칙 | 전면 재작성 |
| 유지 표면 | 와이어 메서드 군 하나 추가 | 바인딩 둘(사용자 정의 + 표준), §5.1 기능 동등 MUST가 둘 사이에 걸림 | 바인딩 하나 |
| 공격면 | 현행과 같음 | 기존 TLS 문에 HTTP 라우터·JSON-RPC 파서가 붙음 | (나)와 같음 + 레거시 제거 |
| 클라이언트 영향 (JetBrains `core`의 `HandServer` 등) | 없음 (구 메서드 유지) | 없음 | 모두 수정. 범위는 **(미검증)** |

### 4.3 어느 선택지든 정해야 하는 것

| # | 결정 사항 | 고려할 사실 |
|---|---|---|
| D1 **포트** | (나)라면 `--fleet-listen` 재사용(나-1)인가 별도 리스너(나-2)인가. 기본값은 여전히 닫힘인가 | 현행 리스너는 옵트인이고 낯선 상대에게 아무것도 알려주지 않는다(`admitted.go` 머리 주석). 공개 카드 발견과 이 성질은 양립하지 않는다 |
| D2 **인증** | ssh 바인딩의 Agent Card `securitySchemes`를 어떻게 적는가. mTLS 문은 `mtlsSecurityScheme` + 지문 고정을 어떻게 문서화하는가. 승인 목록 지문을 §13.1의 "호출자 권한 범위" 단위로 쓰는가 | `ListTasks`·`GetTask`·`CancelTask`는 호출자 범위로 잘라야 MUST(§13.1). 현행 영수증은 아는 사람이면 누구나 물을 수 있다 **(미검증 — 영수증과 요청자를 묶는 검사가 있는지 확인 안 함)** |
| D3 **버전 협상** | A2A 지원을 어떻게 광고하는가 | 현행 `about` 핸드셰이크의 `caps`(`protocol.go:1165`)에 이름 하나를 추가하는 방식이 기존 관례와 맞는다 **(제안 이름: `a2a-v1`)**. A2A 쪽 버전은 `A2A-Version` 서비스 파라미터(§3.6). `ProtoVersion`(`protocol.go:1157`)을 올릴지는 별개 — 현행 주석상 "상대가 협상하는 능력이 생길 때" 올린다 |
| D4 **혼합 버전 상호운용** | 아래 4.4의 네 경우 각각의 동작 | 문(door)을 돌리는 바이너리와 데몬 바이너리의 버전이 다를 수 있는지 **(미검증)** — 다를 수 있다면 문 허용 목록이 데몬보다 낡아 새 메서드를 거절하는 경우가 생긴다 |
| D5 거절 표현 | `Hand` 거절을 오류로 낼지 `REJECTED` 태스크로 낼지 | 현행 주석은 "거절도 답이며 와이어에서 문장을 담는 곳은 `Err` 하나"라고 한다(`protocol.go:1185-1186`) |
| D6 `looking` 확장의 `required` | 질문이 일로 실행될 위험 대 상호운용 | §4.6.3 |
| D7 발행 연산 | `capability*`를 A2A로 옮기는가 | A2A에 대응 연산 없음 |
| D8 취소 의미론 | 큐 대기분만인가, 진행 중 턴까지인가 | 현행 원격 취소 경로 없음 |

### 4.4 혼합 버전 경우의 수 ((가)·(나) 기준)

| 요청 측 | 수신 측 | 동작 |
|---|---|---|
| 신 | 신 | `about`의 `caps`에 `a2a-v1`**(제안 이름)** 이 있으면 A2A 메서드 사용 |
| 신 | 구 | `caps`에 없음 → `hand`/`hand-state`/`watch`로 내려감. 현행 `PeerInfo.Supports`(`internal/adapter/daemon/client.go:369`)·`Client.PeerSupports`(`:60`) 관례 그대로 |
| 구 | 신 | 구 메서드가 그대로 있으므로 변화 없음 |
| 신 | 신 데몬 + 구 문 | 문이 새 메서드를 거절 → 요청 측은 거절 문장을 보고 구 메서드로 재시도해야 함. 이 경우를 "모르는 메서드"와 구분할 수 있는 신호가 현재 문 오류 문장뿐이다 (`fleetnet.go:148-149`) |

(다)는 "신-구", "구-신" 두 줄이 단절된다.

---

## 5. 단계별 이행 계획

선택지에 따라 끝나는 단계가 다르다. (가)는 3단계까지, (나)는 4단계까지, (다)는 5단계까지 간다.

```mermaid
flowchart TD
    P0[0단계: 바인딩 명세 문서와 골든 파일] --> P1[1단계: Handover-Task 변환 계층]
    P1 --> P2[2단계: 와이어에 A2A 메서드 추가, caps 광고, 문 허용 목록]
    P2 --> P3[3단계: hand_off 툴이 caps 보고 A2A 우선 사용]
    P3 --> P4[4단계: HTTP 바인딩]
    P4 --> P5[5단계: 구 메서드 제거]
```

| 단계 | 내용 | 와이어 변화 | 검증 |
|---|---|---|---|
| 0 | 바인딩 명세 문서(§12.1 문서화 MUST), 바인딩 URI 확정, A2A JSON 골든 파일 작성 | 없음 | 골든 파일이 A2A `a2a.proto` 기준 JSON 형식과 맞는지 검사 — 검사 도구는 미정 **(미검증: 공식 JSON 스키마는 빌드 산출물이며 저장소에 커밋되지 않는다고 §1.4가 적음)** |
| 1 | `Handover` ↔ `Task`/`StreamResponse` 순수 변환. 필요 시 `Handover`에 `queued`**(제안 이름)** 추가 | 필드 추가만 | 변환 단위 시험 + 골든 비교. `TestWireStructsAreAdditiveOnly`에 새 필드 이름을 고정 목록으로 추가 |
| 2 | 데몬에 A2A 메서드 추가(이름은 JSON-RPC 이름 그대로 `SendMessage` 등을 쓸지, 소문자 하이픈 관례를 따를지 결정), `capsOf`에 광고, `doorAllows`에 추가, `CancelTask`·`ListTasks` 구현 | 메서드·필드 추가만 | 아래 혼합 버전 시험 행렬 |
| 3 | `companion` 툴이 `caps`를 보고 A2A 경로를 고르고, 없으면 구 경로 | 없음 | 4.4의 네 경우 각각 통합 시험 |
| 4 | (나) 전용: 표준 바인딩 하나를 `--fleet-listen`(또는 별도 리스너)에 | HTTP 경로 추가 | §5.1 기능 동등: 같은 요청을 두 바인딩에 보내 같은 Task를 받는지 |
| 5 | (다) 전용: 구 메서드 제거 | **추가 전용 계약 파기** | `wire_invariant_test.go`의 고정 목록 수정이 필요하다는 것 자체가 리뷰 대상 |

### 5.1 와이어 골든

- 대상: `SendMessage` 요청·응답, `GetTask` 응답의 상태 다섯 가지(SUBMITTED/WORKING/COMPLETED/FAILED/REJECTED),
  `SubscribeToTask` 스트림 한 벌(스냅숏 → 상태 갱신 → 종료), 오류 응답 각 A2A 오류 유형별 하나.
- 위치 **(제안 이름)**: `internal/adapter/daemon/testdata/a2a/*.golden.json`.
- 규칙: 골든은 바이트 비교가 아니라 JSON 의미 비교로 한다(필드 순서 무관). 바인딩 URI가 바뀌지 않는 한
  골든의 필드를 지우거나 이름을 바꾸면 실패 — 현행 추가 전용 시험과 같은 철학.

### 5.2 혼합 버전 시험

- 행렬: 4.4의 네 경우 × 경로 셋(로컬 소켓, ssh 문, mTLS 문).
- 구 쪽은 "A2A caps를 광고하지 않는 가짜 엔진"으로 흉내 낸다. `wire_invariant_test.go`의 `handshakeEngine`
  (`:73`)이 이미 같은 방식의 가짜다.
- 확인할 것: (1) 신→구에서 A2A 메서드를 한 번도 보내지 않는다, (2) 구→신에서 `hand`/`hand-state`/`watch`
  응답이 바이트 수준으로 이전과 같다, (3) 신 데몬 + 구 문에서 거절 후 구 경로로 내려가 답을 받는다.

---

## 6. 범위 밖

- Push notification(웹훅). 상대에게 역방향 HTTP 연결을 요구하므로 세 선택지 모두 `pushNotifications: false`를 전제로 했다.
- 콘솔(`clients/web`)·편집기 클라이언트의 로컬 표면. 이 문서는 머신·컴패니언 사이의 위임만 다룬다.
- 승인 목록·초대(`/fleet/join`) 흐름의 변경.
