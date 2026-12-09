package dev.sayaya.magi.ide.ui

import dev.sayaya.magi.ide.usecase.RowText
import com.intellij.openapi.project.Project
import com.intellij.openapi.util.Disposer
import com.intellij.openapi.wm.ToolWindow
import com.intellij.openapi.wm.ToolWindowFactory
import com.intellij.openapi.wm.ex.ToolWindowManagerListener
import com.intellij.ui.components.JBLabel
import com.intellij.ui.components.JBPanel
import com.intellij.ui.components.JBScrollPane
import com.intellij.ui.content.ContentFactory
import com.intellij.util.ui.JBUI
import com.intellij.openapi.application.ApplicationManager
import dev.sayaya.magi.ide.model.Request
import dev.sayaya.magi.ide.model.CronRow
import dev.sayaya.magi.ide.model.RosterRow
import dev.sayaya.magi.ide.transport.DaemonClient
import dev.sayaya.magi.ide.transport.A2AClient
import dev.sayaya.magi.ide.transport.Seen
import dev.sayaya.magi.ide.model.SessionRow
import java.awt.BorderLayout
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import com.intellij.openapi.application.EDT
import kotlinx.coroutines.flow.flatMapLatest
import kotlinx.coroutines.withContext
import javax.swing.BoxLayout
import javax.swing.JButton
import javax.swing.JComboBox
import javax.swing.JComponent
import javax.swing.SwingUtilities
import javax.swing.Timer

/**
 * 우측 도구 창 — 작업 계획 및 상태 모니터링 패널입니다.
 * UI 배치 기준(2026-08-29 결정): 설정 창보다는 자주 접근하지만 메인 대화 창보다는 빈도가 낮은 보조 제어 컴포넌트들을 배치합니다.
 * 상단부터 순서대로 작업 계획(Plan), 활성 작업(Tasks), 변경된 파일(Changes), 플릿(Fleet), 타 컴패니언 요청(Requests),
 * 예약 실행(Schedule), 컨텍스트 사용량(Usage), 세션/모델 제어(Controls)를 표시합니다.
 *
 * 데이터 소스는 이원화되어 있습니다:
 * - 트랜스크립트 스트림([Rows]): 계획, 모델, 컨텍스트 사용량 정보(과도기 전이 이벤트는 재연결 시 0%로 추정하지 않고 대기 상태로 유지).
 * - 데몬 HTTP 엔드포인트(`jobs`, `roster`, `sessions`, `session-new`, `set-model`, `compact`): 외부 작업 및 세션 제어.
 * - 폴링 정책: 도구 창 가시화 중 3초 간격 주기적 폴링 + 패널 확장 시 즉시 갱신을 수행합니다.
 */
class PlanToolWindow {
    /**
     * 프로젝트별 도구 창 유효성을 검사합니다(UI Guidelines · Tool window:
     * "don't display the button when the window doesn't apply to the project setup").
     *
     * 가벼운 검사만 수행합니다:
     * 데몬 실행 여부를 기준으로 삼으면 IDE 기동 후 데몬을 실행하는 일반적인 흐름에서 도구 창 버튼이 노출되지 않는 문제가 발생합니다.
     * 유효한 워크스페이스 디렉터리 경로가 존재하는지만 확인합니다.
     */
    /**
     * 판을 조립해 돌려준다 — 이제 따로 창을 갖지 않고 채팅 창의 우측 한 자리를 나눠 쓴다
     * ([ChatBoardSwap]). [toolWindow] 는 그 채팅 창이다: 보일 때만 폴링하고, 닫힐 때 함께 정리한다.
     */
    fun build(project: Project, toolWindow: ToolWindow): javax.swing.JComponent {
        val st = state(project)
        val workspace = Workspace(project)
        // 수직 박스 레이아웃 패널 — 자식 컴포넌트의 좌측 정렬(alignmentX = 0f)을 강제합니다.
        // BoxLayout(Y_AXIS)의 기본 alignmentX가 0.5(중앙 정렬)여서 폭이 고정된 컴포넌트(JBLabel 등)가 중앙으로 밀려
        // 좌측에 불필요한 공백 마진이 발생하던 문제를 방지하기 위해 `addImpl`에서 좌측 정렬을 일괄 강제합니다(사용자 실측 피드백 및 리뷰 반영).
        fun stack(top: Int, side: Int): JBPanel<JBPanel<*>> = object : JBPanel<JBPanel<*>>() {
            init {
                layout = BoxLayout(this, BoxLayout.Y_AXIS)
                if (side > 0 || top > 0) border = JBUI.Borders.empty(top, side)
            }
            override fun addImpl(comp: java.awt.Component, constraints: Any?, index: Int) {
                (comp as? javax.swing.JComponent)?.alignmentX = 0f
                super.addImpl(comp, constraints, index)
            }
        }
        fun section(title: String): JComponent = Look.sectionHeading(title).apply {
            border = JBUI.Borders.emptyTop(10)
        }
        val plan = stack(8, 12)
        val work = stack(0, 12)
        val changes = stack(0, 12)
        val fleet = stack(0, 12)
        val cronPane = JBPanel<JBPanel<*>>(BorderLayout()).apply {
            isOpaque = false
            border = JBUI.Borders.empty(8, 12, 12, 12)
            preferredSize = JBUI.size(280, 220)
            minimumSize = java.awt.Dimension(0, JBUI.scale(160))
            maximumSize = java.awt.Dimension(Int.MAX_VALUE, JBUI.scale(260))
        }
        val cronList = stack(0, 0)
        val cronScroll = JBScrollPane(cronList).apply {
            horizontalScrollBarPolicy = javax.swing.ScrollPaneConstants.HORIZONTAL_SCROLLBAR_NEVER
        }
        val pendingAsked = stack(8, 12)
        var pendingAskedCount = 0
        val askedPane = stack(0, 12)
        val ctx = JBLabel(" ").apply { foreground = Look.faint; border = JBUI.Borders.empty(2, 12) }
        /**
         * 컨텍스트 토큰 구성 요소 렌더링.
         * JBLabel은 줄바꿈 문자(\n)를 처리하지 않으므로, 다중 행 텍스트 유실을 방지하기 위해 [Look.flow] 패널로 감싸 개별 라벨로 표시합니다.
         */
        val ctxParts = Look.flow().apply { border = JBUI.Borders.empty(0, 12, 2, 12) }
        // 컨텍스트 띠(Office 작업창과 같은 모양): 창 전체가 눈금인 가는 띠 + 오른쪽 총량, 아래 색 점 범례.
        // 글자 한 줄(「구성비(추정치): 도구 70% …」)이던 것을 바꿨다 — 무엇이 창을 채우는지가 한눈에 보이게.
        val ctxBar = Look.GaugeBar()
        val ctxText = JBLabel(" ").apply { foreground = Look.faint; font = com.intellij.util.ui.JBFont.small() }
        val ctxRow = JBPanel<JBPanel<*>>(BorderLayout(JBUI.scale(8), 0)).apply {
            isOpaque = false
            border = JBUI.Borders.empty(4, 12, 2, 12)
            add(ctxBar, BorderLayout.CENTER)
            add(ctxText, BorderLayout.EAST)
            isVisible = false
        }
        val ctxKeys = JBPanel<JBPanel<*>>(java.awt.FlowLayout(java.awt.FlowLayout.LEFT, JBUI.scale(12), JBUI.scale(2))).apply {
            isOpaque = false
            border = JBUI.Borders.empty(0, 8, 2, 12)
            isVisible = false
        }
        // 긴 세션 제목으로 인해 도구 창 가로 폭이 비정상적으로 확장되지 않도록 제한된 너비 콤보박스를 사용합니다.
        var talkIds: Map<String, String> = emptyMap()
        /** 대화 id → 제목 전문. 콤보 항목의 툴팁이 읽는다. */
        var talkTitles: Map<String, String> = emptyMap()
        val talk = Look.narrowCombo<String>().apply {
            // 지금 대화가 목록에 없으면(첫 말 전의 대화는 저장소에 없다) 아무것도 안 골라진 칸이
            // 빈 흰 상자로 섰다 — 무엇을 고르는 칸인지도, 왜 비었는지도 말하지 않는 칸이었다.
            val base = renderer
            renderer = javax.swing.ListCellRenderer<String?> { list, value, index, sel, focus ->
                base.getListCellRendererComponent(list, value ?: MagiBundle.msg("plan.talk.current"), index, sel, focus).also { c ->
                    (c as? javax.swing.JComponent)?.toolTipText =
                        value?.let { talkIds[it] }?.let { talkTitles[it] }?.takeIf { it.isNotBlank() }
                }
            }
        }
        val model = Look.narrowCombo<String>(16).apply {
            // 첫 말 전의 대화에는 데몬도 모델을 모른다(`ModelOf` 가 빈 값) — 지어내지 않고 기본이라고 말한다.
            val base = renderer
            renderer = javax.swing.ListCellRenderer<String?> { list, value, index, sel, focus ->
                base.getListCellRendererComponent(list, value ?: MagiBundle.msg("plan.model.default"), index, sel, focus)
            }
        }
        // 비동기 작업 알림 라벨.
        val said = JBLabel(" ").apply { foreground = Look.faint; border = JBUI.Borders.empty(2, 12) }
        // 만료된 데이터 경고 라벨: 폴링 실패 시 기존 캐시된 데이터를 완전히 지우지 않고 유지하되, 데이터가 최신이 아님을 사용자에게 명시합니다.
        val stale = JBLabel(MagiBundle.msg("plan.stale")).apply {
            foreground = Look.warn
            border = JBUI.Borders.empty(2, 12)
            isVisible = false
        }
        fun tell(t: String) = SwingUtilities.invokeLater { said.text = t }

        // UI 렌더링 중 발생하는 콤보박스 선택 변경 이벤트가 백엔드 API를 재호출하지 않도록 차단하는 가드 플래그입니다.
        var painting = false
        // 폴링 응답 정합성 시퀀스 번호: 네트워크 지연으로 인해 지연 수신된 이전 폴링 응답이 최신 폴링 결과를 덮어쓰지 않도록 검증합니다(리뷰 반영).
        val pollSeq = java.util.concurrent.atomic.AtomicLong()
        val polls = kotlinx.coroutines.flow.MutableSharedFlow<Unit>(
            replay = 1, onBufferOverflow = kotlinx.coroutines.channels.BufferOverflow.DROP_OLDEST)

        /**
         * 외부 컴패니언에 위임한 요청 및 접수증 관리 모델.
         * 제어 요청은 대상 컴패니언의 유닉스 도메인 소켓으로 직접 전달됩니다(`docs/CLIENTS.ko.md` §2).
         */
        class Asked(val socket: String, val who: String, val receipt: String, val ask: String) {
            /** 마지막으로 수신된 상태 메시지 (종료 후에도 캐시된 값 표시). */
            @Volatile var line: String? = null
            /** 추가 상태 질의 중단 플래그 (작업 완료 또는 접수증 만료 시 true). */
            @Volatile var over = false
            /** 응답 수신 완료 여부 플래그 (텍스트 파싱 대신 명시적 불리언 필드로 상태를 추적하여 다국어 변경 시 오작동 방지). */
            @Volatile var answered = false
            /** A2A 로 건넨 건 — 답은 스트림이 싣는다. hand-state 폴은 이 건을 건너뛴다(한 건은 한 와이어). */
            @Volatile var streamed = false
            /** 창이 닫혔다 — 스트림을 따르는 스레드가 다시 붙지 않는다. */
            @Volatile var stop = false
            /** 열려 있는 첫 스트림 — 창이 닫힐 때 끊어 읽는 스레드를 풀어 준다. */
            @Volatile var hangUp: AutoCloseable? = null
        }
        val asked = java.util.Collections.synchronizedList(mutableListOf<Asked>())
        // 내부 함수 순환 참조 연결 핸들러.
        var refreshTalks: () -> Unit = {}
        // 대화가 바뀌면 모델도 바뀐다 — 모델은 대화마다 따로다. 대화를 바꾸는 동사 뒤에 모델 콤보도
        // 다시 읽는다(아래 models 의 collect 가 데몬이 말한 지금 모델을 앞세운다).
        var refreshModels: () -> Unit = {}
        // 인텔리제이 플랫폼의 `ToolWindowFactory`는 애플리케이션 싱글톤이므로,
        // 상태 변수를 클래스 필드로 선언하면 멀티 프로젝트 환경에서 데이터 간섭 및 Project 리소스 누수가 발생합니다(리뷰 F2). 따라서 로컬 변수로 스코프를 제한합니다.
        var askOf: (RosterRow) -> Unit = {}
        var paintAsked: (Long) -> Unit = {}
        /** 세션 표시 문자열("제목 (s_…id6)")에서 실제 세션 ID를 매핑하는 역조회 테이블. */

        val council = CouncilControl(confirm = { enabled ->
            com.intellij.openapi.ui.Messages.showYesNoDialog(project,
                MagiBundle.msg(if (enabled) "plan.council.enable" else "plan.council.disable"),
                MagiBundle.msg("plan.council"), com.intellij.openapi.ui.Messages.getWarningIcon()
            ) == com.intellij.openapi.ui.Messages.YES
        }, change = { session, enabled, done ->
            workspace.onDaemon(session, { why ->
                tell(MagiBundle.msg("common.failed", why))
                SwingUtilities.invokeLater { done() }
            }) { comp ->
                val result = comp.setCouncil(enabled)
                if (!result.ok) tell(MagiBundle.msg("common.notsent", result.error ?: MagiBundle.msg("common.noreason")))
                SwingUtilities.invokeLater { done(); polls.tryEmit(Unit) }
            }
        })
        val modelRevision = java.util.concurrent.atomic.AtomicLong()
        val modelChanging = java.util.concurrent.atomic.AtomicBoolean()
        model.addActionListener {
            if (painting) return@addActionListener
            val pick = model.selectedItem as? String ?: return@addActionListener
            modelChanging.set(true)
            modelRevision.incrementAndGet()
            workspace.onDaemon({
                modelChanging.set(false)
                modelRevision.incrementAndGet()
                refreshModels()
                tell(MagiBundle.msg("common.failed", it))
            }) { comp ->
                val r = comp.setModel(pick)
                modelChanging.set(false)
                modelRevision.incrementAndGet()
                refreshModels()
                tell(if (r.ok) MagiBundle.msg("plan.model.changed", pick) else MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
            }
        }
        talk.addActionListener {
            if (painting) return@addActionListener
            val label = talk.selectedItem as? String ?: return@addActionListener
            val id = talkIds[label] ?: return@addActionListener
            workspace.onDaemonWithoutChat({ tell(MagiBundle.msg("common.failed", it)) }) { comp ->
                // 「이미 그 대화다」는 지금 대화를 알 때만 답이 있다. 모르면 그냥 갈아탄다 —
                // 모르는 것을 아는 척하지 않는다(대화가 없으면 「이미」도 없다).
                if (comp.facts().session == id) {
                    // The selected tab can be pinned to another chat even when the daemon
                    // already uses this one. Always make an explicit selection visible.
                    SwingUtilities.invokeLater { MagiTabs.open(project, id, "·" + id.takeLast(6)) }
                    return@onDaemonWithoutChat
                }
                val r = comp.resume(id)
                // 갈아타기의 나머지 절반은 대화 창이 한다 — session.moved 를 보고 새 대화에 붙는다.
                if (r.ok) {
                    tell(MagiBundle.msg("plan.session.moved", id.takeLast(6)))
                    refreshModels()
                } else {
                    // Viewing history must remain available while a delegated turn waits.
                    SwingUtilities.invokeLater { MagiTabs.open(project, id, "·" + id.takeLast(6)) }
                    tell(MagiBundle.msg("plan.session.viewOnly", r.error ?: MagiBundle.msg("common.noreason")))
                }
            }
        }
        val fresh = JButton(MagiBundle.msg("plan.new")).apply {
            addActionListener {
                workspace.onDaemonWithoutChat({ tell(MagiBundle.msg("common.failed", it)) }) { comp ->
                    val r = comp.newSession()
                    // 턴이 도는 중이면 데몬이 거부한다 — 인터럽트 먼저라는 계약을 그대로 보인다.
                    tell(if (r.ok) MagiBundle.msg("plan.session.new", r.session?.takeLast(6) ?: "") else MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
                    if (r.ok) { refreshTalks(); refreshModels() } // 동사 뒤엔 목록이 낡았다 — 새 대화가 콤보에 서야 한다
                }
            }
        }
        val compact = JButton(MagiBundle.msg("plan.compact")).apply {
            addActionListener {
                isEnabled = false
                workspace.onDaemon({
                    tell(MagiBundle.msg("common.failed", it))
                    SwingUtilities.invokeLater { isEnabled = true }
                }) { comp ->
                    try {
                        val r = comp.compact()
                        tell(if (r.ok) MagiBundle.msg("plan.compact.sent") else MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
                    } finally { SwingUtilities.invokeLater { isEnabled = true } }
                }
            }
        }

        val knowledge = JButton(MagiBundle.msg("knowledge.title")).apply {
            addActionListener {
                KnowledgeDialog(project, workspace).show()
            }
        }
        val maintenance = ProfileMaintenancePanel(workspace)
        Disposer.register(project, maintenance)
        val controls = stack(0, 0).apply {
            add(stale)
            add(section(MagiBundle.msg("plan.tasks")))
            add(work)
            add(section(MagiBundle.msg("plan.changes")))
            add(changes)
            add(section(MagiBundle.msg("plan.requests")))
            add(pendingAsked)
            add(askedPane)
            add(Look.sectionHeading(MagiBundle.msg("plan.usage"), compact).apply {
                border = JBUI.Borders.emptyTop(10)
            })
            add(ctx)
            add(ctxRow)
            add(ctxKeys)
            add(ctxParts)
            add(section(MagiBundle.msg("plan.controls")))
            // 두 콤보는 「무엇을 고르는 칸인가」를 왼쪽에 적고(라벨 폭을 맞춰 칸의 시작이 한 줄에 선다),
            // 새 대화는 콤보 아래에, 컨텍스트 압축은 위의 사용량 그래프 제목 옆에 둡니다.
            val talkLabel = JBLabel(MagiBundle.msg("plan.control.talk")).apply { foreground = Look.faint }
            val modelLabel = JBLabel(MagiBundle.msg("plan.control.model")).apply { foreground = Look.faint }
            val labelWidth = maxOf(talkLabel.preferredSize.width, modelLabel.preferredSize.width) + JBUI.scale(8)
            fun labelled(label: JBLabel, field: JComponent) = JBPanel<JBPanel<*>>(java.awt.GridBagLayout()).apply {
                border = JBUI.Borders.empty(2, 12)
                label.preferredSize = java.awt.Dimension(labelWidth, label.preferredSize.height)
                val c = java.awt.GridBagConstraints().apply { anchor = java.awt.GridBagConstraints.CENTER }
                add(label, c)
                add(field, java.awt.GridBagConstraints().apply {
                    gridx = 1; weightx = 1.0; fill = java.awt.GridBagConstraints.HORIZONTAL
                    anchor = java.awt.GridBagConstraints.CENTER
                })
            }
            add(labelled(talkLabel, talk))
            add(labelled(modelLabel, model))
            add(JBPanel<JBPanel<*>>(java.awt.FlowLayout(java.awt.FlowLayout.LEFT, JBUI.scale(8), 0)).apply {
                border = JBUI.Borders.empty(6, 12 - 8 + labelWidth, 2, 12)
                add(fresh)
                add(council)
            })
            add(said)
            add(section(MagiBundle.msg("plan.companions")))
            add(fleet)
            add(section(MagiBundle.msg("plan.schedule")))
            add(cronPane)
            add(section(MagiBundle.msg("plan.management")))
            add(JBPanel<JBPanel<*>>(java.awt.GridBagLayout()).apply {
                isOpaque = false
                border = JBUI.Borders.empty(8, 12, 8, 12)
                knowledge.toolTipText = knowledge.text
                knowledge.minimumSize = java.awt.Dimension(0, knowledge.preferredSize.height)
                add(knowledge, java.awt.GridBagConstraints().apply {
                    weightx = 1.0; fill = java.awt.GridBagConstraints.HORIZONTAL
                })
            })
            add(maintenance)
        }
        // 폭은 창을 따르고 높이만 스크롤된다(`Look.column` — 전사 창과 같은 판). 그냥 쌓은 판을
        // 스크롤 판에 넣으면 가장 긴 한 줄(다른 컴패니언 줄)의 폭으로 판이 넓어져 가로 스크롤바가
        // 서고, 「새 대화」 단추가 창 밖으로 밀려 안 보였다 — 실물 화면(2026-09-26)에서 그랬다.
        val root = Look.column().apply {
            add(plan)
            add(controls)
        }
        val board = JBScrollPane(root)

        // 스트림이 준 것(계획·컨텍스트·모델)을 그린다 — 데몬 왕복 없음.
        fun refresh() = SwingUtilities.invokeLater {
            // 「변경」 — 이 대화에서 컴패니언이 만진 파일들(사용자 요구: 파일별 diff 리뷰).
            // 목록은 셰이퍼의 변경 대장, diff 는 IDE 의 VCS 가 그린다 — 클릭이 문이다.
            changes.removeAll()
            val touched = MagiWindows.of(project)?.touchedFiles()
            if (touched == null) {
                // 모름과 없음을 가른다 — 옆의 「계획」이 같은 자리에서 그렇게 한다.
                changes.add(Look.aside(MagiBundle.msg("plan.changes.wait")))
            } else if (touched.isEmpty()) {
                changes.add(none(MagiBundle.msg("plan.changes.none")))
            } else touched.forEach { rel ->
                changes.add(JBLabel(rel).apply {
                    border = JBUI.Borders.empty(1, 2)
                    cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                    toolTipText = MagiBundle.msg("plan.changes.tip")
                    addMouseListener(object : java.awt.event.MouseAdapter() {
                        override fun mouseClicked(e: java.awt.event.MouseEvent) {
                            // diff 는 우리가 안 그린다: 파일을 열고 IDE 라인 트래커를 세우면
                            // 거터 막대와 인라인 diff 팝업(되돌리기 포함)이 IDE 것으로 선다
                            // (사용자 교정: 「편집 인터페이스에 바로 그릴 수 있잖아」).
                            // 실패는 show() 안에서 말한다 — 여기 폴백은 풀드 스레드
                            // 안의 예외를 못 봐 죽은 코드였다(리뷰 F11).
                            EditMarkers.show(project, rel)
                        }
                    })
                })
            }
            changes.revalidate(); changes.repaint()

            plan.removeAll()
            val v = MagiWindows.of(project)
            val steps = v?.plan()
            when {
                steps == null -> plan.add(JBLabel(MagiBundle.msg("plan.plan.wait")).apply {
                    foreground = Look.faint
                })
                steps.isEmpty() -> plan.add(JBLabel(MagiBundle.msg("plan.plan.none")).apply {
                    foreground = Look.faint
                })
                else -> {
                    val done = steps.count { it.status == "completed" }
                    plan.add(Look.gutter(MagiBundle.msg("plan.plan.count", done, steps.size)))
                    steps.forEach { t ->
                        val glyph = when (t.status) {
                            "completed" -> "✓"
                            "in_progress" -> "◐"
                            else -> "○"
                        }
                        plan.add(JBLabel("$glyph  ${t.content}").apply {
                            foreground = if (t.status == "completed") Look.faint else Look.body
                            border = JBUI.Borders.empty(2, 0)
                        })
                    }
                }
            }
            // **문을 먼저 묻는다.** 같은 사실이 스트림의 `context.usage` 로도 오지만 그것은
            // transient 라 재생이 없다 — 도는 대화에 붙은 창은 턴이 한 번 돌기 전까지 아무것도
            // 못 봤다. 문은 지금 답한다. 스트림은 낙하이고, 문 없는 데몬에서는 그것이 유일한
            // 원천이다. (모름을 0% 로 그리지 않는다는 규칙은 그대로다 — 둘 다 없으면 안 적는다.)
            val seen = st.ctxFromDoor ?: v?.contextNow()
            val gauge = dev.sayaya.magi.ide.usecase.ContextGauge.of(seen)
            // 모르면 띠를 안 세운다 — 모름을 0% 로 그리지 않는다.
            ctx.isVisible = gauge == null
            ctx.text = MagiBundle.msg("plan.usage.none")
            ctxRow.isVisible = gauge != null
            ctxKeys.isVisible = gauge?.segments?.isNotEmpty() == true
            ctxKeys.removeAll()
            if (gauge != null) {
                ctxBar.segments = gauge.segments.map { Look.partColor(it.part) to it.fraction }
                val kilo = dev.sayaya.magi.ide.usecase.ContextGauge::kilo
                ctxText.text = kilo(gauge.used) + (if (gauge.window > 0) " / " + kilo(gauge.window) else "") +
                    " " + MagiBundle.msg("plan.usage.tokens") + (gauge.percent?.let { " · $it%" } ?: "")
                // 조각은 chars/4 어림이라 측정된 총량과 안 더해진다 — 코어의 규칙대로 제 합에 대한 몫(%)으로만
                // 말하고, 어림이라고 밝힌다(`ContextGauge`).
                gauge.segments.forEach { seg ->
                    ctxKeys.add(JBLabel(partName(seg.part) + " " + seg.share + "%", Look.dot(Look.partColor(seg.part)), javax.swing.SwingConstants.LEFT).apply {
                        foreground = Look.faint
                        font = com.intellij.util.ui.JBFont.small()
                        iconTextGap = JBUI.scale(4)
                    })
                }
                if (gauge.segments.isNotEmpty()) ctxKeys.add(JBLabel(MagiBundle.msg("plan.usage.estimated")).apply {
                    foreground = Look.faint
                    font = com.intellij.util.ui.JBFont.small()
                })
                ctxBar.toolTipText = (listOf(ctxText.text) + gauge.segments.map { partName(it.part) + " " + it.share + "%" })
                    .joinToString(" · ") + " (" + MagiBundle.msg("plan.usage.estimated") + ")"
            }
            ctxKeys.revalidate(); ctxKeys.repaint()
            // 접기 이력: 몇 번 접혔나와, 접은 뒤 남은 주제.
            // 다회 압축된 세션의 경우 초기 판단 컨텍스트가 생략되었을 수 있으므로 압축 사실을 먼저 명시합니다.
            ctxParts.text = listOf(
                seen?.compactions?.takeIf { it > 0 }
                    ?.let { MagiBundle.msg("plan.usage.folded", it) }.orEmpty(),
                seen?.topics?.takeIf { it.isNotEmpty() }
                    ?.let { MagiBundle.msg("plan.usage.kept", it.joinToString(", ")) }.orEmpty(),
            ).filter { it.isNotBlank() }.joinToString("\n")
            ctxParts.isVisible = ctxParts.text.isNotBlank()
            // 모델 선택은 status 응답으로만 갱신한다. 전사에 남은 이전 모델을
            // 주기적으로 다시 칠하면 인증 실패 뒤 변경한 선택까지 되돌아간다.
            plan.revalidate(); plan.repaint()
        }

        // 데몬 HTTP 폴링 루틴 — 스레드 풀에서 비동기 조회하고 EDT에서 렌더링합니다.
        // 연결 장애 시 반복적인 팝업 알림으로 인한 방해를 방지하기 위해 폴링 실패는 상시 상태 표시줄에 위임하고 도구 창에는 경고 라벨만 노출합니다.
        // 폴링은 흐름이다: poll() 은 요청만 보내고, 최신 요청의 읽기만 그린다(flatMapLatest) — 늦게 온
        // 옛 응답을 손으로 버리던 순번 비교가 필요 없다. 읽기가 실패하면 「오래됨」을 세운다.
        fun poll() {
            polls.tryEmit(Unit)
        }
        /** 한 번의 폴링이 데몬에게서 읽은 것. 읽기(풀 스레드)와 그리기(EDT)를 가르는 값이다. */
        class PollRead(
            val jr: dev.sayaya.magi.ide.model.Response,
            val r: dev.sayaya.magi.ide.model.Response,
            val cr: dev.sayaya.magi.ide.model.Response,
            val past: List<dev.sayaya.magi.ide.model.SessionRow>,
            val currentModel: String?,
            val session: String,
            val council: Boolean?,
            val revision: Long,
        )
        fun readPoll(comp: dev.sayaya.magi.ide.usecase.Companion): PollRead {
            val revision = modelRevision.get()
            val facts = comp.facts()
            val currentModel = facts.model
            val jr = comp.jobs()
            val r = comp.roster()
            val cr = comp.cron()
            // 기능 지원 여부(Capability)가 확인된 경우에만 해당 엔드포인트를 호출합니다.
            if (st.canAskContext) {
                val asked = runCatching { comp.context() }.getOrNull()?.takeIf { it.ok }?.context
                // 윈도우 크기가 0인 경우는 미측정 상태이므로 0%로 추정 렌더링하지 않습니다.
                st.ctxFromDoor = asked?.takeIf { it.window > 0 }
                    ?.let {
                        dev.sayaya.magi.ide.usecase.Rows.Ctx(
                            it.used, it.window, it.used * 100.0 / it.window, it.parts, it.topics,
                            it.compactions,
                        )
                    }
            }
            // 데몬 런타임 기능(Capabilities)은 1회만 조회하여 캐시합니다.
            if (!st.capsRead) {
                val caps = comp.about().caps.orEmpty()
                st.capsRead = true
                st.canEditCron = caps.contains("cron-set")
                st.canRemoveCron = caps.contains("cron-remove")
                st.canAskContext = caps.contains("context")
            }
            // 완료된 서브에이전트 목록 조회 (하위 호환성: 해당 엔드포인트를 미지원하는 구버전 데몬에서는 실행 중인 작업만 표시).
            val past = comp.children().children.orEmpty()
            return PollRead(jr, r, cr, past, currentModel, comp.session, facts.council, revision)
        }
        fun paintPoll(p: PollRead) {
                council.update(p.session, p.council)
                if (!modelChanging.get() && p.revision == modelRevision.get()) {
                    p.currentModel?.let { now ->
                        painting = true
                        if ((0 until model.itemCount).none { model.getItemAt(it) == now }) model.addItem(now)
                        model.selectedItem = now
                        painting = false
                    }
                }
                val jr = p.jr; val j = jr.jobs; val r = p.r; val cr = p.cr; val past = p.past
                stale.isVisible = false
                work.removeAll()
                j?.approvals.orEmpty().forEach { pending ->
                    work.add(javax.swing.JButton(MagiBundle.msg("approval.pending", pending.requester, pending.prompt.what)).apply {
                        icon = com.intellij.ui.AnimatedIcon.Default.INSTANCE
                        addActionListener { project.getService(DelegatedApprovals::class.java).review(pending) }
                    })
                }
                val queued = j?.queued.orEmpty()
                val outgoing = j?.outgoing.orEmpty()
                val bgRunning = j?.background.orEmpty().filter { it.running }
                // 비정상 종료된 백그라운드 명령 필터링:
                // 성공한 명령은 공간 절약을 위해 생략하고, 강제 종료되었거나 0이 아닌 종료 코드로 끝난 실패 작업(`killed || exit != 0`)만 원인과 함께 표시합니다.
                val bgBad = j?.background.orEmpty()
                    .filter { !it.running && (it.killed || it.exit != 0) }.take(pastKids)
                val kids = j?.children.orEmpty().filter { it.running }
                // 구버전 데몬 버전 스큐(Version skew) 분기:
                // jobs 엔드포인트를 지원하지 않는 데몬(j == null)과 지원하나 실행 중인 작업이 없는 빈 상태를 구별하여 렌더링합니다.
                if (j == null) {
                    work.add(JBLabel(MagiBundle.msg("plan.tasks.nodoor") +
                        (jr.error?.let { " — " + it.lineSequence().first().take(80) } ?: "")).apply {
                        foreground = Look.faint
                    })
                } else if (queued.isEmpty() && bgRunning.isEmpty() && bgBad.isEmpty() &&
                    kids.isEmpty() && past.isEmpty() && j.approvals.isNullOrEmpty()) {
                    work.add(none(MagiBundle.msg("plan.tasks.none")))
                }
                pendingAsked.removeAll()
                pendingAskedCount = outgoing.size
                askedPane.isVisible = pendingAskedCount == 0 || synchronized(asked) { asked.isNotEmpty() }
                outgoing.forEach { h ->
                    pendingAsked.add(JBLabel(
                        "${h.to} · ${MagiBundle.msg("plan.handoff.waiting")} · ${h.request.lineSequence().firstOrNull().orEmpty().take(90)}",
                        com.intellij.ui.AnimatedIcon.Default.INSTANCE,
                        javax.swing.SwingConstants.LEADING
                    ).apply {
                        foreground = Look.accent
                        toolTipText = "${h.to} · ${h.receipt} — ${h.request}"
                        border = JBUI.Borders.empty(2, 0)
                    })
                }
                pendingAsked.revalidate(); pendingAsked.repaint()
                queued.forEach { q ->
                    // 사용자 요청 우선, 이후 위임된 작업(handover) 순으로 렌더링합니다.
                    val head = if (q.kind == "handover") "↤ ${q.from ?: MagiBundle.msg("plan.someone")}: " else "· "
                    work.add(JBLabel(head + (q.text?.lineSequence()?.firstOrNull() ?: "")).apply {
                        foreground = if (q.kind == "handover") Look.accent else Look.body
                    })
                }
                bgBad.forEach { b ->
                    val how = if (b.killed) MagiBundle.msg("plan.bg.killed")
                    else MagiBundle.msg("plan.bg.exit", b.exit)
                    work.add(JBLabel("⚙ ${b.command?.take(48) ?: b.id} — $how").apply {
                        foreground = Look.error
                        border = JBUI.Borders.empty(1, 0)
                    })
                }
                bgRunning.forEach { b ->
                    // 실행 중인 백그라운드 작업 중단 버튼 (job-kill 엔드포인트 연동).
                    work.add(JBPanel<JBPanel<*>>(BorderLayout(6, 0)).apply {
                        isOpaque = false
                        add(JBLabel("⚙ ${b.command?.take(56) ?: b.id}").apply { foreground = Look.faint },
                            BorderLayout.CENTER)
                        add(JButton("✕").apply {
                            margin = java.awt.Insets(0, 4, 0, 4)
                            toolTipText = MagiBundle.msg("plan.kill.tip")
                            addActionListener {
                                workspace.onDaemon({ tell(MagiBundle.msg("common.failed", it)) }) { c2 ->
                                    val kr = c2.killJob(b.id)
                                    // 중단 요청 결과 처리(`answerJobKill` 계약: 중복 클릭 시 에러가 아닌 "already gone"으로 응답):
                                    // 정상 종료 시 다음 폴링에서 항목이 제거되며, 이미 완료된 작업이었을 경우에만 안내 메시지를 표시합니다.
                                    when {
                                        !kr.ok -> tell(MagiBundle.msg("common.notsent", kr.error ?: MagiBundle.msg("common.noreason")))
                                        !kr.removed -> tell(MagiBundle.msg("plan.kill.gone", b.id))
                                    }
                                }
                            }
                        }, BorderLayout.EAST)
                    })
                }
                // 서브에이전트 목록 표시: 실행 중인 작업 우선, 이후 최근 종료된 작업 표시.
                // 실행 중인 세부 상태는 `jobs` 등록부를 참조하고, 종료된 작업의 제목과 메타데이터는 `children` 엔드포인트를 참조합니다.
                // 중복 항목은 실행 중인 상태를 우선하여 병합합니다.
                // 각 서브에이전트 행은 클릭 시 해당 서브에이전트의 전사 탭을 바로 열 수 있는 링크 컴포넌트로 구성됩니다.
                val running = kids.map { it.id }.toSet()
                kids.forEach { c ->
                    work.add(kidRow(project, "⛐ " + (c.task?.take(60) ?: c.id), c.id))
                }
                // 종료된 서브에이전트의 실패 사유 가시화:
                // `subagent_jobs.go`의 `finish()` 계약에 따라 실패 시 `Err` 필드가 기록되어 유지되므로,
                // 종료된 자식 작업 중 실패한 항목은 에러 메시지를 함께 렌더링합니다.
                val why = j?.children.orEmpty().filter { !it.running }.associate { it.id to it.err }
                past.filter { it.id !in running }.take(pastKids).forEach { c ->
                    val what = c.title?.take(52)?.ifBlank { null } ?: c.id.takeLast(6)
                    // 생성 출처(origin)를 사용자 친화적인 용어로 변환(회의/회의록 등 구분).
                    val who = c.origin?.ifBlank { null }?.let { Look.originWord(it) + " · " } ?: ""
                    val failed = why[c.id]?.takeIf { it.isNotBlank() }
                        ?.let { " — " + MagiBundle.msg("plan.kid.failed", it.lineSequence().first().take(60)) }
                        .orEmpty()
                    work.add(kidRow(project, "⛒ $who$what$failed", c.id))
                }
                fleet.removeAll()
                val rows = r.roster
                when {
                    rows == null -> fleet.add(JBLabel(MagiBundle.msg("plan.companions.nodoor") +
                        (r.error?.let { " — " + it.lineSequence().first().take(80) } ?: "")).apply {
                        foreground = Look.faint
                    })
                    rows.isEmpty() -> fleet.add(none(MagiBundle.msg("plan.companions.none")))
                    else -> {
                        // 동거 경고의 재료: 같은 workdir 에 둘 이상이 살면 그 사실이 행에 선다 —
                        // 동시 작업의 파일 충돌은 사용자가 이름 댄 고통이다.
                        // 「살면」의 셈: 산 로컬 행만, (host, workdir) 로 — 목격담의 같은 경로
                        // 문자열이나 시체가 동거로 서면 배지가 거짓말한다(리뷰 F5).
                        val here = workspace.socket()?.toString()
                        val crowd = rows.filter { it.live && !it.sighting && !it.workdir.isNullOrEmpty() }
                            .groupingBy { (it.host ?: "") to it.workdir!! }.eachCount()
                        rows.sortedBy { it.sighting }.forEach { row ->
                            val crowded = row.live && !row.sighting && !row.workdir.isNullOrEmpty() &&
                                (crowd[(row.host ?: "") to row.workdir!!] ?: 0) > 1
                            val label = fleetRow(row, crowded, self = row.socket == here)
                            if (row.live && !row.sighting) {
                                label.cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                                label.addMouseListener(object : java.awt.event.MouseAdapter() {
                                    // 자기 자신 행도 산다 — 자기에게 건네면 자기 큐 뒤에 선다(의도:
                                    // 막지 않는다, 지금 턴 뒤로 미루는 정당한 쓰임이 있다).
                                    override fun mouseClicked(e: java.awt.event.MouseEvent) {
                                        if (SwingUtilities.isLeftMouseButton(e)) askOf(row)
                                    }
                                })
                            }
                            fleet.add(label)
                        }
                    }
                }
                work.revalidate(); work.repaint(); fleet.revalidate(); fleet.repaint()
                cronPane.removeAll()
                cronList.removeAll()
                cronPane.add(cronScroll, BorderLayout.CENTER)
                // 모름≠없음의 갈림은 cron 필드가 아니라 ok 다(리뷰 실측): 빈 목록은 omitempty 로
                // 통째 생략돼 null 로 오므로, null 을 「문 없음」으로 읽으면 예약 없는 보통 데몬이
                // 영영 버전 스큐 문구를 뒤집어쓴다. 문이 없으면 ok=false + error 가 온다.
                val crons = if (cr.ok) cr.cron.orEmpty() else null
                when {
                    crons == null -> cronList.add(JBLabel(MagiBundle.msg("plan.schedule.nodoor") +
                        (cr.error?.let { " — " + it.lineSequence().first().take(80) } ?: "")).apply {
                        foreground = Look.faint
                    })
                    crons.isEmpty() -> cronList.add(none(MagiBundle.msg("plan.schedule.none")).apply {
                        border = JBUI.Borders.empty(8, 0)
                    })
                    else -> crons.forEach { j ->
                        // 고장 행이 이 판이 표시해야 하는 행이다 — 다른 어떤 화면도 다시 언급 안 한다.
                        val line = when {
                            !j.problem.isNullOrBlank() -> "✗ ${j.name} — ${j.problem}"
                            !j.enabled -> MagiBundle.msg("plan.schedule.off", j.name)
                            else -> "◷ ${j.name}  ${j.next?.replace("T", " ")?.take(16) ?: ""}"
                        }
                        cronList.add(JBLabel(line).apply {
                            foreground = if (!j.problem.isNullOrBlank()) Look.error else Look.faint
                            border = JBUI.Borders.empty(1, 0)
                            // 잡이 **무엇을 묻는지**는 툴팁에 — 한 줄에 다 적으면 이 좁은 판에서
                            // 다른 절을 밀어낸다. 고치는 화면은 누르면 열린다.
                            // 무엇을 하는 잡인지 — 도는 잡은 `$` 로 시작해 한눈에 갈린다.
                            (j.command?.takeIf { it.isNotBlank() }?.let { "$ $it" }
                                ?: j.prompt?.takeIf { it.isNotBlank() })
                                ?.let { toolTipText = it.take(300) }
                            if (st.canEditCron) {
                                cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                                addMouseListener(object : java.awt.event.MouseAdapter() {
                                    override fun mouseClicked(e: java.awt.event.MouseEvent) =
                                        editCron(project, j, workspace, { tell(it) }, { poll() })
                                })
                            }
                        })
                    }
                }
                if (st.canEditCron || crons != null) {
                    cronPane.add(ScheduleActions.row(st.canEditCron, crons != null,
                        add = { editCron(project, null, workspace, { tell(it) }, { poll() }) },
                        reload = { reloadCron(workspace, { tell(it) }, { poll() }) }
                    ), BorderLayout.SOUTH)
                }
                cronPane.revalidate(); cronPane.repaint()
        }

        // 대화 목록은 매 틱이 아니라 펴는 순간과 동사 뒤에만 — 스토어 훑기를 3초마다 시키지 않는다.
        // ── 대화·모델 목록: 흐름으로 든다([DaemonList]) ─────────────────────────────────────────────
        // 콜백 판은 창을 열 때 한 번 읽고 실패를 `{}` 로 버렸다. 데몬이 아직 뜨는 중이면 콤보는 켜진 채
        // 빈 채로 남고, 3초 틱의 재시도는 꺼진 콤보만 되살려 영영 비어 있었다(실물 화면, 2026-09-26).
        // 여기서는 실패한 읽기가 스스로 백오프로 다시 읽고, 창이 닫히면 범위째 멈춘다.
        val lists = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        Disposer.register(toolWindow.disposable) { lists.cancel() }
        @OptIn(kotlinx.coroutines.ExperimentalCoroutinesApi::class)
        lists.launch {
            polls.flatMapLatest {
                kotlinx.coroutines.flow.flow {
                    // 3초 주기라 짧은 시한으로 묻는다(비응답 데몬이 풀 스레드를 쌓지 않게).
                    emit(runCatching {
                        workspace.askPolling { c ->
                            readPoll(c).also {
                                // 보낸 요청의 상태는 풀 스레드에서 원격으로 묻는다(리뷰 F1) — 제 순번으로 늦은 그림을 막는다.
                                paintAsked(pollSeq.incrementAndGet())
                            }
                        }
                    })
                }
            }.collect { got ->
                withContext(Dispatchers.EDT) {
                    got.fold(onSuccess = { paintPoll(it) }, onFailure = { stale.isVisible = true })
                }
            }
        }

        /** 대화 목록 한 번의 답. [rows] 가 null 이면 이 데몬에 목록 문이 없다(재시도할 일이 아니다). */
        class TalkList(val rows: List<dev.sayaya.magi.ide.model.SessionRow>?, val why: String?, val now: String?)
        /** 모델 목록 한 번의 답. [names] 가 null 이면 문이 없거나 비었다 — [why] 가 그 사유다. */
        class ModelList(val names: List<String>?, val why: String?, val current: String?, val revision: Long)

        val talks = DaemonList(lists) {
            workspace.askWithoutChat { comp ->
                val sr = comp.sessions()
                // 모름≠없음의 갈림은 ok 다 — 빈 목록은 omitempty 로 통째 생략돼 null 로 온다
                // (cron 이 판 그 함정의 sessions 판). 문이 없을 때만 ok=false 다.
                if (!sr.ok) TalkList(null, sr.error, null)
                else TalkList(sr.sessions.orEmpty(), null, comp.facts().session)
            }
        }
        val models = DaemonList(lists) {
            // 모델 목록은 대화가 없어도 묻는다 — 대화를 요구하는 통로로 물었을 때는 첫 말 전의 새 대화에서
            // 「대화 없음」으로 실패해 모델 콤보가 빈 칸이었다.
            workspace.askWithoutChat { comp ->
                val revision = modelRevision.get()
                val mr = comp.models()
                // why 는 백엔드가 잠깐 죽었다는 말 — 그때의 목록은 못 믿으므로 던져서 다시 읽게 한다.
                mr.why?.let { throw IllegalStateException(MagiBundle.msg("plan.models.failed", it.lineSequence().first().take(80))) }
                when {
                    !mr.ok -> ModelList(null, MagiBundle.msg("plan.models.nodoor") +
                        (mr.error?.let { " — " + it.lineSequence().first().take(80) } ?: ""), null, revision)
                    mr.models.isNullOrEmpty() -> ModelList(null, MagiBundle.msg("plan.models.empty"), null, revision)
                    // 지금 모델은 턴이 돌 때 스트림으로만 들어왔다 — 막 연 창은 턴 전까지 빈 칸이었다. 한 번 묻는다.
                    else -> ModelList(mr.models, null, runCatching { comp.facts().model }.getOrNull()?.takeIf { it.isNotBlank() }, revision)
                }
            }
        }
        fun off(combo: JComboBox<*>, why: String) {
            combo.isEnabled = false
            combo.toolTipText = why
        }
        lists.launch(Dispatchers.EDT) {
            talks.state.collect { st ->
                when (st) {
                    DaemonList.State.Loading -> {}
                    is DaemonList.State.Failed -> off(talk, MagiBundle.msg("common.failed", st.why))
                    is DaemonList.State.Ready -> {
                        val got = st.value
                        // 눌리게 그려놓고 아무 일도 안 나는 콤보를 두지 않는다(M3: 불가능한 동작은 비활성).
                        if (got.rows == null) {
                            off(talk, MagiBundle.msg("plan.models.nodoor") +
                                (got.why?.let { " — " + it.lineSequence().first().take(80) } ?: ""))
                            return@collect
                        }
                        talk.isEnabled = true
                        talk.toolTipText = null
                        painting = true
                        talkIds = got.rows.associate { row ->
                            RowText.talkLabel(row, MagiBundle.msg("plan.untitled")) to row.id
                        }
                        // 펼친 목록은 콤보 폭으로 잘린다 — 제목 전문은 항목의 툴팁으로 읽는다.
                        talkTitles = got.rows.associate { it.id to (it.title ?: "") }
                        talk.removeAllItems()
                        talkIds.keys.forEach { talk.addItem(it) }
                        talkIds.entries.firstOrNull { it.value == got.now }?.let { talk.selectedItem = it.key }
                        painting = false
                    }
                }
            }
        }
        lists.launch(Dispatchers.EDT) {
            models.state.collect { st ->
                when (st) {
                    DaemonList.State.Loading -> {}
                    is DaemonList.State.Failed -> off(model, MagiBundle.msg("common.failed", st.why))
                    is DaemonList.State.Ready -> {
                        val got = st.value
                        if (modelChanging.get() || got.revision != modelRevision.get()) return@collect
                        val names = got.names ?: return@collect off(model, got.why.orEmpty())
                        model.isEnabled = true
                        model.toolTipText = null
                        painting = true
                        val keep = model.selectedItem
                        model.removeAllItems()
                        names.forEach { model.addItem(it) }
                        // 데몬이 말한 지금 모델이 먼저다. 화면에 남은 선택이 앞서면, 앞 대화에서 고른
                        // 모델이 새 대화에도 서 있다 — 실측(2026-09-27): 모델을 바꾸고 「새 채팅」을
                        // 누르니 콤보는 qwen3-coder-next, 새 대화는 기본 모델 qwen3-coder:30b 로 돌았다.
                        // 남은 선택은 데몬이 말하지 않았을 때만 쓴다.
                        (got.current ?: keep)?.let { pick ->
                            if ((0 until model.itemCount).none { model.getItemAt(it) == pick }) model.addItem(pick as String)
                            model.selectedItem = pick
                        }
                        painting = false
                    }
                }
            }
        }
        fun loadTalks() = talks.refresh()
        fun loadModels() = models.refresh()
        fun paintAskedNow() = SwingUtilities.invokeLater {
            askedPane.removeAll()
            val snap = synchronized(asked) { asked.toList() }
            askedPane.isVisible = pendingAskedCount == 0 || snap.isNotEmpty()
            // 빈 구역도 말을 한다 — 옆 구역들이 전부 그렇게 한다(빈 상태 규칙).
            if (snap.isEmpty()) askedPane.add(none(MagiBundle.msg("plan.requests.none")))
            snap.forEach { a ->
                askedPane.add(JBLabel("→ ${a.who}: ${a.ask.lineSequence().first().take(48)} — …").apply {
                    foreground = Look.faint
                    border = JBUI.Borders.empty(1, 0)
                })
            }
            askedPane.revalidate(); askedPane.repaint()
        }
        paintAsked = { my ->
            // **풀 스레드에서 돈다**(poll 의 pooled 구간이 부른다) — 접수증당 원격 연결 하나라
            // EDT 에 올리면 웨지된 상대가 IDE 를 세운다. 웨지는 DaemonClient 의 워치독이 시한에
            // 끊어 DaemonGone 으로 돌아온다 — 이 폴 스레드가 그 시한만큼 서는 것이 상한이다.
            val snap = synchronized(asked) { asked.toList() }
            snap.forEach { a ->
                if (a.over || a.streamed) return@forEach // 종결된 건은 더 안 묻는다 — 헛폴이 창 수명만큼 갔었다. A2A 건은 스트림이 답한다
                val r = runCatching {
                    DaemonClient.connect(java.nio.file.Paths.get(a.socket)).use {
                        it.exchange(Request(method = "hand-state", name = a.receipt))
                    }
                }.getOrNull()
                val h = r?.handover
                when {
                    r == null -> a.line = MagiBundle.msg("plan.empty.link")
                    !r.ok -> {
                        // 거절은 「대기를 끝내라」다(Taker.Handed 계약: 재시작·만료) — 연결
                        // 실패와 접으면 죽은 접수증을 영영 폴한다(리뷰 F4).
                        a.over = true; a.line = MagiBundle.msg("plan.done", r.error ?: MagiBundle.msg("plan.requests.norecord"))
                    }
                    h == null -> a.line = MagiBundle.msg("plan.empty.answer")
                    h.over -> { a.over = true; a.line = MagiBundle.msg("plan.done", h.news ?: MagiBundle.msg("common.noreason")) }
                    h.done -> { a.over = true; a.answered = true; a.line = MagiBundle.msg("plan.requests.answer", h.answer?.lineSequence()?.firstOrNull() ?: "") }
                    else -> a.line = MagiBundle.msg("plan.requests.working")
                }
            }
            SwingUtilities.invokeLater {
                if (my != pollSeq.get()) return@invokeLater // 늦은 완료가 새 그림을 덮지 않게(F6)
                askedPane.removeAll()
                askedPane.isVisible = pendingAskedCount == 0 || snap.isNotEmpty()
                if (snap.isEmpty()) askedPane.add(none(MagiBundle.msg("plan.requests.none")))
                snap.forEach { a ->
                    val t = "→ ${a.who}: ${a.ask.lineSequence().first().take(40)} — ${a.line ?: "…"}"
                    askedPane.add(JBLabel(t).apply {
                        foreground = if (a.over && !a.answered) Look.warn else Look.faint
                        border = JBUI.Borders.empty(1, 0)
                    })
                }
                askedPane.revalidate(); askedPane.repaint()
            }
        }
        askOf = { row ->
            val name = row.name?.takeIf { it.isNotBlank() } ?: row.socket.substringAfterLast('/')
            val q = com.intellij.openapi.ui.Messages.showInputDialog(
                project, MagiBundle.msg("plan.ask.body"),
                MagiBundle.msg("plan.ask.title", name), null,
            )
            if (!q.isNullOrBlank()) {
                val looking = com.intellij.openapi.ui.Messages.showYesNoDialog(
                    project, MagiBundle.msg("plan.ask.body"),
                    MagiBundle.msg("plan.ask.kind"), MagiBundle.msg("plan.ask.question"), MagiBundle.msg("plan.ask.request"), null,
                ) == com.intellij.openapi.ui.Messages.YES
                ApplicationManager.getApplication().executeOnPooledThread {
                    // MAGI_A2A 가 켜져 있고 그 컴패니언의 루프백 문이 보이면 A2A 로 건넨다(제안서 §5 3단계).
                    // 켜지지 않았거나 문이 안 보이면 아래 옛 `hand` 경로 — 한 건을 두 와이어에 싣지 않는다.
                    val a2a = runCatching {
                        A2AClient.reach(java.nio.file.Paths.get(row.socket), Shell.configDir()) { Shell.env()[it] }
                    }.getOrNull()
                    if (a2a != null) {
                        // D5: 거절·업그레이드·재시작은 JSON-RPC 오류로 온다 — 문장이 있으면 그것이 거절의 말이다.
                        fun turnedAway(e: Throwable) {
                            val why = A2AClient.explain(e, name)
                            tell(if (why != null) MagiBundle.msg("plan.ask.refused", why)
                                 else MagiBundle.msg("plan.ask.failed", e.message ?: MagiBundle.msg("common.noreason")))
                        }
                        val seen = Seen()
                        val opened = try {
                            // 라벨의 첫머리는 옛 경로와 같은 DispatchMark("— asked by ") — 수신 쪽 규약이 그대로 선다.
                            a2a.send(
                                text = q,
                                label = "— asked by ide:" + project.name +
                                    " (사람이 IDE 플릿 판에서 보냄; 답은 A2A 스트림으로 읽는다 — 회신 채널 없음)",
                                looking = looking,
                            )
                        } catch (e: Exception) { turnedAway(e); return@executeOnPooledThread }
                        try { opened.next()?.let { seen.event(it) } }
                        catch (e: Exception) { opened.close(); turnedAway(e); return@executeOnPooledThread }
                        if (seen.id.isEmpty()) {
                            opened.close()
                            tell(MagiBundle.msg("plan.ask.failed", MagiBundle.msg("common.noreason")))
                            return@executeOnPooledThread
                        }
                        val a = Asked(row.socket, name, seen.id, q).apply { streamed = true; hangUp = opened }
                        // hand-state 폴과 같은 분기로 그린다 — Seen 이 스트림을 Handover 모양으로 접어 준다.
                        fun shown() {
                            val h = seen.handover()
                            when {
                                h.over -> { a.over = true; a.line = MagiBundle.msg("plan.done", h.news?.ifEmpty { null } ?: MagiBundle.msg("common.noreason")) }
                                h.done -> { a.over = true; a.answered = true; a.line = MagiBundle.msg("plan.requests.answer", h.answer?.lineSequence()?.firstOrNull() ?: "") }
                                else -> a.line = MagiBundle.msg("plan.requests.working")
                            }
                        }
                        shown()
                        asked.add(a)
                        tell(MagiBundle.msg("plan.ask.sent", name, seen.id.takeLast(6)))
                        paintAskedNow()
                        val end = A2AClient.follow(
                            a2a, seen, name,
                            heard = { shown(); paintAskedNow() },
                            stopped = { a.stop },
                            first = {
                                opened.use { o ->
                                    while (!a.stop) { seen.event(o.next() ?: break); shown(); paintAskedNow() }
                                }
                            },
                        )
                        a.hangUp = null
                        if (end != null) { a.over = true; a.line = MagiBundle.msg("plan.done", end) }
                        if (!a.stop) paintAskedNow()
                        return@executeOnPooledThread
                    }
                    val r = runCatching {
                        DaemonClient.connect(java.nio.file.Paths.get(row.socket)).use {
                            // 라벨은 코어 규약을 탄다: DispatchMark("— asked by ")가 첫머리에
                            // 없으면 수신 쪽 셋이 조용히 빠진다 — 체이닝 금지 판정, 발신자 파싱,
                            // 회신 경로 지침(리뷰 F3; fleet.go 의 그 마크).
                            it.exchange(Request(
                                method = "hand",
                                name = "— asked by ide:" + project.name +
                                    " (사람이 IDE 플릿 판에서 보냄; 답은 hand-state 로 읽는다 — 회신 채널 없음)",
                                text = q, looking = looking,
                            ))
                        }
                    }.getOrElse { e -> tell(MagiBundle.msg("plan.ask.failed", e.message ?: MagiBundle.msg("common.noreason"))); return@executeOnPooledThread }
                    if (r.ok && !r.out.isNullOrBlank()) {
                        asked.add(Asked(row.socket, name, r.out!!, q))
                        tell(MagiBundle.msg("plan.ask.sent", name, r.out!!.takeLast(6)))
                        paintAskedNow()
                    } else tell(MagiBundle.msg("plan.ask.refused", r.error ?: MagiBundle.msg("common.noreason"))) // mid-turn 등 — 거절도 답이다
                }
            }
        }
        refreshTalks = { loadTalks() }
        refreshModels = { loadModels() }
        // 펼 때마다 목록을 새로 읽는다(다른 창·명령줄에서 생긴 대화가 여기 서도록).
        talk.addPopupMenuListener(object : javax.swing.event.PopupMenuListener {
            override fun popupMenuWillBecomeVisible(e: javax.swing.event.PopupMenuEvent?) = loadTalks()
            override fun popupMenuWillBecomeInvisible(e: javax.swing.event.PopupMenuEvent?) {}
            override fun popupMenuCanceled(e: javax.swing.event.PopupMenuEvent?) {}
        })
        refresh(); poll() // 두 목록은 만들어질 때 이미 읽기 시작했다
        val timer = Timer(3_000) {
            if (toolWindow.isVisible) {
                refresh(); poll()
                // 두 목록의 재시도는 흐름이 스스로 한다([DaemonList]) — 틱이 되살릴 일이 없다.
            }
        }.apply { isRepeats = true }
        timer.start()
        Disposer.register(toolWindow.disposable) {
            timer.stop()
            // A2A 로 따르던 건들: 다시 붙지 않게 하고, 열린 첫 스트림은 끊어 읽던 스레드를 풀어 준다.
            synchronized(asked) { asked.forEach { it.stop = true; runCatching { it.hangUp?.close() } } }
        }
        project.messageBus.connect(toolWindow.disposable).subscribe(
            ToolWindowManagerListener.TOPIC,
            object : ToolWindowManagerListener {
                override fun toolWindowShown(shown: ToolWindow) {
                    if (shown.id == toolWindow.id) { refresh(); poll(); loadTalks(); loadModels() }
                }
            }
        )
        return board
    }

    /**
     * 끝난 자식을 한 번에 몇 줄까지 그리나.
     *
     * 이 판의 본업은 「지금 무엇이 돌고 있나」라, 지난 것이 그 위를 덮으면 판의 뜻이 바뀐다.
     * 한 턴이 자식을 수십 개 띄우는 것은 이 트리가 이미 겪은 모양이고(등록부가 한도를 두는
     * 이유가 그것이다), 여기도 같은 이유로 자른다.
     */
    private val pastKids = 6

    /**
     * 서브에이전트 한 줄 — 누르면 그 자식의 전사가 하단 독의 탭으로 선다.
     *
     * 라벨을 버튼으로 바꾸지 않는다: 이 판의 다른 줄은 전부 라벨이고, 하나만 버튼이면 그 줄이
     * 판에서 제일 시끄러워진다. 손 모양 커서와 툴팁으로 「누를 수 있다」를 말한다.
     */
    private fun kidRow(project: Project, text: String, sid: String): JBLabel =
        JBLabel(text).apply {
            foreground = Look.faint
            cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
            toolTipText = MagiBundle.msg("plan.kid.tip")
            addMouseListener(object : java.awt.event.MouseAdapter() {
                override fun mouseClicked(e: java.awt.event.MouseEvent) {
                    MagiTabs.open(project, sid, "⛐" + sid.takeLast(6))
                }
            })
        }

    /**
     * 이 데몬이 예약을 고칠 수 있는가 — 핸드셰이크에서 한 번 읽고 기억한다.
     *
     * 화면이 편집기를 그릴지 정하는 자리라 **부르기 전에** 알아야 한다. 없는 문을 부르고 거부를
     * 읽는 방식으로는 「낡은 빌드」와 「거부하는 엔진」을 못 가르는데, 화면은 그 둘에 다른 말을
     * 해야 한다(이 트리의 문 원칙 첫째).
     */
    private companion object {
        /** 편집 판을 「삭제」로 닫았다는 표시. 확인과 호출은 판이 닫힌 뒤에 한다. */
        const val REMOVE_EXIT = com.intellij.openapi.ui.DialogWrapper.NEXT_USER_EXIT_CODE
    }

    /**
     * 프로젝트마다의 판 상태. **팩토리 필드에 두면 안 된다** — `ToolWindowFactory` 는 앱에 하나라,
     * 창 둘(프로젝트 둘)이 같은 칸을 3초마다 번갈아 썼다. gwt 창의 사용량 띠가 magi 프로젝트의 빈
     * 대화(9.9k / 200k, 시스템·도구만)와 제 대화(389k)를 오가며 섰다(2026-10-17 사용자 화면 실측).
     * 데몬 능력도 프로젝트마다 다르다 — 한쪽이 낡은 빌드면 다른 쪽 판까지 그 답을 썼다.
     */
    private class PanelState {
        var canEditCron = false
        /** 이 데몬이 `cron-remove` 를 답하나. 편집 판의 「삭제」는 이것이 참일 때만 선다. */
        var canRemoveCron = false
        var capsRead = false
        /** 이 데몬이 `context` 문을 답하나. 광고 없는 문은 두드리지 않는다. */
        var canAskContext = false
        /** 문이 답한 창 사용량. EDT 밖에서 채우고 EDT 에서 읽으므로 volatile 이다. */
        @Volatile var ctxFromDoor: dev.sayaya.magi.ide.usecase.Rows.Ctx? = null
    }

    private val states = java.util.Collections.synchronizedMap(java.util.WeakHashMap<Project, PanelState>())
    private fun state(project: Project): PanelState = states.getOrPut(project) { PanelState() }

    /**
     * 예약 하나를 고치는 판 — [job] 이 null 이면 새로 만든다.
     *
     * 이름은 **고칠 때 잠근다**: 이름이 잡의 정체이고, 여기서 바꾸면 「고치기」가 조용히
     * 「새로 만들고 옛것을 남기기」가 된다. 바꾸고 싶으면 지우고 다시 만드는 것이 그 뜻에 맞다.
     *
     * 스위치를 안 건드린 편집은 스위치를 안 보낸다(문의 세 갈래 `enabled`) — 말만 고치는 편집이
     * 꺼 둔 잡을 도로 켜면 안 된다.
     */
    private fun editCron(project: Project, job: CronRow?, ws: Workspace,
                         note: (String) -> Unit, after: () -> Unit) {
        val st = state(project)
        val dlg = object : com.intellij.openapi.ui.DialogWrapper(project, true) {
            val name = com.intellij.ui.components.JBTextField(job?.name ?: "").apply {
                isEnabled = job == null
                columns = 18
            }
            val schedule = com.intellij.ui.components.JBTextField(job?.schedule ?: "@daily").apply { columns = 18 }
            val prompt = com.intellij.ui.components.JBTextArea(job?.prompt ?: "", 5, 40).apply {
                lineWrap = true; wrapStyleWord = true
            }
            // **묻거나 돈다 — 하나다.** 데몬이 둘 다인 잡을 거부하므로 화면도 그렇게 묻는다:
            // 라디오 둘이면 「둘 다 채웠다」가 만들어질 수 없고, 거부를 읽어서 배우지 않아도 된다.
            val runs = !job?.command.isNullOrBlank()
            val asks = javax.swing.JRadioButton(MagiBundle.msg("plan.schedule.asks"), !runs)
            val doesRun = javax.swing.JRadioButton(MagiBundle.msg("plan.schedule.runs"), runs)
            // 한 쌍으로 묶어야 배타가 성립한다 — 안 묶으면 둘 다 켜지고 그게 데몬이 거부하는 모양이다.
            val kind = javax.swing.ButtonGroup().apply { add(asks); add(doesRun) }
            val command = com.intellij.ui.components.JBTextField(job?.command ?: "", 24)
            val timeout = com.intellij.ui.components.JBTextField(job?.timeout ?: "", 8)
            fun sync() {
                prompt.isEnabled = asks.isSelected
                command.isEnabled = doesRun.isSelected
                timeout.isEnabled = doesRun.isSelected
            }
            val on = javax.swing.JCheckBox(MagiBundle.msg("plan.schedule.enabled"), job?.enabled ?: true)
            init {
                title = MagiBundle.msg(if (job == null) "plan.schedule.new" else "plan.schedule.edit")
                init()
            }
            override fun createCenterPanel(): javax.swing.JComponent =
                com.intellij.util.ui.FormBuilder.createFormBuilder()
                    .addLabeledComponent(MagiBundle.msg("plan.schedule.name"), name)
                    .addLabeledComponent(MagiBundle.msg("plan.schedule.when"), schedule)
                    .addComponent(asks)
                    .addLabeledComponent("", com.intellij.ui.components.JBScrollPane(prompt))
                    .addComponent(doesRun)
                    .addLabeledComponent(MagiBundle.msg("plan.schedule.cmd"), command)
                    .addLabeledComponent(MagiBundle.msg("plan.schedule.timeout"), timeout)
                    .addComponentToRightColumn(JBLabel(MagiBundle.msg("plan.schedule.cmd.why")).apply {
                        foreground = Look.faint
                    })
                    .addComponent(on)
                    // 사람이 쓰기 전에 규칙을 말한다 — 데몬이 거부한 뒤에 배우는 것보다 싸다.
                    .addComponentToRightColumn(JBLabel(MagiBundle.msg("plan.schedule.hint")).apply {
                        foreground = Look.faint
                    })
                    .panel
            // 지우기는 **있는 잡에만, 문이 있을 때만** 선다. 누르면 판을 닫고 아래에서 한 번 더
            // 묻는다 — 되돌릴 수 없는 일을 단추 하나로 끝내지 않는다.
            override fun createLeftSideActions(): Array<javax.swing.Action> =
                if (job == null || !st.canRemoveCron) emptyArray()
                else arrayOf(object : DialogWrapperAction(MagiBundle.msg("plan.schedule.remove")) {
                    override fun doAction(e: java.awt.event.ActionEvent?) = close(REMOVE_EXIT)
                })
            override fun getPreferredFocusedComponent(): javax.swing.JComponent =
                when {
                    job == null -> name
                    runs -> command
                    else -> prompt
                }
        }
        // 고른 종류만 열려 있다 — 잠근 칸에 친 글자가 조용히 버려지지 않게.
        dlg.asks.addActionListener { dlg.sync() }
        dlg.doesRun.addActionListener { dlg.sync() }
        dlg.sync()
        dlg.show()
        if (dlg.exitCode == REMOVE_EXIT && job != null) {
            if (removeAsked(project, job.name)) removeCron(job.name, ws, note, after)
            return
        }
        if (dlg.exitCode != com.intellij.openapi.ui.DialogWrapper.OK_EXIT_CODE) return
        val n = dlg.name.text.trim()
        val sch = dlg.schedule.text.trim()
        val e = dev.sayaya.magi.ide.usecase.Schedules.edit(
            dlg.doesRun.isSelected, dlg.prompt.text, dlg.command.text, dlg.timeout.text)
        // 스위치를 안 건드렸으면 안 보낸다.
        val flag = if (job != null && dlg.on.isSelected == job.enabled) null else dlg.on.isSelected
        ws.onDaemon({ note(MagiBundle.msg("common.failed", it)) }) { c ->
            val r = c.setCron(n, sch, e.prompt, flag, e.command, e.timeout)
            if (!r.ok) note(MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
            else SwingUtilities.invokeLater { after() }
        }
    }

    /** 되돌릴 수 없으니 한 번 더 묻는다. 시험이 대화상자 없이 이 갈림을 넘을 수 있게 따로 둔다. */
    internal var removeAsked: (Project, String) -> Boolean = { project, name ->
        com.intellij.openapi.ui.Messages.showYesNoDialog(
            project, MagiBundle.msg("plan.schedule.remove.confirm", name),
            MagiBundle.msg("plan.schedule.remove.title"), com.intellij.openapi.ui.Messages.getWarningIcon(),
        ) == com.intellij.openapi.ui.Messages.YES
    }

    /** 예약 하나를 지우고, 됐으면 그렇게 말하고 목록을 새로 읽는다. */
    internal fun removeCron(name: String, ws: Workspace, note: (String) -> Unit, after: () -> Unit) {
        ws.onDaemon({ note(MagiBundle.msg("common.failed", it)) }) { c ->
            val r = c.removeCron(name)
            if (!r.ok) note(MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
            else { note(MagiBundle.msg("plan.schedule.removed", name)); SwingUtilities.invokeLater { after() } }
        }
    }

    /** 예약 파일을 다시 읽게 하고, 결과를 말한 뒤 목록을 새로 읽는다. */
    internal fun reloadCron(ws: Workspace, note: (String) -> Unit, after: () -> Unit) {
        ws.onDaemon({ note(MagiBundle.msg("common.failed", it)) }) { c ->
            val r = c.reloadCron()
            if (!r.ok) note(MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
            else { note(MagiBundle.msg("plan.schedule.reloaded")); SwingUtilities.invokeLater { after() } }
        }
    }

    /** 토큰 수를 사람 눈금으로. 정수 나눗셈의 "0k" 를 안 만든다(1k 미만은 그대로). */
    private fun k(n: Int): String = if (n >= 1000) "${n / 1000}k" else "$n"

    /**
     * 플릿 한 행. 목격담은 흐리게+나이, 사람 기다리면 강조 — 그리고 **저쪽에 쌓인 대기**가
     * 있으면 센다(`waiting`): 남에게 청한 일이 어디서 기다리는지가 이 판의 절반이다.
     */
    /** 컨텍스트 띠 조각의 이름(Office 와 같은 낱말: 시스템 · 도구 목록 · 대화 · 호출 · 결과). */
    private fun partName(part: dev.sayaya.magi.ide.usecase.ContextGauge.Part): String = Look.partName(part)

    private fun fleetRow(r: RosterRow, crowded: Boolean = false, self: Boolean = false): JBLabel {
        // 번들의 이 조각들은 「 — 작업 중」처럼 앞 공백을 품고 적혀 있지만 `.properties` 는 `=` 뒤의
        // 앞 공백을 버린다. 그래서 실물 화면에 「ws— 작업 중」이 섰다. 간격은 여기서 붙인다.
        fun part(key: String, vararg args: Any): String = " " + MagiBundle.msg(key, *args).trimStart()
        // 이름이 없는 컴패니언은 그 워크스페이스 이름으로 부른다. 소켓 파일명(`daemon-magi-6lw0yxf3.sock`)은
        // 사람이 알아볼 이름이 아니다 — 실물 화면에 그렇게 떠 있었다. 둘 다 없을 때만 소켓을 쓴다.
        val dir = r.workdir?.takeIf { it.isNotBlank() }?.substringAfterLast('/')
        val name = r.name?.takeIf { it.isNotBlank() } ?: dir ?: r.socket.substringAfterLast('/')
        val role = r.role?.takeIf { it.isNotBlank() }?.let { " · $it" }.orEmpty()
        // 컴패니언 상태 열거형 처리 (`internal/adapter/fleet/fleet.go`의 `State` 6종 대응):
        // 코어 설계 원칙: "nobody is listening and a turn was left open — a crash, a kill, a closed laptop. Every other view renders this identically to a finished session, which is why it is here."
        // 정상 종료(stopped)와 작업 처리 중 비정상 중단(abandoned)을 명확히 구분하여 렌더링합니다.
        // 미지의 신규 상태값이 전달될 경우 임의 추정 대신 원문 문자열을 그대로 노출합니다.
        val state = when (r.state) {
            "waiting" -> part("plan.companions.waiting")
            "working" -> part("plan.companions.working")
            "idle" -> ""
            "abandoned" -> part("plan.companions.abandoned")
            "stopped" -> part("plan.companions.stopped")
            "remote" -> part("plan.companions.remote")
            else -> r.state?.let { " — $it" }.orEmpty()
        }
        // 컴패니언 작업 부하(Load) 표시:
        // 코어 로드 산정 공식: "they decide where team-addressed work goes… load is Waiting + (1 if Handling)".
        // 대기 큐(`waiting`)뿐만 아니라 현재 작업 처리 중(`handling`) 여부를 함께 표기하여 수동 작업 위임 시 판단 근거를 제공합니다.
        val load = listOf(
            if (r.handling) part("plan.companions.busy") else "",
            if (r.waiting > 0) part("plan.companions.queue", r.waiting) else "",
        ).filter { it.isNotBlank() }.joinToString("")
        // 컴패니언 수행 가능 역할(does) 및 전체 지원 수(can) 가시화:
        // 코어 설계 의도: "Does NAMES those things… a name is enough to pick a companion out of a roster".
        // 라이브 실측(2026-09-10)에서 다중 컴패니언이 동일 모델('idle · sonnet')로 표시되어 식별 불가능하던 문제를 해결합니다.
        // `can`은 전체 기능 개수이고 `does`는 대표 샘플(최대 3개, `MaxDoes`)이므로 잔여 개수가 존재할 경우 '+N' 형식으로 표기합니다.
        val does = r.does.orEmpty().filter { it.isNotBlank() }
        val offers = if (does.isEmpty()) "" else {
            val head = does.take(3)
            val rest = maxOf(r.can, does.size) - head.size
            "  · " + head.joinToString(", ") + (if (rest > 0) " +$rest" else "")
        }
        val where = dir?.takeIf { it != name }?.let { "  ($it)" }.orEmpty()
        // 가십 프로토콜 기반 마지막 목격 시각(초 단위 값을 자연어 경과 시간으로 변환).
        val seen = if (r.sighting) part("plan.companions.seen", RowText.ago(r.ageSeconds)) else ""
        val share = if (crowded) part("plan.companions.same") else "" // 동일 워크스페이스에 둘 이상 기동 시 파일 수정 충돌 주의 경고
        // 자기 행은 목록에 남는다(자기에게 건네면 지금 턴 뒤로 미룬다 — 막지 않는 의도). 그러니 「다른
        // 컴패니언」 아래에 섰을 때 그것이 이 창이라는 말이 있어야 한다.
        val mine = if (self) part("plan.companions.self") else ""
        // 한 줄에는 누구이고 지금 어떤가만 선다 — 상태 점 · 이름 · (이 창) · 상태 · 부하 · 동거 · 목격.
        // 할 수 있는 일(does)·역할·폴더·소켓은 툴팁으로 옮겼다. 줄에 다 싣던 때는 할 수 있는 일 목록이
        // 줄마다 판 끝에서 잘려, 긴 꼬리만 보이고 정작 상태가 밀려났다(사용자 지적, 2026-09-27).
        val line = name + mine + state + load + share + seen
        // 툴팁은 여러 줄 HTML 이다 — 줄마다 남이 지은 글자(이름·역할·할 수 있는 일)라 하나씩 거른다(Markup.text).
        val tip = buildList {
            add(name + mine + state + load + share + seen)
            if (role.isNotBlank()) add(role.removePrefix(" · "))
            if (offers.isNotBlank()) add(MagiBundle.msg("plan.companions.does", offers.removePrefix("  · ")))
            if (where.isNotBlank()) add(MagiBundle.msg("plan.companions.where", where.trim().removeSurrounding("(", ")")))
            add(r.socket)
        }.joinToString("<br>", "<html>", "</html>") { dev.sayaya.magi.ide.usecase.Markup.text(it) }
        val dot = when {
            r.sighting -> Look.muted
            r.state == "working" -> Look.accent
            r.state == "waiting" -> Look.primary
            r.state == "abandoned" -> Look.error
            else -> Look.faint
        }
        return JBLabel(line, Look.dot(dot), javax.swing.SwingConstants.LEFT).apply {
            iconTextGap = JBUI.scale(6)
            foreground = when {
                r.sighting -> Look.muted
                r.state == "waiting" -> Look.primary
                else -> Look.body
            }
            border = JBUI.Borders.empty(2, 0)
            // 줄이 짧아도 판이 더 좁으면 … 로 잘린다(판은 가로로 안 넓어진다). 전부는 툴팁에서 읽는다.
            toolTipText = tip
        }
    }

    /** 이 판의 빈 상태 한 줄. 다섯 절이 두 가지 모양(흐린 글씨·기울인 들여쓰기)으로 제각각이었다. */
    private fun none(text: String): JBLabel = JBLabel(text).apply { foreground = Look.faint }
}
