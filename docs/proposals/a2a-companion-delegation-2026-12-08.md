# 제안: 컴패니언 위임(hand_off · fleet)을 A2A로 옮기는 방법

[↑ 아키텍처](../ARCHITECTURE.ko.md) · [머신 사이의 경계](fleet-boundary-2026-08-12.md)

> **상태: 설계 제안. 0단계 게이트 확인과 1단계(변환 계층·A2A 골든)까지 구현(CASE-81, 결과는 §5.3). 2–5단계는 미구현.**
> 대상 명세는 A2A(Agent2Agent) Protocol **v1.0.0**
> (<https://a2a-protocol.org/latest/specification/>, 2026-12-08 열람)이다.
>
> **채택안: (다) 전면 교체** (사용자 결정, CASE-75). `hand`·`hand-state`·`watch`를 걷어내고
> **A2A JSON-RPC 2.0 바인딩 하나**만 남긴다. 그 바인딩은 `--fleet-listen`의 HTTPS(TLS 1.3, 지문 고정 mTLS)
> 위에서만 돌며, **같은 머신 안의 위임도 루프백(127.0.0.1) HTTPS를 거치도록 강제한다.**
> 첫 판(CASE-73, `99d5346cd`)은 세 선택지를 권고 없이 비교했다. 이 개정판은 그 비교(§4.2)를 남기고,
> 채택 이유와 결정 사항 D1–D8의 확정안, 컷오버 계획을 적는다.

## 표기 규칙

| 표기 | 뜻 |
|---|---|
| `path:line` | 이 개정판을 쓰며 기준 커밋 `99d5346cd`에서 직접 읽어 대조한 위치. 첫 판이 `8613c169c`에서 인용한 행은 모두 재대조했고 바뀐 곳이 없다 |
| **(미검증)** | 코드나 명세와 대조하지 않은 주장. 추정이거나, 대조할 범위 밖이다 |
| **(제안 이름)** | 소스에도 A2A 명세에도 없는, 이 문서가 처음 붙인 이름 |
| §n.n | A2A v1.0.0 명세의 절 번호 |

---

## 0. 요약

- 현행 위임은 데몬 와이어의 세 메서드 `hand`·`hand-state`·`watch`로 이루어지고, 머신을 건널 때는
  일곱 메서드만 통과시키는 문(`--fleet-door` ssh 강제 명령, 또는 `--fleet-listen` mTLS 문)을 지난다.
  로컬과 원격은 이미 한 경로다: 요청 측 툴은 대상이 옆자리든 먼 머신이든 `handAcross`로 보낸다
  (`internal/adapter/tool/companion/hand.go:311`).
- **채택: (다).** 위 세 메서드와 ssh 문을 없애고, A2A의 `SendMessage`·`SendStreamingMessage`·`GetTask`·
  `SubscribeToTask`·`CancelTask`·`ListTasks`를 JSON-RPC 2.0으로 `--fleet-listen` 리스너에서 받는다.
  원격은 지금처럼 옵트인 주소에서, 로컬은 **항상 켜지는 루프백 리스너**에서 받는다(D1).
- 대가: 무포트 원칙(`docs/ARCHITECTURE.ko.md:49`, `:1030-1036`)을 개정한다(§7). 와이어 추가 전용 계약
  (`internal/adapter/daemon/wire_invariant_test.go:54`)은 **폐기하지 않고 범위를 좁혀 유지**하며, 위임 와이어는
  새 계약(A2A 골든)으로 옮긴다(§4.5). 구버전 magi와는 **상호운용하지 않고, 명시적으로 거절하며 업그레이드를
  안내한다**(D4, §5.2).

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
| `Handover` 구조체 (`done`,`answer`,`news`,`over`) | `internal/adapter/daemon/protocol.go:1172` | 일치. 필드는 넷뿐이다. "큐에서 대기 중"은 **필드가 아니라 `news` 문장**("not started yet — it is N of M waiting…")으로만 표현된다(`cmd/magi/hand.go:416-419`) |
| `Taker` 인터페이스 (`Hand`, `Handed`, `Watch`) | `internal/adapter/daemon/protocol.go:1183-1208` | 일치. `Watch`는 `:1208` |
| `Taker` 구현 | `cmd/magi/hand.go:388`(`Handed`), `:442`(`Watch`), `:408`(`state`) | 둘 다 같은 `state`를 쓴다 |
| `hand`·`hand-state` 디스패치 | `internal/adapter/daemon/doors.go:166-167` | 일치. 둘 다 `answerHand`(`doors.go:732`)로 간다. `Hand` 호출은 `:739`, `Handed`는 `:746` |
| `watch` 디스패치 | `internal/adapter/daemon/streams.go:62`, 본체 `:255` | `answers` 표가 아니라 `streams` 표에 있다. 끝나면 `Response{OK:true, Over:true}`를 쓴다(`:290`) |
| 클라이언트 쪽 송신 | `internal/adapter/daemon/client.go:69`(hand), `:85`(watch), `:320`(hand-state) | 일치 |
| 요청 측 툴 | `internal/adapter/tool/companion/hand.go:311`(→`handAcross`), `across.go:68`(`handAcross`), `:88`(`cl.Hand`), `:239`(`watchAcross`), `:275`(`cl.Watch`), `:331`(`ask` → `:337` `cl.Handed`) | 로컬·원격 공통. 어디로 닿을지는 `Reach`(`across.go:61`, 주입은 `cmd/magi/main.go:907`의 `reachCompanion`)가 정한다. `reachCompanion` 내부의 ssh·TLS 선택 규칙은 **(미검증)** |
| 와이어 `Request.Looking` | `internal/adapter/daemon/protocol.go:706` | 일치 (`json:"looking,omitempty"`) |
| 와이어 `Response.Handover` | `internal/adapter/daemon/protocol.go:908` | 일치 |
| 핸드셰이크 버전 `ProtoVersion = 1`, `Caps()` | `internal/adapter/daemon/protocol.go:1157`, `:1165`; `capsOf`는 `doors.go:1031` | 일치. `about` 응답의 `proto`·`caps` 필드(`protocol.go:915-916`)로 실린다 |

### 1.3 fleet 문: 허용 메서드 일곱 개

`cmd/magi/door.go:53`의 상수와 `:71-73`의 `doorAllows`가 같은 일곱 개를 허용 목록으로 갖는다.

```
about, hand, hand-state, watch, capabilities, capability, capability-call
```

- 허용 목록(allow-list)이지 거부 목록이 아니다. 새 메서드는 여기에 **명시적으로 추가하지 않으면 문을 건너지 못한다**.
- 같은 `doorAllows`를 mTLS 문도 호출한다(`cmd/magi/fleetnet.go:147`). 단, `exp-sync` 하나는 문이 직접
  답하는 머신 수준 메서드로 허용 목록보다 먼저 처리된다(`fleetnet.go:143-146`).
- `--fleet-listen`은 데몬 안이 아니라 **별도 실행 모드**다(`cmd/magi/run_dispatch.go:42`, `fleetnet.go:541`의
  `fleetServe`). 한 머신(계정)의 문 하나가 발행된 여러 컴패니언 소켓으로 중계한다(`fleetnet.go:152-165`).
- 참고: `fleetnet.go` 주석 두 곳(`:27`, `:117`)은 아직 "four methods"라고 적고 있고, `fleet-boundary-2026-08-12.md`
  §2도 네 개 시절의 기록이다. 현재 코드는 일곱 개다. 이 문서는 코드를 따른다.

### 1.4 신원과 승인: ed25519 + 수기 승인 목록

| 무엇 | 위치 | 대조 결과 |
|---|---|---|
| 머신 신원 키 생성 (ed25519) | `internal/adapter/identity/identity.go:108` | `ed25519.GenerateKey`. 서명·검증은 `:206`, `:243` |
| 지문 | `identity.go:99` (`FingerprintOf`), `:247` (`FingerprintOfKey`) | `SHA256:…` 형식 |
| 승인 목록 파일 `fleet-admitted` | `internal/adapter/identity/admitted.go:30` | authorized_keys 모양: `지문 라벨 [host:port]`. 사람이 손으로 넣고 지운다 |
| TLS 핸드셰이크 단계 검증 | `admitted.go:142` (`VerifyAdmitted`), `:173` (`VerifyAdmittedOrInviting`) | CA 없이 지문만 대조. 목록에 없는 상대는 핸드셰이크에서 실패해 **프로토콜·버전·컴패니언 목록을 아무것도 알 수 없다** |
| mTLS 리스너 설정 | `cmd/magi/fleetnet.go:77-90` | TLS 1.3 최소, `RequireAnyClientCert` + 위 검증 함수, `net.Listen("tcp", addr)` |
| 경로 단위 재검사 | `fleetnet.go:64-73` | `/fleet`은 핸드셰이크를 통과했어도 `identity.PeerOf`로 다시 승인 여부를 본다(초대 창이 열려 있으면 낯선 상대도 핸드셰이크를 통과하므로) |

ssh 문 쪽 승인은 `authorized_keys`의 `command="magi --fleet-door",restrict,no-pty` 줄이다(`door.go` 머리 주석).

### 1.5 와이어 추가 전용(additive-only) 시험

`internal/adapter/daemon/wire_invariant_test.go:54`의 `TestWireStructsAreAdditiveOnly`가 `Request`,
`Response`, `cluster.Member`, `daemon.Info`의 JSON 필드 이름 목록을 고정한다(`:55-69`). 필드를 **추가**하는 것은
허용되고, 목록에 있는 이름을 **지우거나 바꾸면** 실패한다(`requireFields`, `:39`). 이유는 시험 주석 그대로:
구버전 상대는 이 이름으로 읽고, `encoding/json`은 모르는 필드를 말없이 버려 "형식 오류"가 아니라
"그럴듯한 오동작"이 되기 때문이다.

고정 목록 중 위임 전용인 것은 `Request`의 `looking`과 `Response`의 `handover` 둘이다. 나머지(`method`, `name`,
`out`, `error`, `proto`, `caps` …)는 콘솔·편집기 등 유닉스 소켓 UI 프로토콜이 함께 쓴다. 이 구분이 §4.5의
계약 처리 방침을 정한다.

### 1.6 `Watch`·`Handed`의 실제 동작 (첫 판의 미검증 항목 해소)

| 질문 | 코드가 하는 일 | A2A 요건과의 차이 |
|---|---|---|
| 구독 직후 현재 상태를 주는가 | 준다 — "looks BEFORE it waits"(`cmd/magi/hand.go:440-441`, 루프 `:460-475`). **단 영(zero) 상태(진행 중, 소식 없음)는 보내지 않는다**(`:464-467`) | §3.1.6은 첫 이벤트로 현재 Task 스냅숏을 MUST로 요구한다. 변환 계층이 영 상태를 `TASK_STATE_WORKING` 스냅숏으로 내보내야 한다 |
| 이미 끝난 영수증을 구독하면 | 마지막 상태(`Done` 또는 `Over`)를 한 번 보내고 끝난다(`:473-475`), 스트림 끝에 `Over` 프레임(`streams.go:290`) | §3.1.6은 종료된 태스크 구독을 `UnsupportedOperationError`로 답하라고 한다. 바인딩이 구독 전에 상태를 보고 거절해야 한다 |
| 모르는 영수증 | `Handed`·`Watch` 모두 같은 문장의 오류(`hand.go:393-399`, `:447-450`). 모름·재시작·만료를 일부러 구분하지 않는다 | `TaskNotFoundError`(-32001) 하나로 대응된다. 구분하지 않는 현행 방침과 맞다 |
| 영수증과 요청자의 결속 | **없다.** `Handed`는 영수증 문자열만 본다(`hand.go:388-401`). 영수증을 아는 쪽은 누구나 묻는다 | §13.1은 `GetTask`·`ListTasks`·`CancelTask`를 호출자 권한 범위로 자르라고 MUST. 새로 결속해야 한다(D2) |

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

`:1035-1036`의 괄호와 `cmd/magi/fleetnet.go:57-113`이 보여 주듯, **옵트인 TCP 리스너는 이미 있다.**
`--fleet-listen <addr>`(환경변수 `MAGI_FLEET_LISTEN`, `cmd/magi/main.go:435`)을 준 머신만 연다. 그 리스너는:

- HTTP/1.1 위 TLS 1.3, 경로 둘: `/fleet`(요청 하나 = POST 하나, `watch`만 응답 본문을 열어 둔 채 NDJSON
  스트림)과 `/fleet/join`(초대 소비) — `fleetnet.go:46`, `:50`, `:122-182`.
- 인증은 ed25519 자체서명 인증서 + 승인 목록 지문 고정. CA 없음.
- 그리고 이미 "자격증명을 갖지 않는다"(`:49`)와 다르다: 머신 신원 키(`identity.go:108`)가 곧 자격증명이다.
  원칙 문구는 ssh 문 시절에 머물러 있다.

(다)를 택하면서 원칙과 실제로 달라지는 것은 하나다: **기본값에서 루프백 포트가 하나 열린다**(D1). 외부
노출(비루프백 주소)은 지금처럼 옵트인으로 남는다.

| 질문 | 현행 답 | (다) 채택안 |
|---|---|---|
| 기본값에서 포트가 열리는가 | 아니오 (ssh만) | **루프백 하나는 열린다.** 비루프백은 옵트인 |
| 열린다면 누구에게 보이는가 | 승인 목록에 있는 지문만 | 같음. 루프백도 mTLS 지문 검사를 지난다(같은 머신의 다른 계정·프로세스를 막기 위해) |
| 서버 신원 확인 방식 | 지문 고정 | 지문 고정 유지. §7.2의 CA 검증은 **SHOULD**이므로 문서화된 이탈로 남긴다 |
| 공개 well-known 카드(§8.2) | 없음 | 제공하지 않는다. 카드는 승인된 상대에게만 응답한다(D1) |

---

## 3. A2A v1.0.0 대응

### 3.1 연산 대응표 (§3.1, §5.3)

| A2A 연산 (§5.3 JSON-RPC 이름) | 현행 대응 | (다)에서의 확정 동작 |
|---|---|---|
| `SendMessage` | `hand` | `returnImmediately: true`면 `hand`처럼 즉시 SUBMITTED 태스크를 돌려준다. 기본(거짓)이면 종료·중단 상태까지 기다린다(§3.2.2 MUST) — 문 안에서 `Watch`를 끝까지 따라가 마지막 Task를 돌려준다. 거절은 D5 |
| `SendStreamingMessage` | `hand` 직후 `watch` (두 호출) | 문 안에서 한 호출로 합친다. 스트림 첫 이벤트는 Task 스냅숏(§3.1.2). JSON-RPC 바인딩의 스트림 전송은 SSE(`text/event-stream`, `data:` 한 줄이 JSON-RPC 응답 하나이고 `result`가 StreamResponse)다 — §9.1, §9.4.2에서 확인(CASE-81) |
| `GetTask` | `hand-state` | `Handover` → `Task` 변환(§3.2). 모르는 영수증·다른 호출자의 영수증 → `TaskNotFoundError`(-32001) |
| `SubscribeToTask` | `watch` | 첫 이벤트로 스냅숏을 보장(§1.6의 영 상태 보정). 종료된 태스크는 구독 전에 `UnsupportedOperationError` |
| `CancelTask` | **없음** | D8: 큐 대기분만 취소. 진행 중은 `TaskNotCancelableError` |
| `ListTasks` | **없음** | 호출자 지문 범위로 자른다(D2). 데몬이 아는 영수증 목록이 필요하다 — `receipts` 저장소에 열거 메서드가 있는지 **(미검증)** |
| Push notification 4종 | 없음 | `capabilities.pushNotifications: false` → `PushNotificationNotSupportedError`(§3.3.4). 웹훅은 상대에게 역방향 연결을 요구하므로 채택하지 않는다 |
| `GetExtendedAgentCard` | 없음 | `capabilities.extendedAgentCard: false` → `UnsupportedOperationError`(§3.3.4) |

`Taker.Handed` 주석이 "이 영수증을 모름"과 "이 메서드를 모름"을 구분하는데, JSON-RPC에서도
`TaskNotFoundError`(-32001)와 `MethodNotFound`(-32601)로 그대로 갈린다. 구버전 상대가 보내는 `hand` 같은 이름은
같은 -32601에 `ErrorInfo.reason` `MAGI_UPGRADE_REQUIRED`를 실은 D4 안내 오류로 답한다(§5.3 (c)). 그 밖의 모르는 메서드는 `data` 없는 -32601이다.

### 3.2 데이터 대응: `Handover` ↔ `Task`

| `Handover` 상태 | `TaskState` (§4.1.3) | 담는 곳 |
|---|---|---|
| 큐 대기 (`news`가 "not started yet…", `hand.go:416-419`) | `TASK_STATE_SUBMITTED` | 순번은 `status.message` |
| 영 상태 또는 진행 중 소식 | `TASK_STATE_WORKING` | `news` → `status.message` |
| `done: true` | `TASK_STATE_COMPLETED` | `answer` → Artifact의 text Part (§3.7: 결과는 Artifact로 SHOULD) |
| `over: true` | `TASK_STATE_FAILED` | `news` → `status.message` |
| (신규) 취소됨 | `TASK_STATE_CANCELED` | D8 |

- **SUBMITTED를 문장 대조로 가려내지 않는다.** 내부 `Handover`에 구조화된 대기 표시를 둔다
  **(제안 이름: `Queued`)**. (다)에서 `Handover`는 더는 와이어 타입이 아니므로(§4.5) 추가 전용 제약을 받지 않는다.
- `Done`과 `Over`를 하나로 합치지 말라는 `Handover` 주석(`protocol.go:1167-1171`)은 `COMPLETED`/`FAILED`로 지켜진다.
- `INPUT_REQUIRED`·`AUTH_REQUIRED`는 쓰지 않는다. 수신 측이 사람 승인을 기다리는 상황은 지금처럼 `news`
  문장으로 WORKING 안에 싣는다(`hand.go:425-431`의 `StateOf` 경로). 별도 상태로 올리는 일은 범위 밖.

### 3.3 A2A에 없는 것

| 현행 | (다)에서 갈 곳 |
|---|---|
| `looking` | A2A 확장(§4.6), URI **(제안 이름)** `https://github.com/sayaya1090/magi/a2a/ext/looking/v1`, `required: true`(D6) |
| 라벨(`Request.Name`, 누가 물었는가) | `Message.metadata` **(제안 키 이름: `magiLabel`)**. 권한이 아니라 표시용이라는 현행 의미(`admitted.go`의 `Peer.Label` 주석)를 유지. 권한은 지문이 정한다(D2) |
| `capabilities`·`capability`·`capability-call` | D7 |

### 3.4 Agent Card (§8, §4.4.1)

- `about`(`doors.go`의 `answerAbout`)이 주는 설명·버전, 발행 레코드 `daemon.Info`의 `name`·`role`·`can`·`does`
  (`wire_invariant_test.go:67-68` 고정 목록)가 카드의 `name`·`description`·`version`·`skills` 재료다.
  `can`/`does`의 실제 내용 형식과 `skills` 필드별 대응은 **(미검증)**.
- 발견은 §8.2의 "직접 설정"(승인 목록의 `host:port`)과 "레지스트리"(발행 레코드, `cluster.json` 가십)로 한다.
  well-known URI는 승인된 상대에게만 응답하므로 공개 발견 기제로는 쓰지 않는다.
- 카드 서명(§8.4, JWS)은 MAY라 이번 범위에서 하지 않는다. EdDSA JWS의 SDK 호환성은 **(미검증)**.

### 3.5 바인딩 식별

표준 JSON-RPC 바인딩이므로 첫 판의 사용자 정의 바인딩 URI 두 개(유닉스 소켓, ssh 문)는 **쓰지 않는다**.
Agent Card의 `supportedInterfaces`에는 JSON-RPC 바인딩 하나와 엔드포인트 URL 하나만 싣는다.

| 항목 | 값 |
|---|---|
| `protocolBinding` | `JSONRPC` (§4.4.6: 핵심 바인딩 식별 값은 `JSONRPC`·`GRPC`·`HTTP+JSON`). §5.8의 URI 식별은 사용자 정의 바인딩용이라 해당하지 않는다(CASE-81 확인) |
| `protocolVersion` | `1.0` (§3.6: Major.Minor만, 패치 번호는 쓰지 않는다) |
| `url` (원격) | `https://<host>:<port>/a2a/<컴패니언>` **(제안 이름: 경로 `/a2a`)** |
| `url` (로컬) | `https://127.0.0.1:<port>/a2a/<컴패니언>` (D1) |
| 컴패니언 식별 | 현행 `/fleet` 요청 본문의 `socket` 필드(`fleetnet.go:132-135`) 대신 URL 경로. 문은 지금처럼 `publishedHere`(`fleetnet.go:152`)로 발행 여부를 확인하고, 발행되지 않은 이름은 이름 목록을 새지 않게 같은 문장으로 거절한다(`:153-157`) |

---

## 4. 선택지와 채택

### 4.1 세 선택지

- **(가) A2A 데이터 모델 + 유닉스 소켓·ssh 사용자 정의 바인딩.** 기존 문이 나르는 NDJSON 위에 A2A 연산을
  새 메서드로 추가한다. HTTP 바인딩은 만들지 않는다.
- **(나) HTTP 바인딩 병행.** (가)에 더해 표준 바인딩 하나를 연다. (나-1) 기존 `--fleet-listen`에 경로 추가,
  (나-2) 별도 리스너.
- **(다) 전면 교체.** `hand`·`hand-state`·`watch`를 걷어내고 A2A 바인딩만 남긴다. ← **채택**

### 4.2 비교 (첫 판의 중립 비교, 사실 갱신만 반영)

| 기준 | (가) | (나) | (다) |
|---|---|---|---|
| 새 포트 | 없음 | (나-1) 없음 / (나-2) 하나 | 기본 루프백 하나 + 원격은 기존 옵트인 포트 |
| 무포트 원칙 문구 수정 | 불필요 | (나-1) "같은 일곱 메서드" 문구 수정 / (나-2) 원칙 개정 | 개정(§7) |
| 외부 A2A 클라이언트·SDK와 직접 통신 | 불가 | 가능 — 승인된 지문만 | 가능 — 승인된 지문만 |
| §8.2 well-known 카드 | 불가 | 승인된 상대만 | 승인된 상대만 |
| §7.2 CA 검증 SHOULD | 해당 없음(ssh) / 지문 고정 이탈 | 공개 표준 바인딩에서 지문 고정 이탈을 정당화 | (나)와 같음 |
| `wire_invariant_test.go:54` 추가 전용 계약 | 지킴 | 지킴 | 위임 필드 두 개만 깸(§4.5) |
| 혼합 버전 운용 | 구 메서드 유지로 자연 지원 | 같음 | 지원하지 않음. 명시적 거절과 안내(D4) |
| `door.go:53` 허용 목록 | A2A 메서드 추가 | 같음 + HTTP 경로 규칙 | 메서드 허용 목록 → JSON-RPC 메서드 허용 목록으로 재작성 |
| 유지 표면 | 와이어 메서드 군 추가 | 바인딩 둘, A2A 명세 §5.1 기능 동등 MUST가 둘 사이에 걸림 | 바인딩 하나 |
| 공격면 | 현행과 같음 | TLS 문에 JSON-RPC 파서 추가 + 기존 표면 유지 | TLS 문에 JSON-RPC 파서, ssh 문·구 메서드 제거. 루프백 포트가 새로 생김 |
| 클라이언트 영향 | 없음 | 없음 | Go 툴, VS Code, JetBrains 플러그인 수정(§4.6) |

### 4.3 (다)를 택한 이유, (가)·(나)를 택하지 않은 이유

- **(가)를 택하지 않은 이유.** 사용자 정의 바인딩은 표준 SDK가 모른다. A2A를 들여오는 목적이 "magi 밖의
  에이전트와 같은 말을 쓰는 것"이라면 (가)는 데이터 모델 이름만 바꾸고 그 목적을 달성하지 못한다. 동시에
  §12가 요구하는 사용자 정의 바인딩 명세 문서·상호운용 시험을 바인딩 둘(유닉스 소켓, ssh)에 대해 새로 짊어진다.
- **(나)를 택하지 않은 이유.** 바인딩이 둘(사용자 정의 + 표준)이 되고, A2A 명세 §5.1의 기능 동등 MUST가 그 둘 사이에
  영구히 걸린다. 구 메서드 `hand`·`hand-state`·`watch`도 남으므로 실제로는 **세 표면**을 유지하게 된다.
  코드는 이미 로컬·원격 두 위임 경로를 하나로 합친 상태다(`across.go:130`의 "consolidation of the two hand-off
  paths", `hand.go:311`). (나)는 합쳐 둔 것을 다시 셋으로 가른다. 경로가 여럿일 때 한쪽만 고치는 결함이 실제로
  얼마나 났는지는 **(미검증)** — 결함 기록을 대조하지 않았다.
- **(다)의 대가를 받아들이는 근거.** 구버전과의 단절은 "그럴듯한 오동작"이 아니라 **명시적 거절**로 드러나게
  만들 수 있다(D4, §5.2) — 추가 전용 계약이 막으려던 것은 말없는 오동작이지 단절 자체가 아니다. 그리고 위임
  표면이 하나가 되어, 로컬·원격·외부 SDK가 같은 코드 경로를 탄다. **로컬도 루프백 HTTPS로 강제하는 이유가
  이것이다**: 로컬만 유닉스 소켓으로 남기면 그것이 곧 두 번째 바인딩이고, (나)의 문제가 로컬에서 되살아난다.

### 4.4 결정 사항 D1–D8 (확정)

| # | 결정 사항 | 확정 | 근거와 남은 위험 |
|---|---|---|---|
| D1 | **포트** | 바인딩은 `--fleet-listen` 리스너 하나. **로컬 루프백 리스너는 항상 켠다**: 주소 기본값 `127.0.0.1:0`(OS가 고른 포트), 실제 주소는 설정 디렉터리의 파일 **(제안 이름: `fleet-listen.addr`)** 과 발행 레코드 `daemon.Info`의 새 필드 **(제안 이름: `a2a`)** 로 알린다. 비루프백 주소는 지금처럼 `--fleet-listen <addr>`/`MAGI_FLEET_LISTEN`으로만 연다. 계정·머신당 리스너 하나 | 현행 `--fleet-listen`은 별도 실행 모드라(`run_dispatch.go:42`) 누군가 띄워야 한다. 첫 데몬이 없으면 띄우는 방식과 서비스로 상주시키는 방식 중 무엇으로 "항상"을 보장할지는 구현 단계 결정 **(미검증: 여러 데몬이 동시에 기동할 때의 경합)**. 공개 well-known 카드는 제공하지 않는다 |
| D2 | **인증** | 로컬·원격 모두 mTLS + 지문 고정(현행 `VerifyAdmitted`, `admitted.go:142`). 로컬 호출자는 **이 머신의 신원 인증서**를 제시하고, 문은 자기 지문을 승인된 것으로 본다 **(제안)**. Agent Card `securitySchemes`에는 `mtlsSecurityScheme`(§4.5.6)만 싣는다. §13.1 호출자 범위 단위는 **상대 지문**: `SendMessage` 때 태스크에 호출자 지문을 묶고, 다른 지문의 `GetTask`·`SubscribeToTask`·`CancelTask`는 `TaskNotFoundError`, `ListTasks`는 자기 지문 것만 | 현행 영수증에는 요청자 결속이 없으므로(§1.6) 새로 생기는 보호다. 한계: 한 머신의 모든 로컬 호출자(Go 툴, 편집기)가 같은 지문을 쓰므로 로컬 안에서는 서로의 태스크가 보인다 — 현행(영수증만 알면 누구나)보다 좁지만 프로세스 단위는 아니다. JVM·Node.js의 TLS 1.3 ed25519 클라이언트 인증서는 **시제품으로 확인했다**(§5.3 (a)): JBR·JDK 17/21/25·시스템 Node.js는 그대로 된다. **VS Code 내장 Electron(BoringSSL)은 기본 ClientHello에 ed25519 서명 알고리즘을 싣지 않아 인증서와 무관하게 핸드셰이크가 실패**하므로, VS Code 클라이언트는 TLS 옵션 `sigalgs`에 `ed25519`(소문자)를 반드시 명시한다 — 3단계 구현 제약 |
| D3 | **버전 협상** | A2A 쪽은 `A2A-Version` HTTP 헤더(§3.6). 명세는 같은 값을 요청 파라미터로 주는 것도 허용하므로(§3.6.1 MAY) 둘 다 읽는다. `1.0`만 받는다. 헤더가 비어 있으면 명세상 0.3으로 해석해야 하므로(§3.6.2) `VersionNotSupportedError`(-32009)로 거절한다. magi 쪽 `ProtoVersion`(`protocol.go:1157`)은 **2로 올린다** — 이 값은 유닉스 소켓 UI 프로토콜의 `about` 핸드셰이크에 실리므로, 위임 메서드가 사라졌다는 사실을 UI 클라이언트가 알 수 있다. `caps`에서 위임 관련 이름은 빼고 A2A 엔드포인트 존재는 caps가 아니라 발행 레코드(D1)로 알린다 | `caps`에 지금 어떤 이름들이 있는지와 위임 관련 이름이 있는지는 **(미검증)** — `capsOf`(`doors.go:1031`) 본문을 대조하지 않았다 |
| D4 | **혼합 버전** | 상호운용하지 않는다. **모든 단절 지점에서 "상대가 구버전/신버전이니 magi를 올려라"를 상대가 읽을 수 있는 형식으로 말한다.** 구 클라이언트에게는 구 형식(`Response{Err: …}`)으로, 신 클라이언트에게는 JSON-RPC 오류로. 경우별 동작은 §5.2 표 | 구 형식으로 안내하려면 신 바이너리가 `/fleet` 경로와 `--fleet-door` 모드를 **거절 전용 묘비**로 남겨야 한다(§5 4단계). 묘비 제거 시점은 범위 밖 |
| D5 | **거절 표현** | `Hand` 거절은 **JSON-RPC 오류**로 낸다. `REJECTED` 태스크로 만들지 않는다. 오류의 `data`(§9.5: `@type`을 가진 객체의 배열)에 `type.googleapis.com/google.rpc.ErrorInfo`를 싣는다. `domain`은 `magi`, `reason`은 **(제안 이름)** `MAGI_COMPANION_REFUSED`, 메시지는 현행 거절 문장 그대로. **코드는 -32004**(`UnsupportedOperationError`와 같은 코드, CASE-81 사용자 결정, §5.3 (c)) | 거절은 영수증이 발급되기 전에 일어난다(`doors.go:739`에서 `Hand`가 오류를 돌려주면 id가 없다). 태스크 id 없이 `REJECTED` 태스크를 만들면 조회할 수 없는 태스크가 생긴다. 현행 주석의 "거절도 답이며 문장을 담는 곳은 하나"(`protocol.go:1185-1186`)와도 맞는다. A2A 오류 9종(§5.4) 중 거절과 정확히 같은 것은 없어, 가장 가까운 표준 코드를 다시 쓰고 `reason`으로 구분한다 — §5.3 (c) |
| D6 | **`looking` 확장** | `required: true`. 확장을 선언하지 않은 클라이언트의 요청은 `ExtensionSupportRequiredError`(-32008)로 거절(§3.3.4에서 이름·코드 확인, CASE-81). 활성화는 `A2A-Extensions` 요청 헤더, 값은 `Message.metadata`의 확장 URI 키 아래 `{"looking": true}` | `required: false`면 확장을 모르는 외부 클라이언트의 "질문"이 **일로** 실행된다(§4.6.3). 쓰기 턴이 질문으로 위장되는 것보다, 외부 SDK가 헤더 하나를 더 보내야 하는 쪽이 싸다. magi끼리는 모두 신버전이므로(D4) 상호운용 비용이 없다 |
| D7 | **발행 연산** | `capabilities`·`capability`는 Agent Card `skills`로 옮긴다(설명은 카드에). `capability-call`은 A2A 확장 **(제안 이름: `https://github.com/sayaya1090/magi/a2a/ext/capability/v1`)** 아래의 JSON-RPC 메서드 **(제안 이름: `magi/capabilityCall`)** 로 둔다 | 단일 바인딩 원칙상 구 메서드로 남길 수 없다. A2A 확장이 새 RPC 메서드를 정의하는 것은 **허용된다**(§5.3 (b), 확장 문서의 "Method Extensions"). 조건: 새 메서드도 핵심 메서드와 같은 인증·인가를 지나야 한다(MUST) — 지문 결속(D2)을 그대로 적용한다 |
| D8 | **취소 의미론** | `CancelTask`는 **큐 대기분만** 취소(`TASK_STATE_CANCELED`). 진행 중 턴은 `TaskNotCancelableError` | 진행 중 턴은 수신자 워크스페이스에 쓰는 중일 수 있고, 원격에서 턴을 끊는 경로는 지금 없다(`Taker`에 취소 메서드 없음, `protocol.go:1183-1208`; 요청 측 `cancel`은 로컬 context일 뿐, `across.go:79-80`, `:240`). 진행 중 취소는 별도 제안으로 넘긴다. 큐에서 빼는 내부 연산 이름은 **(제안 이름: `Taker.Withdraw`)** |

### 4.5 와이어 추가 전용 계약의 처리: 폐기가 아니라 **범위 축소 + 새 계약**

- `TestWireStructsAreAdditiveOnly`(`wire_invariant_test.go:54`)는 **유지한다.** `Request`·`Response`는 위임이
  사라져도 유닉스 소켓 UI 프로토콜(콘솔·VS Code·JetBrains)이 계속 쓰고, `cluster.Member`·`daemon.Info`는
  머신 간·빌드 간 계약으로 그대로 남는다(시험 주석 `:63-65`). 이 계약을 폐기하면 위임과 무관한 표면의
  보호까지 잃는다.
- 고정 목록에서 **위임 전용 이름 둘만** 지운다: `Request`의 `"looking"`(`:56`), `Response`의 `"handover"`(`:59`).
  지우는 커밋은 컷오버 커밋 하나로 한정하고, 시험 안에 이 문서를 가리키는 주석으로 "의도된 단 한 번의
  파기"임을 적는다. 이 두 이름은 다른 메서드가 재사용하지 않도록 **예약 목록** **(제안 이름: `retiredFields`)** 으로
  옮겨, 같은 이름이 다른 뜻으로 되살아나면 실패하게 한다 — 구 클라이언트가 그 이름을 옛 뜻으로 읽기 때문이다.
- `daemon.Info`에는 D1의 엔드포인트 필드를 **추가**한다(계약 안에서 허용).
- 위임 와이어의 새 계약은 **A2A 골든**(§5.1)이다: 바인딩 버전(`A2A-Version: 1.0`)이 같은 동안 골든의 필드를
  지우거나 이름을 바꾸면 실패. 같은 철학(말없는 오동작 금지)을 A2A 쪽으로 옮긴 것이다.

### 4.6 클라이언트 수정 범위 (코드 대조)

`hand`·`hand-state`·`watch`를 와이어에서 직접 쓰는 곳 전부. `grep`으로 Go·Kotlin·TypeScript·JavaScript 소스
전체를 찾았다(`node_modules` 제외).

| 클라이언트 | 위치 | 쓰는 메서드 | 바꿀 내용 |
|---|---|---|---|
| Go 요청 측 툴 (`hand_off`) | `internal/adapter/tool/companion/hand.go:311`, `across.go:68-337` | hand, watch, hand-state | `daemon.Client` 대신 A2A JSON-RPC 클라이언트 **(제안 이름: `a2a.Client`)**. `SendStreamingMessage` 한 호출로 접수+구독. 끊기면 `SubscribeToTask` 재호출(스냅숏이 오므로 유실 없음), 폴링 폴백은 `GetTask` |
| Go 데몬 클라이언트 | `internal/adapter/daemon/client.go:69`, `:82-85`, `:320` | 셋 다 | 메서드 제거. `PeerSupports`(`:60`)·`PeerInfo.Supports`(`:369`)는 위임 판단에 쓰지 않게 된다 |
| Go 데몬 서버 | `doors.go:114-115`(press 표), `:166-167`, `:732-751`; `streams.go:62`, `:255-292` | 셋 다 | 디스패치에서 제거. `Taker`는 문(door) 프로세스가 내부 중계로만 부른다(§5 2단계) |
| Go 문 | `cmd/magi/door.go:53`, `:71-73`, `:146`; `cmd/magi/fleetnet.go:122-182`, `:358` | 셋 다 | `/fleet`·ssh 문은 거절 전용 묘비로(D4). 새 경로 **(제안 이름: `/a2a/<컴패니언>`)** 추가 |
| Go `Taker` 구현 | `cmd/magi/hand.go:388-475` | — | 영 상태 스냅숏 보정, 종료 태스크 구독 거절, 호출자 지문 결속, `Queued`·`Withdraw`(제안 이름) |
| VS Code | `clients/vscode/src/ide/handoff.ts:77`(hand), `:105`(hand-state); 타입 `clients/vscode/src/core/protocol.ts:280-282` | hand, hand-state | 유닉스 소켓 `exchange` 대신 루프백 HTTPS JSON-RPC. 머신 신원 인증서 적재(D2) |
| JetBrains | `clients/jetbrains/plugin/intellij/src/main/kotlin/dev/sayaya/magi/ide/ui/PlanToolWindow.kt:834`(hand-state), `:884`(hand); 타입 `clients/jetbrains/plugin/core/src/main/kotlin/dev/sayaya/magi/ide/model/Wire.kt:308`(`handover`), `:326`(`Handover`); 시험 `CompanionTest.kt:255-262` | hand, hand-state | VS Code와 같음. 거절 처리(`PlanToolWindow.kt:839-843`)는 D5의 JSON-RPC 오류로 |

**수정 대상이 아님 (이름만 같음)**:

- JetBrains `HandServer`(`clients/jetbrains/plugin/core/src/main/kotlin/dev/sayaya/magi/ide/transport/HandServer.kt`)는
  IDE 플랫폼 도구를 데몬에 노출하는 **루프백 HTTP MCP 서버**다(머리 주석: `initialize`, `tools/list`, `tools/call` 등
  MCP 메서드 넷만 구현). 컴패니언 위임 `hand`와 무관하다. `docs/proposals/ide-tools-2026-09-09.md:137`도 같은 서버로 적는다. 첫 판 §4.2가 이를 영향 대상으로 적은 것은 잘못이었다.
- Office 애드인(`clients/excel|powerpoint|word/addin/src/usecase/HandRole.js` 등)의 `'hand'`는 역할 이름
  (`'hand'|'viewer'`)이다. 위임 와이어를 쓰지 않는다.
- 웹 콘솔(`clients/web`)에서는 세 메서드 사용처를 찾지 못했다.
- 위 클라이언트의 문서(`clients/vscode/docs/*`, `clients/jetbrains/docs/TESTING.ko.md` 등)에 위임 서술이 있는지는
  **(미검증)** — 구현 단계에서 함께 고친다.

---

## 5. 컷오버 계획

병행 운영 기간을 두지 않는다. 새 경로를 **기본값이 꺼진 상태로 다 만들어 시험한 뒤, 한 릴리스에서 켜면서
구 경로를 거절 전용 묘비로 바꾼다.** 구·신 위임이 동시에 살아 있는 릴리스는 없다.

```mermaid
flowchart TD
    P0[0단계: 게이트 확인 - 편집기 ed25519 mTLS, 확장 메서드 허용] --> P1[1단계: 변환 계층과 A2A 골든]
    P1 --> P2[2단계: 문에 JSON-RPC 경로, 기본 꺼짐]
    P2 --> P3[3단계: 클라이언트 전부 전환, 기본 꺼짐]
    P3 --> P4[4단계: 컷오버 릴리스 - 켜고, 구 경로를 묘비로]
    P4 --> P5[5단계: 정리 - 데몬 디스패치 제거]
```

| 단계 | 내용 | 사용자에게 보이는 변화 | 검증 |
|---|---|---|---|
| 0 | **게이트.** (a) JVM·Node.js TLS 1.3 클라이언트가 ed25519 클라이언트 인증서를 제시하는지 시제품으로 확인(D2). (b) A2A 확장이 RPC 메서드를 정의해도 되는지 명세 재대조(D7). (c) JSON-RPC 바인딩 식별 값·오류 코드 표를 명세에서 옮겨 적음 | 없음 | 하나라도 막히면 해당 D를 고치고 이 문서를 개정한 뒤 진행 |
| 1 | `Handover` → `Task`/`StreamResponse` 순수 변환. 영 상태 스냅숏 보정, 종료 태스크 판정, `Queued`(제안 이름). A2A 골든 작성 | 없음 | 변환 단위 시험 + 골든(§5.1) |
| 2 | 문(`fleetServe`)에 `/a2a/<컴패니언>`(제안 이름) JSON-RPC 경로. 문 → 데몬 중계는 유닉스 소켓 위 내부 메서드 **(제안 이름: `a2a-relay`)**. 호출자 지문 결속, `CancelTask`(큐 대기분), `ListTasks`. 로컬 루프백 리스너 기동 경로. **기본 꺼짐** 플래그 **(제안 이름: `MAGI_A2A`)** | 없음(꺼짐) | 신-신 통합 시험: 로컬 루프백, 원격 mTLS 각각에서 §3.1 연산 전부 |
| 3 | Go 툴·VS Code·JetBrains를 플래그 아래에서 A2A 클라이언트로 전환(§4.6) | 없음(꺼짐) | 각 클라이언트의 기존 위임 시험을 A2A 경로로 이식(예: `CompanionTest.kt:255-262`) |
| 4 | **컷오버 릴리스.** 플래그 제거(항상 켜짐). `/fleet`의 위임 메서드와 `--fleet-door`는 **거절 전용 묘비**로: 구 형식 `Response{Err}`로 "이 머신은 A2A v1만 받는다, magi를 올려라"를 답한다. 유닉스 소켓의 `hand`·`hand-state`·`watch`도 같은 안내 오류. `ProtoVersion` 2(D3). `wire_invariant_test.go` 목록 정리(§4.5). `docs/ARCHITECTURE.ko.md` 개정(§7) | 구버전 상대와의 위임이 **안내 문장과 함께** 실패한다 | §5.2 혼합 버전 행렬 전부 |
| 5 | 데몬 쪽 `answerHand`·`streamWatch` 본체와 `daemon.Client`의 세 메서드 삭제. `about`·`capabilities` 등 남는 메서드만 유닉스 소켓 UI 프로토콜에 남김 | 없음 | 4단계 행렬 재실행. 묘비 자체의 제거 시점은 범위 밖 |

### 5.1 와이어 골든

- 대상: `SendMessage` 요청·응답(즉시/차단 두 모드), `GetTask` 응답의 상태 다섯 가지
  (SUBMITTED/WORKING/COMPLETED/FAILED/CANCELED), `SubscribeToTask` SSE 한 벌(스냅숏 → 상태 갱신 → 종료),
  `CancelTask` 성공·`TaskNotCancelableError`, 오류 응답은 A2A 오류 유형별 하나와 D4·D5의 magi 안내 오류.
- 위치 **(제안 이름)**: `internal/adapter/a2a/testdata/*.golden.json`.
- 규칙: 바이트 비교가 아니라 JSON 의미 비교(필드 순서 무관). `A2A-Version`이 같은 동안 필드 삭제·개명은 실패.

### 5.2 혼합 버전 시험: 명시적 거절과 안내

상호운용이 아니라 **"말없이 틀리지 않는가"** 를 본다. 모든 칸의 합격 기준은 같다: (1) 위임이 일어나지 않는다,
(2) 사람이 읽는 곳(모델의 툴 결과, 편집기 알림, 로그)에 **어느 쪽이 구버전인지와 "magi를 올려라"** 가 나온다,
(3) 기다림이 시한 없이 걸리지 않는다.

| 요청 측 | 수신 측 / 경로 | 기대 동작 |
|---|---|---|
| 신 | 구 문, mTLS (`/a2a` 없음 → HTTP 404) | 신 클라이언트가 404를 "상대 magi가 A2A 이전 버전"으로 번역해 툴 결과에 적는다. 재시도하지 않는다 |
| 신 | 구 머신, ssh만 열린 상대 | 신 클라이언트는 ssh로 위임하지 않는다. 승인 목록에 `host:port`가 없는 상대에게는 "상대가 `--fleet-listen`을 열고 magi를 올려야 한다"를 적는다 |
| 구 | 신 문, mTLS `/fleet` + `{"method":"hand"}` | 묘비가 `Response{Err:"…A2A v1 only; upgrade magi…"}`로 답한다. 구 클라이언트가 `Err`를 그대로 툴 결과에 싣는다는 것은 `across.go:93`의 주석("the reasons a companion cannot take work are the same sentences the local path…")에 기댄 추정 **(미검증 — 구 바이너리 시험으로 확인할 칸)** |
| 구 | 신 머신, ssh `--fleet-door` | 묘비 모드가 첫 요청에 같은 `Err` 한 줄을 쓰고 끝난다 |
| 구 편집기 | 신 데몬, 유닉스 소켓 `hand`/`hand-state` | 같은 안내 `Err`. JetBrains는 `!r.ok` 분기에서 접수를 종결 처리한다(`PlanToolWindow.kt:839-843`) — 무한 폴링이 아님을 확인 |
| 신 | 신 문 + **구 데몬**(데몬이 재시작 전) | 문의 `a2a-relay`(제안 이름)를 구 데몬이 모른다 → 문이 JSON-RPC 오류로 "이 컴패니언을 재시작하라"를 돌려준다 |
| 신 | 신, `A2A-Version` 헤더 없음(외부 0.3 클라이언트) | `VersionNotSupportedError`(D3) |
| 외부 SDK | 신, `looking` 확장 미선언 | D6의 확장 필수 오류 |

- 경로 축: 로컬 루프백, 원격 mTLS. ssh는 묘비 칸만.
- 구 쪽은 실제 구 바이너리(`99d5346cd` 빌드) 또는 현행 `wire_invariant_test.go`의 `handshakeEngine`(`:73`)처럼
  구 응답을 흉내 내는 가짜로 만든다. 묘비 문장이 구 클라이언트에서 실제로 사람에게 보이는지는 가짜가 아니라
  **구 바이너리로** 한 번은 확인한다.

### 5.3 0단계 게이트 결과 (CASE-81, 2026-12-08)

세 게이트 모두 통과했다. 바뀐 D는 없고, D2에 클라이언트 구현 제약 하나, D5에 코드 값 하나가 더해졌다.

**(a) ed25519 mTLS (D2).** 시제품: `fleetServe`(`cmd/magi/fleetnet.go:77-90`)와 같은 서버 설정(TLS 1.3 최소,
`RequireAnyClientCert`, `VerifyPeerCertificate`로 SPKI SHA-256 지문 고정)에 `identity.create`와 같은 템플릿의 ed25519
자체서명 인증서를 둔 Go 서버. 클라이언트는 magi가 쓰는 PEM(PKCS#8)을 그대로 읽고, 서버도 지문으로 고정한다.
음성 대조 두 개(승인되지 않은 ed25519 인증서, 인증서 없음)를 같이 돌렸다.

| 런타임 | 승인된 인증서 | 미승인 인증서 / 인증서 없음 |
|---|---|---|
| Node.js v24.4.1 (OpenSSL 3) | 통과 — 서버가 `TLS1.3`, `Ed25519`, 해당 지문을 봄 | 거절(alert 42 / 116) |
| JetBrains Runtime 25.0.4+1-b508.27 (IntelliJ 내장) | 통과 | 거절 |
| OpenJDK 17.0.17, 21.0.9 (Microsoft), GraalVM CE 25.0.2 | 통과 | 거절 |
| **VS Code 내장 Electron 43.8.3 (Node v24.22.1, BoringSSL)**, 기본 설정 | **실패** — 서버 로그 `peer doesn't support any of the certificate's signature algorithms`, 클라이언트 alert 40. 인증서를 안 보낸 경우도 같은 실패 | — |
| 같은 Electron, TLS 옵션 `sigalgs: 'ed25519:ecdsa_secp256r1_sha256:rsa_pss_rsae_sha256'` | 통과 | 거절(alert 42 / 116) |

- JVM 쪽 방법: `KeyFactory.getInstance("Ed25519")`로 PKCS#8 키를 읽어 메모리 PKCS12 키스토어에 넣고, `java.net.http.HttpClient` +
  지문만 보는 `X509ExtendedTrustManager`. 키스토어 파일을 따로 만들 필요는 없다.
- **3단계 제약**: VS Code 클라이언트는 `sigalgs`에 `ed25519`를 명시한다. 값은 소문자여야 한다(`Ed25519`는 BoringSSL이
  `INVALID_SIGNATURE_ALGORITHM`으로 거부). 이 실패는 클라이언트 인증서 이전, **서버 인증서**의 서명 알고리즘 협상에서
  난다 — 즉 Electron은 기본값으로는 magi의 어떤 TLS 문에도 닿지 못한다.

**(b) 확장의 새 RPC 메서드 (D7).** 허용된다. A2A 확장 문서(<https://a2a-protocol.org/latest/topics/extensions/>)가
"Extensions allow for extending the A2A protocol with new data, requirements, RPC methods, and state machines"라고 적고,
"Method Extensions (Extended Skills): Adding entirely new RPC methods beyond the core set"을 예로 든다. 같은 문서의 조건:

- 확장이 더한 메서드도 핵심 메서드와 같은 인증·인가 검사를 받아야 한다(MUST). → D2의 지문 결속을 그대로 건다.
- 확장은 핵심 데이터 구조에 필드를 더하거나 enum 값을 늘릴 수 없다. → `Queued`(제안 이름)를 새 상태가 아니라 기존
  `TASK_STATE_SUBMITTED`로 내보내는 §3.2 방침, `looking`·라벨을 `metadata`에 싣는 §3.3 방침과 맞는다.
- 명세 본문 §4.6은 메서드 추가를 언급하지 않는다(확장 지점으로 Message·Artifact만 예시). 허용 근거는 확장 문서 쪽이다.

**(c) JSON-RPC 바인딩 식별·오류 코드 (D3·D5·D6).** 명세에서 옮긴 값:

| 항목 | 값 | 명세 |
|---|---|---|
| `AgentInterface.protocolBinding` | `JSONRPC` | §4.4.6 |
| `AgentInterface.protocolVersion` | `1.0` | §3.6, §4.4.6 |
| 요청 `Content-Type` | `application/json` | §9.1 |
| 메서드 이름 | `SendMessage`, `SendStreamingMessage`, `GetTask`, `ListTasks`, `CancelTask`, `SubscribeToTask`, `GetExtendedAgentCard`, 푸시 4종 | §5.3, §9.4 |
| 스트림 | `text/event-stream`, 이벤트마다 `data: {"jsonrpc":"2.0","id":…,"result":{StreamResponse}}` | §9.4.2 |
| 서비스 파라미터 | HTTP 헤더 `A2A-Version`, `A2A-Extensions`(쉼표 구분) | §3.2.6, §9.2 |
| enum 직렬화 | ProtoJSON 문자열(`TASK_STATE_WORKING`, `ROLE_AGENT`) | §5.5 |
| 오류 세부 | `error.data`는 `@type`을 가진 객체의 배열, `type.googleapis.com/google.rpc.ErrorInfo` 권장, A2A 오류는 `domain: "a2a-protocol.org"`, `reason`은 오류 이름의 UPPER_SNAKE_CASE에서 `Error`를 뺀 것 | §9.5, §10.6 |

| 오류 | JSON-RPC 코드 | `ErrorInfo.reason` |
|---|---|---|
| JSONParseError | -32700 | — |
| InvalidRequestError | -32600 | — |
| MethodNotFoundError | -32601 | — |
| InvalidParamsError | -32602 | — |
| InternalError | -32603 | — |
| TaskNotFoundError | -32001 | `TASK_NOT_FOUND` |
| TaskNotCancelableError | -32002 | `TASK_NOT_CANCELABLE` |
| PushNotificationNotSupportedError | -32003 | `PUSH_NOTIFICATION_NOT_SUPPORTED` |
| UnsupportedOperationError | -32004 | `UNSUPPORTED_OPERATION` |
| ContentTypeNotSupportedError | -32005 | `CONTENT_TYPE_NOT_SUPPORTED` |
| InvalidAgentResponseError | -32006 | `INVALID_AGENT_RESPONSE` |
| ExtendedAgentCardNotConfiguredError | -32007 | `EXTENDED_AGENT_CARD_NOT_CONFIGURED` |
| ExtensionSupportRequiredError | -32008 | `EXTENSION_SUPPORT_REQUIRED` |
| VersionNotSupportedError | -32009 | `VERSION_NOT_SUPPORTED` |
| magi 거절 (D5) | **-32004** | `MAGI_COMPANION_REFUSED`, `domain: "magi"` |
| magi 업그레이드 안내 (D4: 구 메서드 `hand`·`hand-state`·`watch`가 JSON-RPC로 옴) | **-32601** | `MAGI_UPGRADE_REQUIRED`, `domain: "magi"` |
| magi 재시작 안내 (D4: 신 문 + 구 데몬) | **-32603** | `MAGI_RESTART_REQUIRED`, `domain: "magi"` |

- A2A 전용 오류의 `reason` 문자열은 명세가 표로 주지 않는다. §10.6의 규칙(이름을 UPPER_SNAKE_CASE로, `Error` 접미사 제거)과
  §9.5의 예시(`TASK_NOT_FOUND`)로 만들었다.
- **magi 오류에 가장 가까운 표준 코드를 다시 쓰는 이유.** 거절·업그레이드·재시작과 정확히 같은 A2A 유형은 없다.
  코드는 가장 가까운 표준 코드를 다시 쓴다: 거절은 이 컴패니언이 지금 받지 않는 연산이라 -32004, 구 메서드 이름은 이쪽에
  없는 메서드라 -32601, 문 뒤의 데몬이 너무 낡아 중계하지 못하는 것은 이쪽 내부 실패라 -32603. 코드만 읽는 기성
  클라이언트도 대략 맞는 쪽으로 행동하고, magi는 `ErrorInfo`(`domain: "magi"`)의 `reason`으로 구분하며, 사람이 읽을
  안내는 `message`로 한다. (코드, `reason`) 쌍은 모든 오류 유형에서 서로 다르다(`TestErrorKindsAreDistinct`). CASE-81에서
  응용 정의 코드 하나(-31001)와 비교해 사용자가 이 안을 골랐다. 알려진 비용: 거절을 `reason`을 읽지 않는 클라이언트가
  "영구 미지원"으로 오분류할 수 있다. 4단계 컷오버 전까지는 골든만 고치면 바꿀 수 있다.
- 스트림 도중 오류의 SSE 표현은 명세가 따로 적지 않는다. 1단계 골든은 스트림을 열기 **전** 오류(일반 JSON-RPC 응답)만
  고정한다.

### 5.4 1단계 구현 메모 (CASE-81)

`internal/adapter/a2a`에 순수 변환과 와이어 타입만 두었다. 아무것도 리스너에 연결하지 않고 데몬·문·클라이언트에서
가져다 쓰지 않으므로 사용자에게 보이는 변화는 없다. `hand`·`hand-state`·`watch` 경로와 `wire_invariant_test.go`는
건드리지 않았다.

| 제안 이름 | 구현 | 그대로인가, 바꾼 이유 |
|---|---|---|
| 패키지 `internal/adapter/a2a`, 골든 `testdata/*.golden.json` | 같음 | 그대로 |
| `Queued` | `a2a.Progress.Queued` | 이름은 그대로. 자리는 `daemon.Handover`가 아니라 변환 계층의 입력 `Progress`(= `daemon.Handover` + `Queued` + `Canceled`). `Handover`는 컷오버 전까지 와이어 타입이고, 그것을 채우는 `hand.go`의 `state`는 이번 범위에서 바꾸지 않기로 했으므로 2단계의 문이 대기열에서 직접 채운다 |
| (신규) 취소됨 | `a2a.Progress.Canceled` | D8의 `TASK_STATE_CANCELED`를 낼 입력. 제안서에 이름이 없어 새로 붙였다 |
| looking 확장 URI, `magiLabel`, 발행 연산 확장 URI, `magi/capabilityCall` | 상수 `LookingExtension`, `LabelKey`, `CapabilityExtension`, `MethodCapabilityCall` | 값 그대로 |
| `MAGI_COMPANION_REFUSED` | `ErrorInfo.reason` 그대로 | 그대로. D4 안내용 `MAGI_UPGRADE_REQUIRED`·`MAGI_RESTART_REQUIRED`는 새 이름 |
| `Taker.Withdraw`, `a2a.Client`, `a2a-relay`, `/a2a/<컴패니언>`, `MAGI_A2A`, `fleet-listen.addr`, `daemon.Info.a2a`, `retiredFields` | 없음 | 2단계 이후 범위 |

제안서에 없던 결정 셋:

- **`contextId`.** 명세가 서버 쪽 상태 갱신·메시지에 `contextId`를 요구하므로(4.2.1, 4.1.4) 변환은 `Ref{TaskID, ContextID}`를
  받는다. 어떤 값을 넣을지(태스크 id 자체, 또는 같은 요청자의 다음 요청이 이어지는 곁가지 세션)는 문(2단계)이 정한다.
- **결과는 Artifact 하나.** 완료 태스크는 `answer`를 `artifactId: <태스크>-answer`, `name: answer`인 text 아티팩트로만 싣고
  상태 메시지에는 싣지 않는다(명세 3.7). 스트림에서는 그 아티팩트를 COMPLETED 상태 갱신 **앞에** 보낸다.
- **메시지 id는 내용의 함수.** 상태 메시지의 `messageId`는 태스크 id·상태·문장의 해시다. 변환이 카운터 없는 순수 함수여야
  골든이 같은 바이트를 붙들 수 있고, 내용이 다른 두 메시지는 다른 id를 갖는다.

`SendMessage` 수신 쪽 검사(`ReadSendMessage`): looking 확장 미활성 → -32008, `messageId` 없음·역할이 `ROLE_USER` 아님·part 없음
→ -32602, text가 아닌 part → -32005, 기존 `taskId`로 이어 보내기 → -32004(magi에는 이어 갈 턴이 없다). 버전은 `1.0`만
받고 패치 번호는 무시한다. 구 문 메서드 일곱 개(`about` 포함)가 JSON-RPC로 오면 -32601 대신 D4의 업그레이드 안내다.

#### 2단계 구현 메모 (CASE-86)

문(`cmd/magi/a2adoor.go`)과 컴패니언 쪽 중계(`cmd/magi/a2arelay.go`), 데몬의 중계 통로(`internal/adapter/daemon/relay.go`)를
더했다. 전부 `MAGI_A2A` 아래에 있고, 꺼져 있으면 `/a2a` 경로도 중계도 없다. `internal/adapter/a2a`(1단계)는 고치지 않고 그대로 썼다.
`hand`·`hand-state`·`watch`, `/fleet`, `--fleet-door`, 클라이언트 코드, `wire_invariant_test.go` 목록은 건드리지 않았다.

| 제안 이름 | 구현 | 그대로인가, 바꾼 이유 |
|---|---|---|
| `/a2a/<컴패니언>` | 경로 접두 `/a2a/`. `<컴패니언>`은 소켓 파일 이름에서 `.sock`을 뺀 것(`daemon-<작업공간 키>`). 표시 이름도 받되 그 이름의 컴패니언이 하나일 때만 | 경로는 그대로. 식별자를 표시 이름이 아니라 소켓 이름으로 한 것은 두 작업공간이 같은 표시 이름을 발행할 수 있기 때문 — 먼저 찾은 쪽으로 가는 URL은 다른 작업공간에 일이 떨어지는 URL이다. 소켓은 작업공간마다 하나(`daemon.SocketPath`) |
| `a2a-relay` | `daemon.RelayMethod`, 선택 인터페이스 `daemon.Relayer` | 이름은 그대로. 다만 메서드 표(`answers`·`streams`·`acts`)에 **넣지 않았다**: 표의 이름은 `acceptedMethods`가 모든 "unknown method" 거절 문장에 싣기 때문에, 표에 넣으면 플래그가 꺼져 있어도 와이어 문장이 바뀐다. 플래그를 켠 데몬만 기동 때 `daemon.OpenRelay(true)`로 연다. 닫힌 데몬에게 `a2a-relay`는 예전과 같은 모르는 메서드이고, 문은 그 답(JSON-RPC가 아닌 첫 줄)을 D4의 `MAGI_RESTART_REQUIRED`로 바꾼다 |
| `MAGI_A2A` | 환경 변수. `1`·`true`·`on`·`yes`면 켜짐, 그 밖(비어 있음 포함)은 꺼짐 | 그대로 |
| `fleet-listen.addr` | 설정 디렉터리의 파일, 내용은 `127.0.0.1:<port>` 한 줄. 원자적 교체(임시 파일 + rename) | 그대로. 옆에 락 파일 `fleet-listen.lock`(새 이름)을 둔다 — 락 파일은 지우지 않는다(`internal/filelock`의 이유: 잡힌 채 지우면 같은 경로에 두 inode가 생긴다) |
| `daemon.Info.a2a` | `Info.A2A`(JSON `a2a`, `omitempty`), 값은 이 컴패니언의 엔드포인트 URL 전체 `https://127.0.0.1:<port>/a2a/<컴패니언>`. `daemon.NoteA2A`가 바뀔 때만 다시 쓴다 | 이름 그대로. 값을 주소가 아니라 URL로 한 것은 Agent Card `url`(§3.5)과 같은 것을 레코드에서 바로 읽게 하려는 것. 추가 필드라 계약 안(§4.5) |
| `Taker.Withdraw` | `handover.Withdraw`(`cmd/magi/a2arelay.go`) + 큐의 `waiting.withdraw` | 이름은 그대로, 자리는 `daemon.Taker` 인터페이스가 아니라 구현체. 부르는 곳이 중계 하나뿐이고, 인터페이스를 넓히면 트리의 모든 엔진·가짜가 아무도 부르지 않는 메서드를 늘려야 한다. 빼낸 일은 큐의 `giveUp`에도 문장으로 남겨, 구 `hand-state`로 물어도 "영원히 진행 중"이 아니라 끝났다고 답한다 |
| `Queued`, `Canceled` | 중계가 큐(`waiting.where`)와 태스크 장부에서 채운다 | 1단계 메모대로 |

이번 단계에서 정한 것:

- **D1 "항상 켠다"의 보장 방식: 데몬 안 + flock 인계**(CASE-86 사용자 결정). 계정의 모든 데몬이 `a2aLoopback`을 돌린다. 락을 쥔
  하나가 `127.0.0.1:0`에서 문을 열고 `fleet-listen.addr`를 쓰며, 나머지는 1초마다 락을 시도하면서 그 주소를 제 레코드에 옮겨 적는다.
  락은 커널 것이라 쥔 프로세스가 죽으면 마지막 파일 디스크립터와 함께 풀린다 — 낡은 락을 가려내는 휴리스틱이 필요 없다.
  **제안서의 미검증 항목(여러 데몬 동시 기동 경합)은 확인했다**: 실제 프로세스 넷을 동시에 띄우면 문은 하나만 열리고, 그
  프로세스를 SIGKILL하면(정리 코드가 돌지 않음) 다른 하나가 새 포트로 인계하고 `fleet-listen.addr`가 따라간다
  (`TestOnlyOneDaemonHoldsTheLoopbackDoorAndAnotherTakesOver`). 인계까지 걸리는 시간은 락 시도 주기(1초) 이내다.
- **루프백 문은 `/a2a`만** 연다(`/fleet`·`/fleet/join` 없음). 받는 키는 이 머신 자신의 키(D2 제안)와 승인 목록의 키이고, 핸드셰이크에서
  검사한다. 원격 문(`--fleet-listen`)은 현행 `VerifyAdmittedOrInviting` 그대로이고, 초대 창으로 들어온 미승인 키가 `/a2a`에 닿으면
  HTTP 403 + -32600으로 거절한다.
- **`contextId`는 태스크 id 자체.** 요청자의 곁가지 세션 id는 이 컴패니언 내부의 이름이고, 그것을 알려 주면 한 요청자의 문맥을 다른
  요청자가 짐작할 수 있다. 문맥으로 이어 보내기는 어차피 거절한다(1단계 `ReadSendMessage`).
- **looking 확장 검사는 문에서, 컴패니언이 답하는 여섯 메서드 전부에** 건다(SendMessage만이 아니라). 클라이언트가 첫 일이 아니라 첫
  호출에서 알게 하려는 것. `SendMessage`의 1단계 검사(`ReadSendMessage`)는 그대로 남아 이중으로 막는다.
- **ListTasks** 정렬은 명세의 상태 시각이 아니라 **넘겨받은 시각** 내림차순이다 — 태스크별 상태 시각을 두지 않으므로, 두 페이지
  사이에 순서가 바뀌지 않는 유일한 순서다. `pageToken`은 그 순서의 오프셋, `pageSize`는 기본 50·1–100 밖은 -32602,
  `includeArtifacts`가 거짓이면 `artifacts`를 빼고, 목록이 비어도 `tasks: []`와 `nextPageToken: ""`를 싣는다(명세 3.1.4).
  `historyLength`·`statusTimestampAfter`는 받되 쓰지 않는다(이력을 두지 않음).
- **큐 → 진행 전이**는 수신 측 로그에 이벤트가 없으므로(`worthLooking`에 해당 없음) 스트림은 이벤트에 더해 1초 시계로도 다시 본다
  (`a2aLookEvery`). 취소는 시계를 기다리지 않고 바로 `TASK_STATE_CANCELED`로 스트림을 닫는다.
- 남은 것: D7 `magi/capabilityCall`과 Agent Card 제공은 2단계 작업 목록에 없어 하지 않았다. 스트림을 연 **뒤**의 실패는 SSE로 오류를
  싣지 않고 연결을 닫는다(1단계 메모의 "명세가 따로 적지 않는다"와 같은 자리). 구 바이너리 상대의 묘비 칸은 4단계다.

시험(`cmd/magi/a2adoor_test.go`, 클라이언트는 Go): 원격 mTLS 문과 루프백 문 각각에서 §3.1 여섯 연산(즉시·차단 SendMessage,
SendStreamingMessage, GetTask, ListTasks, SubscribeToTask, 큐 대기분 CancelTask), 음성 칸(미승인 키는 핸드셰이크에서 끝남, 다른
지문의 GetTask·CancelTask·SubscribeToTask는 -32001이고 ListTasks는 빈 목록, `A2A-Version` 없음·0.3은 -32009, 확장 미선언 -32008, 진행
중 취소 -32002, 구 메서드 `hand` -32601 `MAGI_UPGRADE_REQUIRED`, 꽉 찬 큐 -32004 `MAGI_COMPANION_REFUSED`, 중계를 모르는 데몬
-32603 `MAGI_RESTART_REQUIRED`), 플래그 꺼짐에서 소켓의 `a2a-relay`가 예전 그대로의 모르는 메서드이고 `/a2a`가 404임, 레코드의 `a2a`
광고, 동시 기동 경합.

#### 3단계 구현 메모 (CASE-89)

세 클라이언트(Go `hand_off`, VS Code, JetBrains)를 `MAGI_A2A` 아래에서 A2A 클라이언트로 바꿨다. 2단계의 문(`/a2a/`)과 중계는 고치지
않고 그대로 썼다. 플래그가 꺼져 있거나 상대의 문이 보이지 않으면 예전 `hand`/`hand-state`/`watch` 경로를 그대로 탄다 — **한 건은 한
와이어만 탄다**(둘을 함께 쓰지 않는다). 데몬·문의 `hand`·`hand-state`·`watch`, `/fleet`, `--fleet-door`, `daemon.Client` 메서드,
`wire_invariant_test.go` 목록, Office 애드인, 웹 콘솔, D7(`capabilityCall`·Agent Card)은 건드리지 않았다. `HandServer`(JetBrains)도 그대로다.

| 제안 이름 | 구현 | 그대로인가, 바꾼 이유 |
|---|---|---|
| `a2a.Client` | `internal/adapter/a2a/client.go`의 `a2a.Client`(`NewClient`, `Send`, `Subscribe`, `Get`, `Stream`) | 그대로 |
| `looking` 확장 URI | 세 클라이언트 모두 `A2A-Extensions` 헤더(모든 호출)와 메시지의 `extensions`·`metadata`에 싣는다 | 그대로(2단계 문이 여섯 메서드 전부에서 검사하므로 헤더는 호출마다) |
| `MAGI_COMPANION_REFUSED`, `MAGI_UPGRADE_REQUIRED`, `MAGI_RESTART_REQUIRED` | 세 클라이언트가 `reason`으로 가른다(코드만 보지 않는다: -32004는 `UNSUPPORTED_OPERATION`과 같은 코드) | 그대로 |
| `MAGI_A2A`, `fleet-listen.addr`, `daemon.Info.a2a` | 클라이언트는 레코드의 `a2a`를 먼저, 없으면 `fleet-listen.addr` + `/a2a/` + 소켓 이름(`.sock` 뺀 것)을 쓴다 | 그대로 |

새로 붙인 이름(제안서에 없던 것): Go `companion.ReachA2A`(엔드포인트 탐색, `(nil, nil)`은 「문 없음 → 옛 길」), `companion.Hand.A2A` 칸,
`Hand.Across`(문 통합 시험이 `fleet.Reader` 명단 없이 부르려고 내보냄), `cmd/magi`의 `reachA2A`·`a2aEndpoint`, `a2a.Seen`(스트림을
`daemon.Handover`로 접는다), `a2a.Explain`, `a2a.ErrOldDoor`. VS Code `src/core/a2a.ts`(`A2AClient`, `Seen`, `follow`, `explain`),
JetBrains `transport/A2AClient.kt`(`A2AClient`, `Seen`, `A2AFollowed`), 두 편집기의 시험 탐침 `a2a_probe.ts`·`A2AProbe.kt`.

이번 단계에서 정한 것:

- **`Seen`이 스트림을 `Handover`로 접는다.** `COMPLETED`→`Done`+답(`answer` 아티팩트), `FAILED`·`REJECTED`→`Over`+상태 메시지,
  `CANCELED`→`Over`(기본 문장), 그 밖은 진행 중. 그래서 대기(`port.Elsewhere`)·패널·도구 창의 분기는 와이어와 무관하게 하나다.
- **재구독**: 끊기면 첫 재시도는 바로(`a2aResubscribe = 0`), 그다음부터 5초 → 2배씩 → 2분 상한. 재구독의 첫 이벤트가 스냅숏이라 놓친
  것이 없다. 구독이 `-32004 UNSUPPORTED_OPERATION`(끝난 태스크)이면 `GetTask`로 읽고 끝낸다. `-32001 TASK_NOT_FOUND`는 「상대가
  재시작해 잊었다」로 대기를 끝낸다.
- **재시도하지 않는 오류**: HTTP 404(`/a2a` 없음), `MAGI_UPGRADE_REQUIRED`, `MAGI_RESTART_REQUIRED`는 「상대 magi를 올려라/다시 띄워라 —
  다시 시도하지 않았다」 문장이 된다. **404 문장에는 「MAGI_A2A 없이 띄웠을 수도」를 덧붙였다**: 컷오버 전에는 같은 버전이라도 플래그가
  꺼진 문이 404를 낸다(2단계 메모). 거절(`MAGI_COMPANION_REFUSED`)은 상대의 문장을 그대로 싣는다.
- **편집기는 로컬 상대만** 보므로(플릿 판·컴패니언 목록이 이 머신의 것) 루프백 문만 쓴다. 신원은 설정 디렉터리의 `fleet-key.pem`
  (Ed25519, PKCS#8)·`fleet-cert.pem`이고, 루프백 문이 이 머신의 키를 내미므로 **고정 지문은 자기 키의 지문**(D2). Go는 원격 상대면
  승인 목록의 `Addr`·`Fingerprint`로 원격 문에 간다.
- **VS Code**: `https.request`에 `sigalgs: 'ed25519:ecdsa_secp256r1_sha256:rsa_pss_rsae_sha256'`(Electron의 BoringSSL은 기본 목록에
  ed25519가 없다, §5.3). 자가 서명 인증서에는 Node가 `checkServerIdentity`를 부르지 않으므로, `agent: false`로 연결을 혼자 쓰고
  `secureConnect`에서 지문을 확인한 **뒤에** 본문을 보낸다.
- **JetBrains**: `KeyFactory.getInstance("Ed25519")`로 키를 읽어 메모리 PKCS12 키스토어에 싣고, `java.net.http.HttpClient`(HTTP/1.1,
  TLSv1.3)에 지문만 보는 `X509ExtendedTrustManager`를 준다. 도구 창(`PlanToolWindow`)의 A2A 건은 `hand-state` 폴이 건너뛰고, 거절은 D5
  JSON-RPC 오류에서 문장을 꺼낸다. 창이 닫히면 따르던 스레드는 다시 붙지 않는다. 데몬 레코드의 `a2a` 칸은 선언 모델을 거치지 않고
  읽으므로 `WireConformanceTest`의 skipped에 사유와 함께 적었다.
- **git 커밋은 NERV에 맡겼다**: 이 작업 환경은 워크트리의 `index.lock`을 만들 수 없어 `git add`도 안 된다. 그래서 JetBrains
  `ArchitectureTest`의 「소스가 전부 git에 실려 있다」가 이 환경에서만 새 파일 셋(`A2AClient.kt`, `A2AProbe.kt`, `A2AClientTest.kt`)을
  댄다 — 커밋 뒤에는 풀린다.

시험: Go `cmd/magi/a2ahand_test.go`가 **실제 문**(원격 mTLS·루프백 각각)에 대해 접수→스트림→답, 끊긴 스트림의 재구독, 링크가 끊긴 사이
끝난 일의 `GetTask`, 거절 문장 원문, 재시작 안 한 상대의 안내, 404 문의 업그레이드 안내(재시도 없음), 플래그 꺼짐·광고 없음에서 엔드포인트
없음(옛 길)을 잰다. 시험의 옛 와이어(`Reach`)는 불리면 실패한다. `cmd/magi/a2aeditor_test.go`는 두 편집기의 **자기 클라이언트**를 탐침으로
띄워 루프백 문에 붙인다: 이 머신의 키는 일을 건네고 답을 듣고, 승인되지 않은 키는 거절된다 — VS Code는 Node(OpenSSL)와 **Electron
(BoringSSL)** 둘 다, JetBrains는 JVM(`MAGI_TEST_JETBRAINS_CP`가 없으면 건너뜀). 편집기 단위 시험은 VS Code `src/test/a2a.test.ts`,
JetBrains `A2AClientTest`(「건넨 일의 지금도 넷이 갈라져 온다」를 A2A로 옮긴 것 포함). Electron에서 sigalgs를 빼면 실패한다는 음성
대조는 다시 재지 않았다(0단계 §5.3의 측정에 기댄다).

#### 4단계 구현 메모 (CASE-96)

컷오버 릴리스다. `MAGI_A2A`를 없애 A2A 경로를 항상 켜고, 예전 위임 세 메서드(`hand`·`hand-state`·`watch`)를 거절 전용 묘비로 바꿨다.
데몬의 `answerHand`·`streamWatch` 본체, `fleetWatchRelay`, `daemon.Client`의 `Hand`·`Handed`·`Watch`는 표·호출에서 빠졌지만 삭제는
5단계로 남겼다.

**D7 결정: (2) 위임 세 메서드만 묘비, 발행 연산은 예전 문에 남긴다.** 작업 전에 `ask_user`로 물었고 3분 안에 답이 없어 권고안 (2)로
진행했으며, 뒤에 사용자가 (2)를 확정했다. 그래서 `--fleet-door`와 `/fleet`는 `about`·`capabilities`·`capability`·`capability-call`을
그대로 전달하고, 위임 세 메서드에만 묘비로 답한다. Agent Card `skills`와 `magi/capabilityCall`은 별도 케이스다. 이에 맞춰 §7 개정안의
「magi 확장 둘」은 「magi 확장 하나(`looking`)」로 적고, 발행 연산은 예전 문으로 닿는다고 덧붙였다(`docs/ARCHITECTURE.ko.md`·`.md`).

| 제안 이름·항목 | 구현 | 그대로인가, 바꾼 이유 |
|---|---|---|
| `MAGI_A2A` | 없앴다. 데몬은 기동 때 항상 중계를 열고(`daemon.OpenRelay(true)`) 루프백 문을 다툰다. 모든 `--fleet-listen` 문에 `/a2a/`가 걸린다 | `OpenRelay`는 남겼다 — 시험이 「신 문 + 구 데몬」을 흉내 내려고 끈다 |
| 묘비 문장 | `daemon.Retired`(제안 이름 아님, 새 이름) 한 문장. 소켓 `hand`·`hand-state`는 `answerRetired`, 소켓 `watch`는 `streamRetired`(한 프레임 뒤 끝), `--fleet-door`·`/fleet`는 `doorRetired`가 데몬에 넘기기 **전에** 답한다 | 문에서 답하는 이유: 업그레이드 뒤 재시작하지 않은 구 데몬이 문 뒤에 있으면 일을 받아 버린다. `--fleet-door`는 묘비 한 줄 뒤 연결을 끝낸다 |
| `ProtoVersion` | 2(`protocol.go`). VS Code `PROTO_VERSION`도 2(`clients/vscode/src/core/protocol.ts`, `wire.test.ts`가 둘을 맞춘다) | 그대로 |
| caps의 위임 이름 | `capsOf`(`doors.go`)를 대조했다: `hand`·`hand-state`·`watch`에는 처음부터 cap 이름이 없었다(`noCap`의 `onPress`). 뺄 이름이 없었고, `noCap`에서 두 줄을 지웠다. `companion-operations`는 D7 (2)로 남는다 | §4.4 D3의 미검증 항목 해소 |
| `retiredFields` | `wire_invariant_test.go`. 추가 전용 목록에서 `looking`·`handover`를 지우고, 예약 목록은 **이름·구조체·타입**을 함께 묶는다(`TestRetiredWireNamesAreNotReused`) | 「되살아나면 실패」를 「다른 구조체에 나타나거나 다른 타입이면 실패」로 구체화했다 — 두 필드가 5단계까지 원래 자리에 남기 때문. 변이(타입·구조체 바꾸기) 둘 다 실패함을 확인 |
| 클라이언트 폴백 | Go `hand_off`: `Hand.Reach` 칸을 없애고 `A2A`만 탄다. 엔드포인트가 없으면 로컬은 「업그레이드하고 재시작」, 원격은 「`--fleet-listen`을 열고 주소와 함께 승인」을 말하고 보내지 않는다(`across.go` `noDoor`). VS Code `handoff.ts`·JetBrains `PlanToolWindow`도 같은 뜻의 문장으로 끝내고 `hand-state` 폴을 없앴다(JetBrains 번들 키 `plan.ask.nodoor`·`plan.ask.noidentity`) | `companion.Reach` 타입은 `companion_call`(D7 (2))이 쓰므로 남겼다 |
| 404 문장 | 「MAGI_A2A 없이 띄웠을 수도」를 세 클라이언트에서 지웠다 | 플래그가 없어졌으므로 |
| 커밋 | 이 작업 환경은 git 신원이 없어 NERV가 케이스를 커밋 하나로 통합한다. 그 커밋이 §4.5가 말하는 「컷오버 커밋 하나」다 | — |

시험 이식: `internal/adapter/tool/companion`의 위임 시험은 소켓 대신 **시험용 가짜 A2A 문**(`a2afake_test.go`: `a2a` 패키지의
`ReadSendMessage`·`NewFollow`·`TaskOf`·`CanSubscribe`·`Refused`·`NeedsRestart` 변환기 앞에 시험의 가짜 엔진을 둔 TLS 서버)으로 옮겼다.
옛 와이어 전용이던 두 시험은 A2A 뜻으로 바꿨다: 「응답은 하는데 컴패니언이 없는 문은 대기를 끝낸다」(`MAGI_RESTART_REQUIRED`),
「끊긴 스트림은 끝난 스트림이 아니다」(재구독으로 답이 온다). `cmd/magi/hand_test.go`의 수신 쪽 시험은 소켓 대신 엔진의 `Taker`를
직접 부른다(중계 `a2arelay.go`가 부르는 길). 문 시험의 watch 스트리밍 두 건은 지우고 `TestTheOldDelegationMethodsAnswerOnlyTheUpgradeSentence`가
소켓·`--fleet-door`·`/fleet` 세 길의 묘비를 잰다.

검증(2026-12-10, macOS, 작업 샌드박스가 `/tmp` 루트 쓰기를 막아 소켓 시험의 짧은 경로를 `/tmp/b/s`로 바꾼 **시험 사본**에서 기준과 똑같이 잼 —
저장소에는 넣지 않았다):

- `go test ./...`(최종 트리, `-v`): 실패 시험 목록이 기준 `de9723b8c`와 **같다**(19줄 대 19줄, 다른 것은 패키지 줄의 소요 시간뿐). 기준
  실패는 sandbox-exec 거부, sigterm 실측, TLS 키 불일치 등 환경 원인이다. 중간 실행에서 보인 `TestExpSyncRefusesAnUnknownTeam`은
  기준 사본 단독 실행에서도 3/3 실패하는 간헐 실패이고 최종 실행에서는 나오지 않았다.
- `internal/arch`, `internal/adapter/a2a` 골든, `wire_invariant_test.go`(새 목록·`retiredFields`, 변이 둘 다 검출) 통과.
- VS Code `npm test`: 711건 중 704 통과, 실패 0, 건너뜀 7.
- JetBrains `:core:test` 487건 실패 0(건너뜀 6), `ArchitectureTest` 8/8 — CASE-89의 미추적 실패는 해소됐다. `:intellij:compileKotlin` 성공.
- §5.2 행렬: 신→구 문 404(`TestHandOffToADoorWithoutA2ASaysUpgradeAndDoesNotRetry`, 라우트 없는 mTLS 서버), 신→ssh 전용 상대
  (`TestWithNoAdvertisedDoorHandOffSaysWhatIsMissingAndSendsNothing`), 구→신 `/fleet`·`--fleet-door`·소켓
  (`TestTheOldDelegationMethodsAnswerOnlyTheUpgradeSentence`), 신 문+구 데몬·`A2A-Version` 없음·`looking` 미선언(2·3단계의 기존 시험,
  그대로 통과). **실제 구 바이너리 확인**: `99d5346cd` 소스로 빌드한 구 `daemon.Client`가 실제 신 `magi --daemon`에 `hand`·`hand-state`·`watch`를
  보내 세 번 모두 묘비 문장을 오류로 받았고, 신 `magi --fleet-door`는 `hand` 한 줄에 묘비 한 줄을 쓰고 끝났다(뒤의 `about`은 읽지 않음).
  같은 데몬 로그에 플래그 없이 「A2A loopback door on 127.0.0.1:…」가 찍혔다.
- 신-신 원격 mTLS·루프백: `TestA2AOperationsOverBothDoors`(§3.1 연산), `TestA2ARefusesWhatItShould`(버전·`looking`·재시작·지문 범위),
  `TestHandOffOverA2A` 모두 두 경로에서 통과. 편집기 탐침 `TestEditorClientsOverTheLoopbackDoor`는 탐침을 빌드해 붙여 실제로 돌렸다:
  VS Code Node(OpenSSL 3.6.5)·VS Code 내장 Electron 43.8.3(BoringSSL)·JetBrains JVM(GraalVM 25) 셋 다 이 머신의 키로 건네고 답을 들었고,
  승인되지 않은 키는 거절됐다.
- 확인하지 못한 것: 실제 구 **편집기**(VS Code·JetBrains 구판)가 묘비 문장을 화면에 어떻게 그리는지는 화면으로 보지 않았다(구 Go 클라이언트로만 잼).


#### D7 구현 메모 (CASE-97)

발행 연산(`capabilities`·`capability`·`capability-call`)을 A2A로 옮겼다. 케이스 설명은 「`MAGI_A2A` 아래, 컷오버 전」을 전제로 했지만
착수 시점의 main(`72b985f72`)에는 CASE-96 컷오버가 이미 들어가 플래그가 없었다. 그래서 사용자에게 물어 **플래그 없이 항상 켜고,
상대 문이 없거나 404면 예전 문(`--fleet-door`·`/fleet`·소켓)으로 넘어가는** 쪽으로 정했다(검증 기준 커밋도 `72b985f72`). 예전 문의
발행 연산 세 메서드는 그대로 둔다 — 묘비화는 컷오버 후속이 아니라 5단계 정리와 함께 정한다.

**카드 방식.** 공개 well-known 카드는 두지 않는다(D1). 카드는 `GetExtendedAgentCard`의 답이다: 명세 §13.3이 이 연산은 인증을 반드시
요구하고(MUST) 호출자에 따라 내용이 달라도 된다(MAY)고 적으며, 문은 이미 승인 지문으로 호출자를 고정한다(D2). 명세와 다른 점 하나:
§13.3·§3.1.11은 지원 여부를 **공개 카드**의 `capabilities.extendedAgentCard`로 알리게 하는데, 공개 카드가 없으므로 그 값은 확장 카드
자신에만 실린다. magi 클라이언트는 바인딩을 알고 있어 이 연산을 바로 부른다. 외부 A2A 클라이언트가 공개 카드로 시작하는 발견 흐름은
지원하지 않는다 — D1의 범위 그대로다.

| 항목 | 구현 | 그대로인가, 바꾼 이유 |
|---|---|---|
| `capabilities`·`capability` → 카드 `skills` | 연산마다 스킬 하나(`id`·`name`=연산 ID, `description`, `tags`=`companion-operation`·종류·`read-only`/`writes`). 입력·출력 스키마는 스킬에 칸이 없으므로(§4.4.5), 선언 원문 전체를 capability 확장 선언의 `params.contract`에 싣는다(`a2a.CardOf`, `a2a.ContractOf`) | 요청 측이 카드에서 예전 `list`(`companionpolicy.Summaries`)·`describe`(`Find`) 출력을 그대로 다시 만든다 — 모델이 읽는 내용이 와이어와 무관하게 같다 |
| 확장 URI `https://github.com/sayaya1090/magi/a2a/ext/capability/v1`, 메서드 `magi/capabilityCall` | 1단계에서 정한 상수(`a2a.CapabilityExtension`, `a2a.MethodCapabilityCall`) 그대로. 문(`a2adoor.go`)의 `a2aRelayed`에 `GetExtendedAgentCard`와 함께 넣고, 중계 `a2a-relay`로 컴패니언에 넘긴다(`a2arelay.go` → `a2acapability.go`) | 그대로 |
| 확장 요구(D6과 같은 방식) | 메서드별로 나눴다(`a2aNeeds`): 태스크 메서드는 `looking`, `magi/capabilityCall`은 capability 확장, 카드는 없음(어느 확장이 있는지 알려 주는 것이 카드이므로). 미선언은 -32008 `EXTENSION_SUPPORT_REQUIRED` | 2단계에서 「모든 중계 메서드에 `looking`」이던 규칙을 메서드별로 좁혔다. 태스크 메서드의 문장·동작은 그대로 |
| 인증·인가(§5.3 (b)) | 핵심 메서드와 같은 문을 지난다: mTLS 지문 고정, 미승인 키는 핸드셰이크에서 끝남. 발행 연산에는 호출자가 소유하는 상태가 없으므로 지문별 범위는 「승인되었는가」 하나다 — 승인된 다른 키도 같은 카드를 받는다 | 태스크의 지문 결속(D2)은 그대로 |
| 오류 | 정책을 읽을 수 없음 → -32007 `EXTENDED_AGENT_CARD_NOT_CONFIGURED`(§13.3). 정책이 없거나 연산이 0개 → 스킬 0개 카드(예전 `list`가 빈 목록으로 답하던 것과 같음). 공개되지 않은 연산·철회된 연산 → D5의 -32004 `MAGI_COMPANION_REFUSED`(문장은 정책의 것 그대로). 인자 오류 → -32602 | — |
| 카드의 필수 칸 | `name`=문 경로의 컴패니언 이름, `description`=정책의 `purpose`, `version`=바이너리 판, `supportedInterfaces`=호출이 들어온 문 URL 하나(JSON-RPC 1.0), `defaultInput/OutputModes`=`text/plain` | 중계 호출에 `companion`·`url` 칸을 더해 문이 아는 값을 넘긴다 |

**요청 측 사용처(코드 대조).** `git grep`으로 `capabilities`·`capability`·`capability-call`을 대조했다. 이 세 메서드를 **보내는** 곳은
`daemon.Client.CompanionOperation`(`internal/adapter/daemon/client.go`) 하나이고, 그것을 부르는 곳은 `companion_call` 툴
(`internal/adapter/tool/companion/call.go`) 하나다. 받는 쪽은 소켓 `answerCapability`(`doors.go`)와 문 허용목록(`door.go` `doorAllows`)이다.
VS Code·JetBrains·웹 콘솔은 이 메서드를 쓰지 않는다(웹 `gate.go`의 `capabilities`는 콘솔 권한 이름이라 무관, `mcp`·`appbridge`·`lsppool`의
`capabilities`는 MCP·LSP 초기화 칸). 그래서 편집기 코드는 고치지 않았다. `companion_call`은 `hand_off`와 같은 `reachA2A`로 엔드포인트를 찾아
A2A를 먼저 쓰고, 엔드포인트가 없거나 첫 요청이 404(`a2a.ErrOldDoor`)면 예전 `Reach`로 간다 — 404는 아무것도 실행되기 전이므로 한 건이
두 와이어에서 실행되지 않는다(`companion.callA2A`). 시험에서 명단 없이 부르려고 `Call.Across`를 내보냈다(`Hand.Across`와 같은 이유).

새로 붙인 이름: `a2a.AgentCard`·`AgentInterface`·`AgentCapabilities`·`AgentExtension`·`AgentSkill`(명세 이름 그대로), `a2a.CardOf`·`ContractOf`·
`CapabilityParams`·`CapabilityCallRequest`·`CapabilityCallResult`·`ReadCapabilityCall`, `a2a.Client.Card`·`CapabilityCall`·`postWith`,
`cmd/magi`의 `a2aNeeds`·`a2aCard`·`a2aCapabilityCall`, `companion.Call.A2A`·`Across`. 골든: `get_extended_agent_card`, `capability_call`,
`capability_call_errors`(기존 골든은 바뀌지 않음).

검증(2026-12-10, macOS; 작업 샌드박스가 `/tmp` 루트 쓰기를 막아 소켓 시험의 짧은 경로를 `/tmp/b/s`로 바꾼 시험 사본에서 기준과 똑같이 잼,
그 패치는 저장소에 넣지 않았다):

- `TestPublishedOperationsOverBothDoors`(원격 mTLS·루프백): 소유자와 승인된 다른 키 모두 같은 카드(스킬·계약·URL), `magi/capabilityCall` 성공과
  범위 밖 경로의 `isError`, 확장 미선언 -32008, 공개되지 않은 연산 -32004 `MAGI_COMPANION_REFUSED`, id 없음 -32602, 미승인 키는 두 메서드 모두
  핸드셰이크에서 끝남, 정책 철회 뒤 스킬 0개·호출 거절, 읽을 수 없는 정책 -32007.
- `TestCompanionCallOverA2A`(두 경로): `list`·`describe`·`call`이 예전 출력과 같은 모양, 예전 문은 건드리지 않음.
  `TestCompanionCallFallsBackOnlyWhenThereIsNoDoor`: 404 문과 엔드포인트 없음에서만 예전 문으로 한 번 간다.
- 기존 시험: `TestA2ARefusesWhatItShould`(카드 단언을 스킬 0개 카드로 바꿈), `TestA2AOperationsOverBothDoors`,
  `TestCompanionOperationsUsePolicyThroughRealDaemonSocket`, `companion` 패키지의 `TestCompanionCall*` 통과.
- `internal/adapter/a2a`(새 골든 셋 포함, 기존 골든 무변경), `internal/arch`, `TestWireStructsAreAdditiveOnly`(목록 무변경) 통과.
- `go test ./...` 실패 시험 목록이 기준 `72b985f72`와 같다(15건 대 15건, 패키지 줄은 소요 시간만 다름; sandbox-exec 거부·sigterm 실측 등 환경 원인).
- 편집기 코드는 바꾸지 않아 VS Code·JetBrains 시험은 돌리지 않았다.

---

## 6. 범위 밖

- Push notification(웹훅). 상대에게 역방향 HTTP 연결을 요구한다.
- 진행 중 턴의 원격 취소(D8).
- 콘솔(`clients/web`)·편집기의 유닉스 소켓 UI 프로토콜 자체. 위임 메서드가 빠지는 것 외에는 그대로다.
- 승인 목록·초대(`/fleet/join`) 흐름의 변경. 로컬 자기 지문 승인(D2)만 예외.
- 묘비의 제거 시점.

---

## 7. `docs/ARCHITECTURE.ko.md` 개정안

컷오버 릴리스(§5 4단계)와 같은 커밋에서 바꾼다. 이 문서 변경에서는 아직 바꾸지 않는다.

### 7.1 `:49`

현행:

> 둘째, **임의의 네트워크 포트를 열지 않습니다** — UI는 로컬 유닉스 도메인 소켓으로 통신하고, 머신 간 통신은
> ssh를 경유하므로 magi는 별도의 인증 자격증명을 직접 보관하거나 외부 포트를 노출하지 않습니다.

개정안:

> 둘째, **포트는 하나, 문은 하나입니다** — UI는 로컬 유닉스 도메인 소켓으로 통신하고, 컴패니언 사이의 위임은
> 로컬이든 머신 간이든 A2A(JSON-RPC 2.0) 하나로, `--fleet-listen` 문의 HTTPS를 지납니다. 기본값으로 열리는 것은
> 루프백(127.0.0.1) 하나뿐이며, 외부 주소는 사람이 `--fleet-listen`으로 열 때만 열립니다. 어느 쪽이든 상대는
> 사람이 손으로 승인한 지문을 가진 머신뿐이고, 승인되지 않은 상대는 TLS 핸드셰이크에서 끝나 아무것도 알지
> 못합니다. magi가 갖는 자격증명은 머신 신원 키 하나입니다.

### 7.2 `:1030-1036`

현행:

> - **머신을 건너는 문은 하나이고 그것은 ssh다**(`--fleet-door`; `--relay`는 자기 머신용 넓은 파이프). 원격
>   컴패니언은 `magi --fleet-door`로 들어가는 ssh 파이프로 닿고, 그 문은 데몬 프로토콜의 일곱 메서드 `about`,
>   `hand`, `hand-state`, `watch`, `capabilities`, `capability`, `capability-call`을 전달합니다. `watch`가
>   스트리밍하는 하나입니다: … magi는 머신 간에 자기 포트를 열지 않고 자기 자격증명을 갖지 않습니다 — 보안
>   경계는 ssh(또는 같은 일곱 메서드를 전달하는 지문 고정 TLS 문)다.

개정안:

> - **위임의 문은 하나이고 그것은 지문 고정 TLS 위의 A2A다**(`--fleet-listen`; `--relay`는 자기 머신용 넓은
>   파이프로 그대로). 컴패니언은 로컬이든 원격이든 `https://<주소>/a2a/<컴패니언>`의 JSON-RPC 2.0으로 닿고,
>   그 문은 A2A v1.0의 태스크 연산(`SendMessage`, `SendStreamingMessage`, `GetTask`, `SubscribeToTask`,
>   `CancelTask`, `ListTasks`)과 magi 확장 둘(`looking`, 발행 연산)만 받습니다. `SubscribeToTask`가 스트리밍하는
>   하나입니다: 먼 데몬이 변화를 요청자가 연 연결로 SSE로 밀어 내려보내므로, 핸드오프의 답은 폴링 시계가 아니라
>   일어난 순간에 도착합니다. 루프백 리스너는 항상 열리고 외부 주소는 옵트인입니다. 보안 경계는 승인 목록의
>   지문이고, 태스크는 그것을 맡긴 지문에게만 보입니다. 구버전 magi의 `hand`·`hand-state`·`watch`와 ssh 문은
>   업그레이드를 안내하는 거절로만 답합니다.

(위 개정안의 경로 `/a2a`와 "magi 확장 둘"은 이 문서의 **(제안 이름)** 을 따른다. 구현에서 이름이 바뀌면 함께 바꾼다.)
