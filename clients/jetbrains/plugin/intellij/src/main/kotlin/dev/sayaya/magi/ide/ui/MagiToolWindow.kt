package dev.sayaya.magi.ide.ui

import com.intellij.openapi.Disposable
import com.intellij.openapi.application.ApplicationManager
import com.intellij.openapi.project.Project
import com.intellij.openapi.util.Disposer
import com.intellij.openapi.wm.ToolWindow
import com.intellij.openapi.wm.ToolWindowFactory
import com.intellij.ui.components.JBLabel
import com.intellij.ui.components.JBPanel
import com.intellij.ui.components.JBScrollPane
import com.intellij.ui.components.JBTextArea
import com.intellij.ui.content.ContentFactory
import com.intellij.util.ui.JBUI
import dev.sayaya.magi.ide.model.Ask
import dev.sayaya.magi.ide.model.Subject
import dev.sayaya.magi.ide.model.Response
import dev.sayaya.magi.ide.model.Waiting
import dev.sayaya.magi.ide.transport.DaemonClient
import dev.sayaya.magi.ide.transport.HandServer
import dev.sayaya.magi.ide.transport.Published
import dev.sayaya.magi.ide.usecase.Companion
import dev.sayaya.magi.ide.usecase.Markup
import dev.sayaya.magi.ide.model.FileRef
import dev.sayaya.magi.ide.model.LogEvent
import dev.sayaya.magi.ide.model.SessionRow
import dev.sayaya.magi.ide.usecase.Assist
import dev.sayaya.magi.ide.usecase.End
import dev.sayaya.magi.ide.usecase.Authorship
import dev.sayaya.magi.ide.usecase.Hand
import dev.sayaya.magi.ide.usecase.Level
import dev.sayaya.magi.ide.usecase.Problems
import dev.sayaya.magi.ide.usecase.Row
import dev.sayaya.magi.ide.usecase.RowText
import dev.sayaya.magi.ide.usecase.Rows
import dev.sayaya.magi.ide.usecase.Who
import dev.sayaya.magi.ide.usecase.Transcript
import java.awt.BorderLayout
import java.awt.Color
import java.awt.FlowLayout
import javax.swing.BorderFactory
import javax.swing.JButton
import javax.swing.SwingUtilities

/**
 * 대화형 인터페이스 — magi 컴패니언과 상호작용하고 질문 및 승인 요청에 응답하는 창입니다. **하단 도구 창(Bottom Dock)**에 배치됩니다.
 *
 * 콘솔 환경에서는 대화 뷰가 중앙에 위치하지만(`docs/UI.md` §2.2), IDE 환경에서 중앙은 코드 편집의 영역이므로
 * §5의 첫 번째 원칙("IDE와 겹치는 기능은 만들지 않는다")에 따라 하단 독에 배치합니다.
 * IntelliJ에서 지속적인 출력 스트림을 다루는 Run, Terminal, Build 창과 일관된 배치입니다.
 * 런타임 상세 상태는 설정 화면([MagiConfigurable] — 2026-08-29 사용자 결정) 안으로 분리되었으며, 상시 상태는 상태 표시줄이 담당합니다.
 *
 * 트랜스크립트는 데몬의 `transcript` 문에서 이벤트 스트림으로 수신되며, 셰이퍼([Rows])가 화면 행 단위로 가공합니다.
 * 행 변환 규칙은 `docs/TRANSCRIPT.ko.md`의 명세를 따르며, 이 창은 해당 행을 렌더링([renderRow])합니다.
 * 초기 구현에서는 `#seq type (actor)` 메타데이터만 표기되어 사용자가 입력한 메시지와 답변 본문이 표시되지 않던 누락이 실측되어,
 * 행 본문이 정상 구성되는지 골든 테스트로 검증하고 있습니다.
 *
 * 소켓 입출력은 모두 백그라운드 스레드 풀에서 실행됩니다. EDT(Event Dispatch Thread)에서 소켓을 점유하면 데몬 응답 지연 시 IDE 전체가 블로킹됩니다.
 */
// Transcript replay and the composer use daemon events, not IDE indices. Without
// DumbAware the platform hides their content while startup indexing is running.
class MagiToolWindow : ToolWindowFactory, com.intellij.openapi.project.DumbAware {
    /**
     * 이 프로젝트에 해당 도구 창이 유효한지 판정합니다(UI Guidelines · Tool window:
     * "don't display the button when the window doesn't apply to the project setup").
     *
     * **가벼운 검사만 수행합니다.** 「데몬 생존 여부」로 판정하면 데몬을 나중에 기동하는 일반적인 사용 흐름에서
     * 버튼이 영구적으로 나타나지 않아 기동 액션에 접근할 수 없게 됩니다. 워크스페이스가 될 수 있는 디렉터리 경로가
     * 존재하는지만 확인하며, 웰컴 화면이나 프로젝트 경로가 없는 임시 창에서만 비활성화됩니다.
     */
    override fun shouldBeAvailable(project: Project) = project.basePath != null

    override fun createToolWindowContent(project: Project, toolWindow: ToolWindow) {
        val view = View(project)
        // 채팅은 우측 독에 선다. 「MAGI 현황」 판은 같은 자리를 나눠 쓰고, 제목 표시줄 맨 앞의 설정
        // 단추가 둘을 맞바꾼다(사용자 결정, 2026-11-22 — 예전엔 판이 우측, 채팅이 하단에 따로 섰다).
        val swap = ChatBoardSwap(view.root, PlanToolWindow().build(project, toolWindow))
        // 상태 표시 위치 설계:
        // 과거 라벨 컴포넌트 시절에는 변경 빈도가 낮은 한 줄 텍스트가 전사 위쪽 영역을 크게 점유했습니다
        // (사용자 실측 피드백: "변하는 데이터도 없는데 너무 넓은 공간을 차지함").
        // 도구 창의 정체성은 제목 표시줄에서 나타내고, 상시 가시성이 필요한 상태는 상태 표시줄이 담당합니다(`docs/UI.ko.md` §3.1).
        // 제어 액션들은 기어 메뉴로 이동하고(설정 창은 영속 구성의 공간임 — `docs/UI.ko.md` §5), 처리 결과는 전사 로그로 보고됩니다.
        // 실행 중지(Stop) 버튼은 제목 표시줄 타이틀 액션으로 배치하여, 실행 중인 턴을 언제든 중지할 수 있으면서도 전송 버튼 옆 공간을 낭비하지 않도록 했습니다(TUI의 Esc 키와 동급).
        // 정보 카드는 **제목 표시줄** 아이콘으로 접어 둡니다(사용자 요구: Office 리본처럼 축소하여 빠른 접근 지원).
        // 기어 메뉴 대신 팝업 아이콘을 사용하는 이유는 단순 액션 목록이 아닌 상태 정보(상태 인디케이터 및 버전 번호)를 표시하는 전용 UI이기 때문입니다.
        toolWindow.setTitleActions(listOf(object : com.intellij.openapi.actionSystem.AnAction(
            MagiBundle.msg("chat.board.toggle"), MagiBundle.msg("chat.board.toggle.tip"), com.intellij.icons.AllIcons.Actions.SwapPanels) {
            override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) = swap.flip()
        }, view.runtimeAction(), view.infoAction(), view.latestAction(), object : com.intellij.openapi.actionSystem.AnAction(
            MagiBundle.msg("chat.stop"), MagiBundle.msg("chat.stop.tip"), com.intellij.icons.AllIcons.Actions.Suspend) {
            override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                MagiWindows.of(project)?.interruptFromTitle()
            }
        }))
        toolWindow.setAdditionalGearActions(com.intellij.openapi.actionSystem.DefaultActionGroup(
            object : com.intellij.openapi.actionSystem.AnAction(MagiBundle.msg("chat.menu.tabs")) {
                override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                    // 목록은 sessions 문(최근 활동 순 — 차례는 데몬 것), 고르면 고정 탭이 선다.
                    // 탭 전환은 보기다 — resume 을 부르지 않는다(§4.2b).
                    fun balloon(t: String) = com.intellij.notification.NotificationGroupManager
                        .getInstance().getNotificationGroup("magi")
                        .createNotification(t, com.intellij.notification.NotificationType.WARNING)
                        .notify(project)
                    Workspace(project).onDaemonWithoutChat({ balloon(MagiBundle.msg("chat.sessions.failed", it)) }) { comp ->
                        // 침묵 금지(§0.5-7): 문이 없거나 목록이 비면 그 사실이 풍선으로 선다 —
                        // 눌렀는데 아무 일도 안 나는 메뉴는 없는 메뉴보다 나쁘다.
                        val sr = comp.sessions()
                        val rows = if (sr.ok) sr.sessions.orEmpty() else null
                        if (rows == null) {
                            balloon(MagiBundle.msg("chat.sessions.nodoor") +
                                (sr.error?.let { " — " + it.lineSequence().first().take(80) } ?: ""))
                            return@onDaemonWithoutChat
                        }
                        if (rows.isEmpty()) { balloon(MagiBundle.msg("chat.sessions.none")); return@onDaemonWithoutChat }
                        SwingUtilities.invokeLater {
                            // 라벨 기반 역조회(indexOf)는 동일 라벨 중복 시 오매핑 위험이 있으므로 SessionRow 객체를 직접 보유하여 선택합니다.
                            class Pick(val row: SessionRow) {
                                // 마지막 활동 시각 표시:
                                // 실측(2026-09-10) 기준 대화 목록이 241개에 달했고, 제목과 6자리 ID만으로는
                                // 제목이 없는 51개 세션을 포함해 원하는 대화를 탐색하기 어려웠습니다.
                                // 코어 데몬이 항상 전송하는 `lastActivity` 필드를 활용하여,
                                // VS Code 클라이언트와의 정합성을 맞춰 당일 활동은 시:분, 이전 활동은 날짜를 접두어로 표시합니다.
                                override fun toString() =
                                    (row.title?.take(40)?.ifBlank { null } ?: MagiBundle.msg("chat.untitled")) +
                                        "  ·" + row.id.takeLast(6) +
                                        RowText.asked(row.lastActivity).let { if (it.isEmpty()) "" else "  ·$it" }
                            }
                            com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                                .createPopupChooserBuilder(rows.map { Pick(it) })
                                .setTitle(MagiBundle.msg("chat.pick.title"))
                                .setItemChosenCallback { picked ->
                                    MagiTabs.open(project, picked.row.id, "·" + picked.row.id.takeLast(6))
                                }
                                .createPopup()
                                .showInFocusCenter()
                        }
                    }
                }
            },
            view.verb(MagiBundle.msg("chat.menu.compact")) { it.compact() },
            view.verb(MagiBundle.msg("chat.menu.rewind")) { it.rewind(1) },
        ))
        MagiWindows.put(project, view)
        // 도구 창의 생명주기에 바인딩합니다. 등록 해제 누락 시 창이 닫힌 후에도 소켓 스트림 및 리소스가 잔류하게 됩니다.
        Disposer.register(toolWindow.disposable, view)
        // 콘텐츠는 하나다 — 채팅과 판이 카드로 그 안에 있다([ChatBoardSwap]). 탭 머리는 서지 않는다.
        // 「지적 사항」 탭은 없앴다(사용자 결정, 2026-11-22: 쓰이지 않았다).
        val make = ContentFactory.getInstance()
        // 기본 탭 닫기 방지:
        // Content의 `isCloseable` 기본값은 true이며, 도구 창 선언의 `canCloseContents="true"`는 창 전체의 탭 닫기를 허용합니다.
        // 기본 탭이 닫힐 경우 `createToolWindowContent`는 재호출되지 않아 UI 복구가 불가능해지고,
        // View는 Content가 아닌 ToolWindow Disposable에 바인딩되어 있어 UI만 닫히고 스트림은 살아 있는 리소스 누수가 발생합니다(리뷰 R1).
        val main = make.createContent(swap.component, MagiBundle.msg("chat.tab.chat"), false).apply { isCloseable = false }
        toolWindow.contentManager.addContent(main)
        // 첫 탭 이름은 대화 제목, 그 옆에 도는 서브에이전트 탭(사용자 결정, 2026-11-23 — [SubagentTabStrip]).
        SubagentTabStrip(project, toolWindow, main).also { Disposer.register(toolWindow.disposable, it) }.start()
        view.refresh()
    }

    /**
     * [pinned] 파라미터가 지정되면 해당 대화 세션에 고정된 독립 탭으로 동작합니다(`docs/UI.ko.md` §4.2b):
     * 전역 공표 상태나 `session.moved` 이벤트를 따르지 않으며, 입력 메시지를 지정된 세션 ID로만 라우팅합니다(계약: submit/steer는 대상 세션의 턴을 시작함).
     * null인 경우 전역 활성 세션을 추종하는 메인 패널로 동작합니다.
     */
    internal class View(
        private val project: Project,
        private val pinned: String? = null,
        private val sendConnection: ((String, (String) -> Unit, (Companion) -> Unit) -> Unit)? = null,
        private val sendSession: (() -> String?)? = null,
        private val suggestRequest: ((String, (String?) -> Unit) -> Unit)? = null,
        private val filesRequest: ((String, (List<String>) -> Unit) -> Unit)? = null,
        private val fileChooser: ((List<String>, (String) -> Unit) -> Unit)? = null,
        approvalPatchOpener: ((com.intellij.openapi.vfs.VirtualFile) -> Unit)? = null,
        approvalDiffPresenter: ((com.intellij.diff.requests.SimpleDiffRequest) -> Unit)? = null,
        outputOpener: ((com.intellij.openapi.vfs.VirtualFile) -> Unit)? = null,
        private val editorOpener: EditorOpener = EditorOpener(
            project,
            outputOpener = outputOpener,
            approvalPatchOpener = approvalPatchOpener,
            approvalDiffPresenter = approvalDiffPresenter,
        ),
        private val answerRecoveryViewer: ((dev.sayaya.magi.ide.usecase.AnswerDrafts.Recovery, onCopy: () -> Unit, onDelete: () -> Unit) -> Unit)? = null,
    ) : Disposable {
        private val workspace = Workspace(project)
        private val sendDrafts = dev.sayaya.magi.ide.usecase.SendDrafts()
        private val answers = dev.sayaya.magi.ide.usecase.AnswerDrafts()
        private val answerTransitions = AnswerTransitionCoordinator(answers)
        private var waitingQuestion: Waiting? = null
        private var waitingSession: String? = null
        internal val suggestCoordinator = SuggestCoordinator()
        val inputEpoch: Long get() = suggestCoordinator.epoch
        private var commitResetTimer: javax.swing.Timer? = null
        private val inputGate: ComposerInputGate = ComposerInputGate(
            onScheduleTimer = { delayMs -> scheduleCommitReset(delayMs) },
            onCancelTimer = { cancelCommitReset() },
            // 조합 중에 온 Enter: 확정된 글자가 문서에 들어간 뒤 보낸다
            onDeferredSend = { javax.swing.SwingUtilities.invokeLater { if (!closing.get()) say() } },
        )
        private fun scheduleCommitReset(delayMs: Long) {
            commitResetTimer?.stop()
            commitResetTimer = javax.swing.Timer(delayMs.toInt()) {
                inputGate.onTimerExpired()
            }.apply {
                isRepeats = false
                start()
            }
        }
        private fun cancelCommitReset() {
            commitResetTimer?.stop()
            commitResetTimer = null
        }
        private val sendButton = JButton(MagiBundle.msg("chat.send")).apply { addActionListener { say() } }
        private val answerLabel = JBLabel()
        private val answerCancel = JButton(MagiBundle.msg("chat.answer.cancel")).apply { addActionListener { cancelAnswer() } }
        private val answerBar = JBPanel<JBPanel<*>>(BorderLayout()).apply {
            add(answerLabel, BorderLayout.CENTER); add(answerCancel, BorderLayout.EAST); isVisible = false
        }
        private val recovery = JButton().apply {
            isVisible = false
            addActionListener {
                com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                    .createPopupChooserBuilder(sendDrafts.failures)
                    .setTitle(MagiBundle.msg("chat.send.recovery"))
                    .setItemChosenCallback { recoverSend(it.attempt) }
                    .createPopup().showUnderneathOf(this)
            }
        }
        private val answerRecovery = JButton().apply {
            isVisible = false
            addActionListener {
                val items = answers.recoveries
                if (items.isEmpty()) return@addActionListener
                com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                    .createPopupChooserBuilder(items)
                    .setTitle(MagiBundle.msg("chat.answer.recovery"))
                    .setItemChosenCallback { showAnswerRecovery(it) }
                    .createPopup().showUnderneathOf(this)
            }
        }
        val root = JBPanel<JBPanel<*>>(BorderLayout())
        /** 도구 창 제목 표시줄에 상태 텍스트를 업데이트하는 핸들러. ToolWindow 구성부에서 주입합니다. */
        var title: (String) -> Unit = {}
        /**
         * 서 있는 물음의 글. 라벨이 아니라 읽기 전용 HTML 판이다 — 물음과 근거를 끌어서 골라 옮겨 적을 수
         * 있어야 해서다(2026-10-17 사용자 요청: 라벨이라 선택이 안 됐다).
         */
        private val prompt = Look.selectableHtml().apply { border = Look.quiet }
        /** 입력줄 ↑/↓ 의 목록 — 데몬의 `prompts` 문(모든 대화에서 사람이 친 것). */
        private val recall = dev.sayaya.magi.ide.usecase.PromptRecall()

        private val buttons = ReviewSurface.actions()
            .apply { border = JBUI.Borders.empty(0, 8, 6, 8) }
        // 8px plus the scroll pane's 2px edge: the same 10px around the text on every side (it was 10 by 12).
        private val input = JBTextArea(1, 40).apply { border = JBUI.Borders.empty(8); textEditMenu(this) }
        private fun updateComposerHint() {
            if (closing.get() || project.isDisposed) return
            val activeKey = answers.active
            val key = when {
                mood.phase == Phase.Disconnected -> "chat.composer.hint.disconnected"
                activeKey != null -> {
                    if (answers.busy(activeKey)) "chat.composer.hint.busy"
                    else "chat.composer.hint.answer"
                }
                sendDrafts.inFlight(currentSendSession()) -> "chat.composer.hint.busy"
                else -> "chat.composer.hint.default"
            }
            val msg = MagiBundle.msg(key)
            input.emptyText.text = msg
            input.accessibleContext.accessibleName = msg
        }
        private var restoringAnswerDraft = false
        private fun restoreAnswerText(text: String) {
            restoringAnswerDraft = true
            try {
                input.text = text
            } finally {
                restoringAnswerDraft = false
            }
        }
        private val hint = JBLabel(" ").apply {
            // 빈 공간 점유 방지(사용자 실측 피드백: 입력란 하단 과도한 여백 방지):
            // 알림 및 힌트가 존재할 때만 가시화하여 상시 레이아웃 낭비를 최소화합니다.
            isVisible = false
            foreground = Look.faint
            border = JBUI.Borders.empty(2, 12, 6, 12)
        }
        /** 마지막으로 수신된 입력 자동완성 제안. Tab 키 입력 시 적용됩니다. */
        private var slashPopup: com.intellij.openapi.ui.popup.JBPopup? = null
        private var slashList: javax.swing.JList<*>? = null
        private var chooseSlash: ((Int) -> Unit)? = null
        private val slashPrefix = Regex("/[^/\\s]*")
        private var suggestion: String? = null
        // 압축 막대와 그 갱신 타이머. 하단을 짓는 init 블록이 쓰므로 그보다 먼저 선언한다
        // (그리는 일은 아래 [paintFold]).
        private val foldBar = javax.swing.JProgressBar(0, 1000)
        // 진행 문구는 막대 위 가운데 따로 둔다 — 얇은 막대 UI 는 isStringPainted 글자를 그리지 않았다(실물 화면).
        private val foldLabel = javax.swing.JLabel("", javax.swing.SwingConstants.CENTER).apply { foreground = Look.faint }
        /** 대화 안의 압축 진행 말풍선: 가운데 문구 + 막대, 사방 여백. [rowPanel] 이 진행 행에 붙인다. */
        private val foldBubble: javax.swing.JPanel = object : javax.swing.JPanel(BorderLayout(0, JBUI.scale(6))) {
            override fun paintComponent(g: java.awt.Graphics) {
                super.paintComponent(g)
                val canvas = g.create() as java.awt.Graphics2D
                try {
                    val c = Look.muted
                    canvas.setRenderingHint(java.awt.RenderingHints.KEY_ANTIALIASING, java.awt.RenderingHints.VALUE_ANTIALIAS_ON)
                    canvas.color = java.awt.Color(c.red, c.green, c.blue, 18)
                    canvas.fillRoundRect(2, 2, width - 5, height - 5, 12, 12)
                    canvas.color = java.awt.Color(c.red, c.green, c.blue, 65)
                    canvas.drawRoundRect(2, 2, width - 5, height - 5, 12, 12)
                } finally { canvas.dispose() }
            }
        }.apply {
            isOpaque = false
            border = JBUI.Borders.empty(8, 14, 10, 14)
            add(foldLabel, BorderLayout.NORTH)
            add(foldBar, BorderLayout.CENTER)
        }
        private val foldTick = javax.swing.Timer(500) { paintFold(); paintPlan() }.apply { isRepeats = true }

        // 계획 줄 — 대화 맨 위. 계획 창이 오른쪽에 따로 있어 대화를 보는 동안 지금 어디쯤인지가
        // 안 보였다. 한 줄로 몇 단계 중 몇 번째·지금 과정을 말하고, 누르면 단계 목록이 펼쳐진다.
        private var planOpen = false
        private var planKey = ""
        private val planHead = com.intellij.ui.components.JBLabel().apply {
            border = JBUI.Borders.empty(6, 12)
            // 접힌 한 줄은 가운데, 펼치면 단계 목록과 맞춰 왼쪽([paintPlan]). 굵게 — 대화와 한눈에 갈린다.
            horizontalAlignment = javax.swing.SwingConstants.CENTER
            font = JBUI.Fonts.label().asBold()
            cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
        }
        private val planList = JBPanel<JBPanel<*>>().apply {
            layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
            border = JBUI.Borders.empty(0, 28, 6, 12)
            isOpaque = false
            isVisible = false
        }
        private val planStrip = object : JBPanel<JBPanel<*>>(BorderLayout()) {
            // 바탕도 말풍선처럼 둥글게 칠한다 - 모서리 밖은 부모가 그린다(불투명이 아니다).
            override fun paintComponent(g: java.awt.Graphics) {
                val canvas = g.create() as java.awt.Graphics2D
                try {
                    canvas.setRenderingHint(java.awt.RenderingHints.KEY_ANTIALIASING, java.awt.RenderingHints.VALUE_ANTIALIAS_ON)
                    canvas.color = background
                    canvas.fillRoundRect(2, 2, width - 5, height - 5, Look.BUBBLE_ARC, Look.BUBBLE_ARC)
                } finally { canvas.dispose() }
            }
        }.apply {
            // 대화와 구분한다: primaryContainer 바탕에 대화 말풍선과 같은 1px 옅은 둥근 테두리(네 변, [Look.BubbleBorder]).
            isOpaque = false
            background = Look.primaryContainer
            border = Look.BubbleBorder(Look.bubbleEdge(Look.primary))
            isVisible = false
            add(planHead, BorderLayout.NORTH)
            add(planList, BorderLayout.CENTER)
            val toggle = object : java.awt.event.MouseAdapter() {
                override fun mouseClicked(e: java.awt.event.MouseEvent) {
                    planOpen = !planOpen
                    planKey = ""
                    paintPlan()
                }
            }
            planHead.addMouseListener(toggle)
        }
        // 복구 띠 - 지난 멈춤(재시작·중단)이 이 대화에 남긴 것. 판정은 core [dev.sayaya.magi.ide.usecase.RecoveryStrip] 이
        // 하고 여기는 칠하기만 한다. 계획 줄이 root 의 NORTH 를 쥐고 있어서(PlanStripViewTest) 띠는 대화를 감싼 판의
        // 위에 선다 - 계획 줄 아래, 대화 위.
        private val recoveryHead = JBLabel().apply { foreground = Look.body; font = font.deriveFont(java.awt.Font.BOLD) }
        private val recoveryCalls = JBPanel<JBPanel<*>>().apply {
            layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
            isOpaque = false
        }
        private val recoveryStrip = JBPanel<JBPanel<*>>(BorderLayout()).apply {
            isOpaque = true
            background = Look.primaryContainer
            border = javax.swing.BorderFactory.createCompoundBorder(Look.BubbleBorder(Look.bubbleEdge(Look.warn)), JBUI.Borders.empty(4, 10))
            isVisible = false
            add(recoveryHead, BorderLayout.NORTH)
            add(recoveryCalls, BorderLayout.CENTER)
        }
        private data class RetryNotice(val until: Long, val attempt: String, val reason: String)
        @Volatile private var retryNotice: RetryNotice? = null
        private val runtimeLabel = JBLabel()
        fun runtimeAction() = object : com.intellij.openapi.actionSystem.AnAction() {
            override fun getActionUpdateThread() = com.intellij.openapi.actionSystem.ActionUpdateThread.EDT
            override fun update(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                val active = MagiWindows.of(project) ?: this@View
                active.paintRuntime()
                e.presentation.text = active.runtimeLabel.text
                e.presentation.description = active.runtimeLabel.text
                e.presentation.isEnabled = false
            }
            override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) {}
        }
        fun latestAction() = object : com.intellij.openapi.actionSystem.AnAction(
            MagiBundle.msg("chat.latest"), MagiBundle.msg("chat.latest"), com.intellij.icons.AllIcons.Actions.MoveDown) {
            override fun getActionUpdateThread() = com.intellij.openapi.actionSystem.ActionUpdateThread.EDT
            override fun update(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                e.presentation.isEnabled = !(MagiWindows.of(project) ?: this@View).tailScroll.isAtEnd
            }
            override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                (MagiWindows.of(project) ?: this@View).tailScroll.followEnd()
            }
        }
        private val runtimeTick = javax.swing.Timer(1000) { paintRuntime() }
        private fun paintRuntime() {
            val retry = retryNotice
            val connected = mood.phase == Phase.Connected
            if (!connected && everBegan) wasDisconnected = true
            if (connected && !replaying && wasDisconnected) { restoredUntil = System.currentTimeMillis() + 4000; wasDisconnected = false }
            runtimeLabel.text = when {
                !connected -> MagiBundle.msg("chat.runtime.reconnecting")
                replaying -> MagiBundle.msg("chat.session.loading")
                answers.active != null -> MagiBundle.msg("chat.runtime.waiting")
                retry != null && retry.until > System.currentTimeMillis() ->
                    MagiBundle.msg("chat.runtime.retry", ((retry.until - System.currentTimeMillis() + 999) / 1000).toString(), retry.attempt,
                        MagiBundle.msg("chat.runtime.reason." + retry.reason))
                restoredUntil > System.currentTimeMillis() -> MagiBundle.msg("chat.link.restored")
                shaper.open -> MagiBundle.msg("chat.runtime.working")
                else -> MagiBundle.msg("chat.runtime.ready")
            }
        }
        private var recoveryKey = ""
        private val dismissedRecoveries = linkedMapOf<String, String>()
        private val debounce = javax.swing.Timer(SuggestCoordinator.DEBOUNCE_DELAY_MS) { askSuggestion() }.apply { isRepeats = false }

        /**
         * 트랜스크립트 뷰 컴포넌트.
         * 스트리밍 프로토콜은 단일 연결을 전용 점유하므로 일반 요청/응답 채널과 공유하지 않습니다(설계 문서 §3 「스트리밍」).
         */
        private val richAnswers = RichAnswer()
        private data class PaintedRow(val row: Row, val open: Boolean, val rich: Boolean, val session: String?, val user: String?, val panel: JBPanel<JBPanel<*>>)
        private var paintedRows = emptyList<PaintedRow>()
        private fun richRenderKey(r: Row) = followedSid.orEmpty() + ":" + RowText.richKey(r) + ":" + (r.outputSeq?.toString() ?: r.text.hashCode().toString())
        // A modern stream explicitly marks the history/live boundary. For a legacy stream,
        // measure silence after a frame, not time since opening a potentially slow socket.
        @Volatile private var replaying = false
        // Every released daemon from 0.42.0 publishes the marker, including for empty sessions.
        @Volatile private var expectsReplayMarker = false
        @Volatile private var lastReplayFrame = 0L
        private val replayGrace = javax.swing.Timer(500) {
            val last = lastReplayFrame
            if (!expectsReplayMarker && last != 0L && System.nanoTime() - last >= 1_500_000_000L) finishReplay()
        }
        private fun beginReplay() {
            lastReplayFrame = System.nanoTime()
            replaying = true
            if (expectsReplayMarker) replayGrace.stop() else replayGrace.restart()
        }
        private fun finishReplay() {
            replayGrace.stop()
            if (replaying) {
                replaying = false
                refreshDisk()
                refresh()
                redrawLog()
                val restoreGeneration = TranscriptCoordinator.of(scroll).generation
                SwingUtilities.invokeLater {
                    restoreReading?.takeIf { TranscriptCoordinator.of(scroll).generation == restoreGeneration }?.let { saved ->
                        tailScroll.restore(saved.top, saved.follow)
                        if (!saved.follow) saved.anchor?.let { column.restore(it) }
                        redrawLog()
                    }
                    restoreReading = null
                }
            }
            // 대화를 열거나 갈아타거나 다시 붙은 뒤 - 그 대화에 지난 멈춤이 남긴 것을 데몬에 묻는다.
            askRecovery()
        }
        private val richRecent = RichRecency(RichAnswer.KEEP)
        private val column = VirtualTranscript { redrawLog() }.apply {
            // Keep traversal in transcript order without sorting the entire history by coordinates.
            // A provider lets Tab leave the transcript; a cycle root would trap it here.
            isFocusTraversalPolicyProvider = true
            focusTraversalPolicy = java.awt.ContainerOrderFocusTraversalPolicy()
        }

        /** 트랜스크립트 복사 액션 핸들러(단일 말풍선 복사 및 범위 선택 복사 지원). */
        private val copying = Copying().also { c ->
            c.rows { shaper.list() }
            c.popup(column) { shaper.list() }
        }
        private val scroll = JBScrollPane().apply {
            viewport = TranscriptViewport()
            setViewportView(column)
            border = JBUI.Borders.empty()
            horizontalScrollBarPolicy = javax.swing.ScrollPaneConstants.HORIZONTAL_SCROLLBAR_NEVER
            // Keep viewport width constant when the growing answer first needs scrolling.
            verticalScrollBarPolicy = javax.swing.ScrollPaneConstants.VERTICAL_SCROLLBAR_ALWAYS
        }
        private val viewportChanged = javax.swing.event.ChangeListener { redrawLog() }
        private val tailScroll = TailScroll(scroll)
        private data class ReadingPosition(val top: Int, val follow: Boolean, val opened: Set<String>, val closed: Set<String>, val anchor: TranscriptGeometry.Anchor? = null)
        private val readingPositions = linkedMapOf<String, ReadingPosition>()
        private var restoreReading: ReadingPosition? = null
        private var restoredUntil = 0L
        private var wasDisconnected = false

        /** 트랜스크립트 셰이퍼. 이벤트 파싱은 워커 스레드에서 수행하며, 렌더링은 EDT에서 스냅샷 기반으로 실행합니다. */
        private val shaper = Rows { key, args -> MagiBundle.msg(key, *args) }

        /**
         * 트랜스크립트 연결 수신 이력 플래그. 계획(Plan) 뷰의 "알 수 없음/없음" 상태 분기 판정에 사용됩니다.
         *
         * **클래스 초기화 순서 주의 (`init` 블록보다 먼저 선언 필요)**:
         * `follow` 호출 시 워커 스레드 기동 전 `began` 콜백이 동기 호출되어 true가 기록되는데,
         * 필드 선언이 `init` 블록 뒤에 위치하면 생성자 초기화 코드에 의해 false로 덮어써지는 버그가 실측되었습니다.
         */
        @Volatile private var everBegan = false

        /**
         * 현재 추종 중인 세션 ID.
         * `session.moved` 이벤트의 만료 여부를 판정하는 기준이 됩니다(이전 세션 로그에 영속화되어 재생 시 재수신될 수 있음).
         */
        @Volatile private var followedSid: String? = null

        /** [follow]와 moved 이벤트 처리 간의 상호 배제 동기화 락. 스트림 누수를 방지합니다. */
        private val followLock = Any()

        /**
         * 연결 상태 인디케이터.
         * "전사 연결됨" 등의 인라인 텍스트 행이 대화 흐름을 방해하지 않도록 색상 및 글리프로 간결하게 표현합니다. 세부 사유는 툴팁에 표시됩니다.
         */
        // 초기 상태 글리프 설정: 비연결 상태는 ◌ 글리프를 사용합니다(Material Design 접근성 가이드라인 준수).
        private val link = JBLabel("◌").apply { foreground = Look.muted; toolTipText = MagiBundle.msg("chat.link.none") }

        // 상태 표현 설계 (Material Design 3 접근성 지침 준수):
        // 색상뿐만 아니라 글리프를 함께 제공하여 구분합니다(● 연결됨, ↻ 재연결 중, ✕ 끊김, ◌ 비연결).
        // 스트림 연결 상태와 도구 어댑터(Hand) 상태는 생명주기가 상이하므로 별도 상태로 분리하여 관리합니다.
        /**
         * 연결 상태 불변 데이터 모델 — 색상, 글리프, 상태 메시지를 원자적 단위로 묶어 관리합니다.
         * 개별 필드를 분리하여 관리할 경우 재연결 루프와 스트림 싱크 간의 경쟁 상태로 인해
         * "녹색 점에 연결 끊김 문구"와 같은 UI 상태 불일치가 발생하는 문제를 방지합니다(리뷰 R6).
         */
        private enum class Phase { Connected, Connecting, Disconnected }
        private data class Mood(val phase: Phase, val colour: Color, val glyph: String, val why: String)

        @Volatile private var mood: Mood = Mood(Phase.Disconnected, Look.muted, "◌", MagiBundle.msg("chat.link.none"))
        @Volatile private var handWhy: String? = null
        private fun mood(colour: Color, glyph: String, why: String, phase: Phase = Phase.Connected) {
            mood = Mood(phase, colour, glyph, why)
            paintLink()
        }
        private fun handSaid(t: String?) { handWhy = t; paintLink() }
        private fun paintLink() = SwingUtilities.invokeLater {
            val m = mood // 상태 불일치 방지를 위해 로컬 스냅샷을 1회만 참조합니다
            link.text = m.glyph
            link.foreground = m.colour
            link.toolTipText = m.why + (handWhy?.let { " · $it" } ?: "")
            // 인사는 이 상태를 글로 적고 있다. 글리프만 갈고 판을 안 다시 그리면 「연결 중…」이
            // 붙은 뒤에도 남는다 — 안심시키려고 세운 줄이 거짓말이 되는 자리다.
            if (shaper.list().isEmpty()) redrawLog()
            updateComposerHint()
        }

        /**
         * 동사의 **실패만** 적는 한 줄. 성공은 안 적는다 — 보낸 말이 행으로 서는 것 자체가
         * 증거다(같은 사용자 결정). 다음 성공이 지운다.
         */
        private val notice = JBLabel(" ").apply {
            isVisible = false // 사유는 hint 쪽 주석 — 빈 줄이 자리를 먹지 않는다
            foreground = Look.error
            border = JBUI.Borders.empty(2, 12, 0, 12)
        }

        /**
         * 마지막으로 받은 사실의 seq — 재접속의 커서다. 컴팩션이 seq 를 보존하므로 커서는 믿어도
         * 된다(docs/CLIENTS 명문화). 대화가 바뀌면 0 으로 — 옛 커서를 새 대화로 들고 가면 앞을
         * 못 본다. 거절은 데몬이 이벤트보다 먼저 말한다([Transcript.Sink.note]).
         */
        @Volatile private var lastSeq = 0L

        /** 펼쳐 둔 행들. 행 판은 리드로우마다 다시 서므로 상태는 밖에 산다. */
        private val opened = java.util.Collections.synchronizedSet(mutableSetOf<String>())

        /**
         * 다시 그린 뒤 포커스를 돌려줄 행의 열쇠.
         *
         * ⚠ **접으면 그 행이 사라진다.** 뒤집기는 `redrawLog()` 로 전사를 다시 짓고, 그러면 방금 누른
         * 패널은 없어진 컴포넌트가 된다 — 거기에 포커스를 줘 봐야 새로 지어진 행은 못 받는다. 실물에서
         * 그 모양을 봤다(2026-09-20, 2026.1 샌드박스): 누른 뒤 Space·Enter 가 아무 일도 안 하고 포커스
         * 테두리도 안 선다. 그래서 누른 행의 **열쇠**를 들고 있다가 다시 지어진 같은 행에 포커스를
         * 얹는다. 접기는 본문을 안 바꾸므로 그 열쇠는 같은 행을 가리킨다.
         */
        private var wantFocus: String? = null

        /**
         * 기본이 **펼침**인 행에서 사람이 접은 것. [opened] 의 짝이다.
         *
         * 두 집합이 필요한 이유: 기본값은 `RowText.openByDefault`에서 정한다. 한 집합으로 하면
         * 「아직 안 건드린 행」과 「일부러 접은 행」이 같은 얼굴이 되고, 그러면 생각 행은 다시 그릴
         * 때마다 접힌 채로 돌아온다.
         */
        private val closed = java.util.Collections.synchronizedSet(mutableSetOf<String>())

        /**
         * 펼쳐 둔 카운슬(소집 단위, [RowText.councilKey]). 카운슬 한 번은 종합 판정 한 줄로 서고,
         * 그 줄을 누르면 소집·평결 행이 함께 펼쳐진다 — 행 하나가 아니라 소집 하나를 뒤집는다.
         */
        private val councilOpen = java.util.Collections.synchronizedSet(mutableSetOf<String>())
        /** 호출마다 진행 단계 칸 하나 — 다시 그릴 때 같은 칸을 써서 노드가 제자리에서 바뀐다. */
        private val stageViews = HashMap<String, ProgressStages>()

        /** 접힌 카운슬의 소집·평결 행을 뺀 전사. 종합 판정 행과 종합이 없는 카운슬은 늘 남는다. */
        private fun foldCouncils(rows: List<Row>): List<Row> {
            val open = synchronized(councilOpen) { councilOpen.toSet() }
            return RowText.foldCouncils(rows, open)
        }

        /** 이 행의 본문을 지금 보이나. 기본값은 코어가 정하고([RowText.openByDefault]) 사람이 뒤집는다. */
        private fun shows(r: Row): Boolean {
            if (r.closing && r.convene > 0) return RowText.councilKey(r) in councilOpen
            val k = RowText.foldKey(r)
            return if (RowText.openByDefault(r)) k !in closed else k in opened
        }

        /**
         * 이 행의 접힘을 뒤집는다. **뒤집는 자리는 하나다** — 마우스와 키보드 두 경로가 있고, 한쪽만
         * 고치면 생각 행에서 키보드가 아무 일도 안 한다(기본이 펼침인 행은 [closed] 를 보므로 [opened]
         * 에 적는 경로는 화면을 안 바꾼다). 이 트리가 되풀이해 값을 치른 「한 사실, 두 기전」이다.
         */
        private fun flip(r: Row) {
            if (r.closing && r.convene > 0) {
                val c = RowText.councilKey(r)
                wantFocus = RowText.foldKey(r)
                if (!councilOpen.remove(c)) councilOpen.add(c)
                redrawLog()
                return
            }
            val k = RowText.foldKey(r)
            // 다시 그린 뒤 이 행으로 포커스가 돌아와야 키보드로 연달아 접고 펼 수 있다.
            wantFocus = k
            if (RowText.openByDefault(r)) {
                if (!closed.remove(k)) closed.add(k)
            } else {
                if (!opened.remove(k)) opened.add(k)
            }
            redrawLog()
        }

        /**
         * 그릴 일이 밀려 있는가. 워커가 프레임 백 개를 밀어도 EDT 에는 스냅샷 한 번이다.
         *
         * **`init` 보다 위에 선다.** 코틀린은 선언 순서대로 초기화하고, `init` 의 못-붙음 보고가
         * [append]→[redrawLog] 로 이 값을 두드린다 — 아래 있던 동안 그 첫 보고가 NPE 로 죽어
         * **툴윈도 내용이 통째로 안 만들어졌다**(샌드박스 실측: 입력칸까지 같이 사라진다).
         */
        private val dirty = java.util.concurrent.atomic.AtomicBoolean(false)


        /**
         * 어느 턴이 무엇을 건드렸나. 전사에서 같이 쌓는다 — 두 번째 스트림을 열지 않는다.
         *
         * 이 창이 사는 동안만 안다. 데몬이 재생해 준 만큼이 전부이고, 그전 것은 모른다 —
         * 모르는 것을 아는 척하지 않는 것이 §5-5 의 규칙이다.
         */
        val authors = Authorship()

        private var following: java.io.Closeable? = null

        /** 창이 닫히는 중인가. 서면 재접속이 멈춘다 — 닫은 창이 스스로 되살아나면 안 된다. */
        private val closing = java.util.concurrent.atomic.AtomicBoolean(false)
        private val reconnect = TranscriptReconnect(
            execute = { ApplicationManager.getApplication().executeOnPooledThread(it) },
            attach = {
                if (closing.get()) false else {
                    mood(Look.faint, "↻", MagiBundle.msg("chat.link.connecting"), Phase.Connecting)
                    follow() == Attach.Ok
                }
            },
            recovered = { if (!closing.get()) { refresh(); askRecovery() } },
        )


        /**
         * 손. 창이 서면 같이 서고, 창이 살아 있는 동안만 산다.
         *
         * **창에 매단 이유**가 있다. 손은 IDE 의 편집기를 움직이는데, 편집기가 없는 IDE(웰컴 화면)
         * 에서 서 있으면 데몬은 붙었다고 믿고 에이전트는 매번 거절을 받는다. 창이 있다는 것이
         * 곧 프로젝트가 열려 있다는 것이라 그 자리에 맨다.
         */
        private val handRegistration = dev.sayaya.magi.ide.usecase.HandRegistration()

        /**
         * 전사를 화면으로 옮기는 자리. **연결에 안 매인다** — 다시 붙을 때마다 새로 만들면
         * 같은 규칙이 매번 다시 쓰이고, 그중 한 벌만 고치는 날이 온다.
         */
        // `internal` 인 이유는 **헤드리스 시험이 들어오는 입구**다. 이 판의 글자는 사람이 IDE 를
        // 띄워 봐야만 확인되던 것이고(그래서 「그리는 코드가 있나」를 소스로 재고 있었다), 여기로
        // 들어오면 진짜 IntelliJ 위에서 **판에 선 글자**를 물을 수 있다. 바깥 모듈은 못 본다.
        internal val sink = object : Transcript.Sink {
                /**
                 * 붙었다. [ended] 가 말을 하므로 이쪽도 한다 — 다만 문장 행이 아니라 **점**이다
                 * (혼잣말이 대화 사이에 끼는 것이 읽기를 끊는다는 사용자 실측).
                 *
                 * 비움은 여기 없다. 커서([lastSeq])가 서면서 재생이 증분이 됐고, 「전량이
                 * 온다(=비워야 한다)」를 아는 것은 since==null 을 판정하는 [follow] 뿐이다 —
                 * 여기서 비우면 증분 재접속이 이미 그린 대화를 지운다(`SourceTextTest` 가
                 * began 의 비움을 금지로 붙든다).
                 */
                override fun began() {
                    // 비움은 여기가 아니라 [follow] 다 — 커서가 있으면 재생이 증분이라 비울 것이
                    // 없고, 그 판정(since==null)을 아는 것은 follow 뿐이다. 문장 행 대신 점.
                    everBegan = true
                    refreshRecall()
                    mood(Look.success, "●", MagiBundle.msg("chat.link.connected"))
                }

                /**
                 * **재생이 끝났다.** 빈 판이 이 사실을 가장 필요로 한다 — 그 자리에서 「아직 안 온
                 * 대화」와 「정말 빈 대화」가 같은 그림이었다(빈 판은 [mood] 의 사유를 그대로 그린다).
                 *
                 * ⚠ **기본 상태를 바꾸지 않는다.** [began] 은 그대로 「연결됨」이라 말하고, 이 신호는
                 * 그 위에 더 강한 말을 얹는다. 구형 데몬은 이 표를 안 보내므로, 기본을 「불러오는 중」
                 * 으로 돌려 놓으면 그런 데몬에 붙은 창이 **영원히 불러오는 중**이 된다 — 고친 것이
                 * 아니라 새 결함이다.
                 */
                override fun caughtUp() {
                    // 다시 그리기는 여기 없다 — [paintLink] 가 이미 「판이 비었으면 다시 그린다」를
                    // 하고 그 사유도 거기 적혀 있다. 한동안 이 줄이 여기 있었는데, 헤드리스 시험에
                    // 대고 변이를 돌리니 **지워도 아무도 안 울었다**: 아무 일도 안 하는 줄이었다.
                    // 같은 일을 두 자리에서 하면 한쪽만 고치는 날이 온다.
                    mood(Look.success, "●", MagiBundle.msg("chat.link.live"))
                    finishReplay()
                }

                override fun frame(e: LogEvent) {
                    // 죽어 가는 스트림의 마지막 프레임 가드(리뷰): close 의 stopped 는 다음
                    // 콜백에서야 검사되므로, 갈아탄 직후 옛 세션 프레임 하나가 착지할 수 있다 —
                    // 갓 비운 판에 옛 행이 서고 lastSeq 가 옛 seq 로 오염되면 다음 재접속이
                    // 그 사이를 조용히 건너뛴다.
                    if (e.session.isNotBlank() && e.session != followedSid) return
                    if (replaying && !expectsReplayMarker) lastReplayFrame = System.nanoTime()
                    if (e.type == "tool.progress") {
                        val data = e.data as? kotlinx.serialization.json.JsonObject
                        val until = (data?.get("retryUntil") as? kotlinx.serialization.json.JsonPrimitive)?.content?.toLongOrNull()
                        if (until != null) retryNotice = RetryNotice(until,
                            (data["retryAttempt"] as? kotlinx.serialization.json.JsonPrimitive)?.content ?: "1",
                            (data["retryKind"] as? kotlinx.serialization.json.JsonPrimitive)?.content?.takeIf { it in setOf("network", "rate_limit", "busy") } ?: "busy")
                    } else if (e.type in setOf("part.delta", "part.appended", "turn.finished", "prompt.submitted")) retryNotice = null

                    // 대화가 옮겨 갔다(우측 판의 갈아타기·새 대화, 혹은 다른 화면에서). 이 스트림은
                    // 옛 대화의 것이라 여기 남으면 화면과 컨트롤이 서로 다른 대화를 믿는다 — 끊고
                    // 새 공표를 따라 다시 붙는다. close 가 ByUs 로 접히므로 재접속은 직접 건다.
                    if (e.type == "session.moved") {
                        // **먼저 적고 나서 움직인다.** 여기서 곧장 돌아가면 셰이퍼가 이 사실을 못 보고,
                        // 못 따라가는 자리(고정 탭·나중에 다시 연 대화)에서는 전사가 아무 말 없이
                        // 끝난다 — 데몬이 죽은 것과 구별되지 않는 그 읽기다.
                        if (shaper.feed(e) && !replaying) redrawLog()
                        // 고정 탭은 안 움직인다 — 이 탭의 존재 이유가 「그 대화를 계속 보기」다.
                        if (pinned != null) return
                        // 낡음 가드(리뷰 실측): 이 사실은 재생마다 온다. 공표된 현재가 지금 따르는
                        // 대화와 같으면 움직일 일이 없다 — 없으면 끊고-붙기 무한 루프다(`to` 비교로는
                        // 못 막는다: 낡은 사실의 to 는 영원히 현재와 다르다).
                        ApplicationManager.getApplication().executeOnPooledThread {
                            if (closing.get()) return@executeOnPooledThread // 닫힌 창을 되살리지 않는다
                            val now = socket()?.let { p -> runCatching { Published.of(p)?.session }.getOrNull() }
                            if (now != null && now != followedSid && follow() != Attach.Ok) reattach()
                        }
                        return
                    }
                    // 화면 초기화는 이벤트 수신부가 아닌 [began] 콜백에서 수행합니다.
                    // 스트리밍 델타(part.delta)와 사실(part.appended) 이벤트 처리:
                    // 재생(Replay) 시에는 영속화된 fact 이벤트만 전달되므로, 실시간 스트림과 재생 스트림이 동일한 대화 전사를 그리도록 정합성을 맞춥니다(사유: `Transcript.echoesFact`).
                    // 스트리밍 델타(`part.delta`)는 새 행을 추가하지 않고 동일 행의 초안을 갱신합니다(설계 문서 §8 타자기 방식).
                    // 토큰마다 전체 뷰를 다시 그리는 부하를 방지하기 위해 초안 갱신은 120ms 디바운스(`redrawSoon`)로 배치 처리합니다.
                    if (e.type == "part.delta") {
                        if (shaper.feed(e) && !replaying) redrawSoon()
                    } else if (!Transcript.echoesFact(e) && shaper.feed(e) && !replaying) redrawLog()
                    // 재생 중의 접기 줄에는 지금 구성을 붙이지 않는다 - 그때의 구성이 아니다.
                    if (replaying) foldAsked = shaper.foldMarks else askFoldContext()
                    // 턴이 끝나거나 사람이 호출을 판정하면 복구 상태가 바뀔 수 있다. 재생 중에는 묻지 않는다 - 끝에서 한 번 묻는다.
                    if (!replaying && (e.type == "turn.finished" || e.type == "tool.resolved")) askRecovery()
                    if (!replaying) refreshDisk() // 컴패니언이 수정한 디스크 변경사항을 IDE VFS에 동기화(사유: Rows.drainDisk)
                    if (e.seq > lastSeq) lastSeq = e.seq // 영속 사실 이벤트만 커서로 추적(과도기 전이 이벤트는 seq == 0)
                    authors.feed(e)
                    // 프롬프트 및 승인 상태 갱신 신호 처리:
                    // 질문 요청(`*.requested`)은 과도기적 전이 이벤트이므로 로그에 영속화되지 않습니다.
                    // 이 신호를 수신할 때 프롬프트를 갱신하지 않으면 창 오픈 후 유입된 질문의 승인 버튼이 생성되지 않습니다(사유: `Transcript.movesPrompt`).
                    //
                    // **이벤트 페이로드(`e`)를 직접 뷰에 투영하지 않습니다.**
                    // `permission.decided`와 같은 영속 사실 이벤트는 재생(Replay) 시에도 재수신됩니다.
                    // 이벤트를 갱신 트리거 신호로만 사용하고 실제 표시 데이터는 데몬에 새로 질의(refresh)하여, 재생 시 과거 질문이 최신 질문으로 잘못 렌더링되는 문제를 방지합니다.
                    if ((!replaying || e.seq == 0L) && Transcript.movesPrompt(e)) refresh()
                }
                // 데몬 측의 커서 재동기화 통보(이벤트 스트림보다 먼저 전달되는 사전 알림):
                // 이미 렌더링된 내용을 초기화해야 하므로 명시적으로 처리합니다. 무시할 경우 UI에 불일치한 상태가 잔류하게 됩니다.
                override fun note(why: String) {
                    // 데몬이 클라이언트의 커서(lastSeq)를 신뢰할 수 없을 때 발생하는 통보입니다.
                    // 계약에 따라 기존 렌더링 버퍼를 클리어하고 전체 로그를 재생받는 상태로 전환합니다.
                    // If the daemon could not read its log head it explicitly omits the marker.
                    if (why.contains("cannot say where the replay stops")) expectsReplayMarker = false
                    beginReplay()
                    lastSeq = 0
                    authors.forget()
                    shaper.clear()
                        // ↻ 글리프는 '재연결 중' 상태를 의미하므로, 소켓은 연결되어 있으나 커서만 거절된 현재 상태에서는
                    // 연결 상태(●)에 경고 색상(Look.warn)과 사유를 표기하여 의미적 정확성을 유지합니다(코드 리뷰 지적 사항 반영).
                    mood(Look.warn, "●", why, Phase.Connected)
                    redrawLog()
                }
                /**
                 * 스트림 종료 원인별 분기 처리.
                 * 클라이언트가 의도적으로 종료한 경우(ByUs)를 제외하고, 데몬 측 종료나 연결 끊김 시에는
                 * 자동 재연결(`reattach()`)을 수행하여 프롬프트 신호 및 승인 버튼이 비활성화되는 현상을 방지합니다.
                 */
                override fun ended(end: End) = when (end) {
                    End.ByUs -> mood(Look.muted, "◌", MagiBundle.msg("chat.link.closed"), Phase.Disconnected)
                    // 도구 어댑터(Hand) 상태 정리(코드 리뷰 지적 사항):
                    // 스트림이 끊어지면 데몬에 등록되었던 어댑터 정보도 무효화되므로 툴팁 정보를 초기화합니다.
                    End.ByDaemon -> { handSaid(null); mood(Look.warn, "↻", MagiBundle.msg("chat.link.lost"), Phase.Connecting); reattach() }
                    is End.Broken -> { handSaid(null); mood(Look.error, "✕", MagiBundle.msg("chat.link.broken", end.why), Phase.Disconnected); reattach() }
                }
            }

        /** 대기 프롬프트 및 승인 요청 패널. 요청이 없을 때는 숨김 처리하여 불필요한 빈 여백을 제거합니다(사용자 실측 피드백 반영). */
        private val head: JBPanel<JBPanel<*>>

        /**
         * 첨부 참조 목록 — 파일 본문이 아닌 참조 정보(경로 + 라인 범위)입니다.
         * 본문 발췌 및 영속화는 코어 데몬이 담당하므로(`docs/CLIENTS.ko.md` §2), 클라이언트 UI는 칩(Chip) 형태의 라벨만 표시합니다.
         */
        private val refs = java.util.Collections.synchronizedList(mutableListOf<FileRef>())
        /** Mermaid nodes selected in an answer — names only, carried by the next message like [refs]. */
        private val nodes = java.util.Collections.synchronizedList(mutableListOf<String>())
        // The same gap between chips as between rows of chips (it was 6 across, 2 down).
        /** The input row; its top space gives way to the chip row's own 6px gap when chips stand above it. */
        private var writingRow: javax.swing.JComponent? = null
        private val chips = JBPanel<JBPanel<*>>(FlowLayout(FlowLayout.LEFT, 6, 6)).apply {
            // The row of chips lines up with the input below (12px left, 8px right): FlowLayout adds its
            // 6px gap before the first chip, so the panel gives the rest. Without it the chips stood 6px
            // further left than the input.
            // Right: the row ends where the send button ends (8px panel border + the 8px gap after the button).
            border = JBUI.Borders.empty(0, 6, 0, 10)
            isOpaque = false
            isVisible = false
        }

        /**
         * 에디터 인텐션(Alt+Enter) 등에서 입력창에 초기 프롬프트를 주입합니다.
         * 사용자 작성 내용 유실을 방지하기 위해 입력창이 비어 있을 때만 주입하며 커서를 맨 끝으로 배치합니다.
         */
        fun prefill(text: String) = SwingUtilities.invokeLater {
            if (input.text.isBlank()) {
                input.text = text
                input.caretPosition = input.text.length
            }
            input.requestFocusInWindow()
        }

        /** 첨부 하나를 세운다 — 에디터·프로젝트 뷰 액션이 부른다. 같은 참조는 두 번 안 선다. */
        fun attach(ref: FileRef) = SwingUtilities.invokeLater {
            if (refs.contains(ref)) return@invokeLater
            refs.add(ref)
            drawChips()
        }

        /** The daemon's palette, for diagrams in answers. */
        fun useTheme(theme: dev.sayaya.magi.ide.model.Theme?) = richAnswers.useTheme(theme)

        /** A diagram node selected in an answer becomes a chip; the same node stands once. */
        fun attachNode(label: String) = SwingUtilities.invokeLater {
            val name = label.trim()
            if (name.isEmpty() || nodes.contains(name)) return@invokeLater
            nodes.add(name)
            drawChips()
            input.requestFocusInWindow()
        }

        /**
         * A composer chip with the same space on all four sides. The IDE button border added its own
         * room to the margin (measured 3 above, 5 below, 26 beside the label); the chip takes the
         * answer bubble's 1px rounded edge (3px insets) plus 3px inside, 6px each way.
         */
        private fun chip(text: String) = JButton(text).apply {
            border = javax.swing.BorderFactory.createCompoundBorder(Look.BubbleBorder(Look.bubbleEdge(Look.primary)), JBUI.Borders.empty(3))
            margin = java.awt.Insets(0, 0, 0, 0)
            isContentAreaFilled = false
            isOpaque = false
        }

        private fun drawChips() {
            chips.removeAll()
            val snap = synchronized(refs) { refs.toList() }
            val picked = synchronized(nodes) { nodes.toList() }
            chips.isVisible = snap.isNotEmpty() || picked.isNotEmpty()
            // Under chips the input stands 6px below them, the same as between chips (it was 6 + 8).
            writingRow?.border = JBUI.Borders.empty(if (chips.isVisible) 0 else 8, 12, 0, 8)
            snap.forEach { ref ->
                val label = ref.path.substringAfterLast('/') + (ref.lines?.let { ":$it" } ?: "")
                chips.add(chip("$label ✕").apply {
                    // 경로와 **언제 나가는지** 둘 다 — 칩은 「지금 보낸 것」이 아니라 「다음
                    // 메시지에 실릴 것」이라, 그 사실이 어디에도 안 적혀 있었다.
                    toolTipText = ref.path + " — " + MagiBundle.msg("chat.attach.tip")
                    addActionListener { refs.remove(ref); drawChips() }
                })
            }
            picked.forEach { name ->
                chips.add(chip("\u25C7 $name \u2715").apply {
                    putClientProperty("node", name)
                    toolTipText = MagiBundle.msg("chat.node.tip")
                    addActionListener { nodes.remove(name); drawChips() }
                })
            }
            chips.revalidate(); chips.repaint()
        }

        init {
            head = ReviewSurface.frame(prompt, buttons).apply { isVisible = false }
            richAnswers.onNode = { attachNode(it) }

            val acts = JBPanel<JBPanel<*>>(FlowLayout(FlowLayout.RIGHT, 8, 8)).apply { add(link); add(sendButton) }
            val writing = JBPanel<JBPanel<*>>(BorderLayout()).apply {
                border = JBUI.Borders.empty(8, 12, 0, 8)
                writingRow = this
                add(JBScrollPane(input), BorderLayout.CENTER)
                add(acts, BorderLayout.EAST)
            }
            // 입력줄이 IDE 바닥에 붙어 섰다(2026-10-17 사용자 지적) — 아래 여백을 둔다.
            val bottom = JBPanel<JBPanel<*>>(BorderLayout()).apply { border = JBUI.Borders.emptyBottom(10) }
            bottom.add(JBPanel<JBPanel<*>>(BorderLayout()).apply {
                isOpaque = false
                add(JBPanel<JBPanel<*>>().apply {
                    isOpaque = false
                    layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                    add(project.getService(DelegatedApprovals::class.java).panel(this@View))
                    add(head)
                }, BorderLayout.NORTH)
                add(JBPanel<JBPanel<*>>(BorderLayout()).apply {
                    isOpaque = false
                    add(Look.rule(), BorderLayout.NORTH)
                    add(chips, BorderLayout.CENTER)
                }, BorderLayout.CENTER)
            }, BorderLayout.NORTH)
            bottom.add(writing, BorderLayout.CENTER)
            bottom.add(JBPanel<JBPanel<*>>().apply {
                layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                isOpaque = false
                add(answerBar)
                add(notice)
                add(recovery)
                add(answerRecovery)
                add(hint)
            }, BorderLayout.SOUTH)

            // 치는 동안 제안을 묻는다. 매 글자마다가 아니라 멈추면 — 모델 호출이라 값이 있다.
            //
            // **다시 묻는 것과 지금 답을 거두는 것은 한 사건이다.** 전에는 치면 타이머만 다시 돌고
            // 화면의 제안은 그대로 서 있었다. 그 제안은 **한 글자 전의 앞머리로 만든 것**인데 라벨은
            // `Tab` 이라고 적혀 있으니, 시킨 대로 누르면 지금 안 맞는 글자가 붙는다("git" 의 제안
            // " status" 가 "gith" 뒤에 붙어 "gith status"). 낡은 **답을 안 붙이는** 문지기는 아래
            // `askSuggestion` 에 있었지만 그건 늦게 온 답을 막을 뿐, **이미 화면에 선 제안**은 아무도
            // 안 거뒀다. 물음을 다시 여는 자리에서 같이 거둔다.
            input.document.addDocumentListener(object : javax.swing.event.DocumentListener {
                override fun insertUpdate(e: javax.swing.event.DocumentEvent) = retract()
                override fun removeUpdate(e: javax.swing.event.DocumentEvent) = retract()
                override fun changedUpdate(e: javax.swing.event.DocumentEvent) {}
                private fun retract() {
                    sendDrafts.edited()
                    if (!restoringAnswerDraft) answers.edit(input.text)
                    suggestCoordinator.bumpEpoch()
                    slashPopup?.cancel()
                    dropSuggestion(); debounce.restart()
                    updateComposerHint()
                    // `@` 멘션(SURVEY 채택 ③): 마지막 낱말이 @이름 꼴이면 디바운스가 제안 대신
                    // 파일 찾기로 간다 — 목록은 데몬의 읽기 전용 glob(감옥은 코어 규칙).
                    // 치는 만큼 자란다(1..5줄). 고정 3줄은 빈 대화에서 벽이었고, 무한정 자라면
                    // 입력이 전사를 밀어낸다.
                    val want = input.text.count { ch -> ch == '\n' }.plus(1).coerceIn(1, 5)
                    if (input.rows != want) { input.rows = want; input.revalidate() }
                }
            })
            // 탭으로 받아들인다. 제안이 없으면 탭은 원래 하던 일을 한다.
            input.registerKeyboardAction({ if (!chooseActiveSlash()) acceptSuggestion() },
                javax.swing.KeyStroke.getKeyStroke("TAB"), javax.swing.JComponent.WHEN_FOCUSED)
            input.addInputMethodListener(object : java.awt.event.InputMethodListener {
                override fun inputMethodTextChanged(e: java.awt.event.InputMethodEvent) {
                    val isComposing = e.text?.let { it.endIndex - it.beginIndex > e.committedCharacterCount } ?: false
                    inputGate.onCompositionChanged(isComposing, e.committedCharacterCount)
                }
                override fun caretPositionChanged(e: java.awt.event.InputMethodEvent) {}
            })
            // ↑/↓ 되불러오기 바인딩(recallKey 가 채운다). 실행 중 입력 맵 항목이 caret-up 으로 돌아간 일이 있어
            // (2026-11-28 idea.log bound=caret-up), 키 리스너가 바인딩 단계 전에 확인하고 되돌린다.
            val recallBindings = HashMap<javax.swing.KeyStroke, Pair<String, javax.swing.Action>>()
            input.addKeyListener(object : java.awt.event.KeyAdapter() {
                override fun keyPressed(e: java.awt.event.KeyEvent) {
                    // ↑/↓ 가 입력란에 닿는지(2026-11-24: 되불러오기가 멎었는데 "recall miss" 가 0건이었다 —
                    // IDE 가 키를 먼저 소비하는지, 이 창 안에서 다른 분기로 가는지 가르려고 남긴다).
                    if (e.keyCode == java.awt.event.KeyEvent.VK_UP || e.keyCode == java.awt.event.KeyEvent.VK_DOWN)
                        com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info(
                            "magi: arrow key reached input code=${e.keyCode} consumed=${e.isConsumed} mods=${e.modifiersEx} " +
                                "bound=${input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED).get(javax.swing.KeyStroke.getKeyStrokeForEvent(e))}")
                    recallBindings[javax.swing.KeyStroke.getKeyStrokeForEvent(e)]?.let { (name, action) ->
                        val im = input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED)
                        val key = javax.swing.KeyStroke.getKeyStrokeForEvent(e)
                        if (im.get(key) != name || input.actionMap.get(name) !== action) {
                            com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info(
                                "magi: recall binding lost key=$name was=${im.get(key)}; restoring")
                            im.put(key, name)
                            input.actionMap.put(name, action)
                        }
                    }
                    inputGate.onKeyPressed(e.keyCode == java.awt.event.KeyEvent.VK_ENTER)
                }
                override fun keyReleased(e: java.awt.event.KeyEvent) {
                    inputGate.onKeyReleased(e.keyCode == java.awt.event.KeyEvent.VK_ENTER)
                }
            })
            input.addFocusListener(object : java.awt.event.FocusAdapter() {
                override fun focusLost(e: java.awt.event.FocusEvent) {
                    inputGate.onFocusLost()
                }
            })
            input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED)
                .put(javax.swing.KeyStroke.getKeyStroke("ESCAPE"), "magi.cancelAnswer")
            input.actionMap.put("magi.cancelAnswer", object : javax.swing.AbstractAction() {
                override fun actionPerformed(e: java.awt.event.ActionEvent) {
                    if (slashPopup?.isVisible == true) { slashPopup?.cancel(); return }
                    if (inputGate.canCancel()) cancelAnswer()
                }
            })
            // Enter 는 보낸다 — 웹도 터미널도 그렇다. 줄바꿈은 Shift+Enter 로 남긴다.
            // registerKeyboardAction 이 아니라 inputMap 인 이유: JTextArea 의 insert-break 가
            // ENTER 에 앉아 있어서, 그 자리를 바꿔 앉혀야 눌림과 줄바꿈이 같이 안 난다.
            input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED)
                .put(javax.swing.KeyStroke.getKeyStroke("ENTER"), "magi.send")
            input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED)
                .put(javax.swing.KeyStroke.getKeyStroke("shift ENTER"), "insert-break")
            input.actionMap.put("magi.send", object : javax.swing.AbstractAction() {
                override fun actionPerformed(e: java.awt.event.ActionEvent) {
                    if (!inputGate.canSendOnEnter() || chooseActiveSlash()) return
                    say()
                }
            })
            // ↑/↓ — 전에 친 입력([recall]). 캐럿이 첫 줄에서 ↑, 마지막 줄에서 ↓ 일 때만 되불러오고,
            // 여러 줄 입력 안에서는 원래대로 캐럿이 움직인다. 되불러올 것이 없으면 원래 동작에 넘긴다.
            fun recallKey(stroke: String, name: String, older: Boolean) {
                val im = input.getInputMap(javax.swing.JComponent.WHEN_FOCUSED)
                val key = javax.swing.KeyStroke.getKeyStroke(stroke)
                val fallback = im.get(key)?.let { input.actionMap.get(it) }
                im.put(key, name)
                val action = object : javax.swing.AbstractAction() {
                    override fun actionPerformed(e: java.awt.event.ActionEvent) {
                        val list = slashList
                        if (slashPopup?.isVisible == true && list != null && list.model.size > 0) {
                            com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info("magi: arrow moved the slash palette key=$name")
                            val size = list.model.size
                            list.selectedIndex = Math.floorMod(list.selectedIndex + if (older) -1 else 1, size)
                            list.ensureIndexIsVisible(list.selectedIndex)
                            return
                        }
                        val line = runCatching { input.getLineOfOffset(input.caretPosition) }.getOrDefault(0)
                        val edge = recall.isRecalled(input.text) || if (older) line == 0 else line == input.lineCount - 1
                        val got = when {
                            !edge -> null
                            older -> recall.older(input.text)
                            else -> recall.newer()
                        }
                        if (got == null) {
                            // 되불러오지 못한 ↑/↓ 만 남긴다 — "가끔 안 된다"를 다음 재현에서 가르려고(2026-11-19).
                            com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info(
                                "magi: recall miss key=$name at=${recall.position} size=${recall.size} line=$line " +
                                    "lines=${input.lineCount} edge=$edge recalled=${recall.isRecalled(input.text)} " +
                                    "len=${input.text.length} fallback=${fallback != null}")
                            fallback?.actionPerformed(e); return
                        }
                        input.text = got
                        input.caretPosition = got.length
                    }
                }
                input.actionMap.put(name, action)
                recallBindings[key] = name to action
            }
            recallKey("UP", "magi.recallOlder", older = true)
            recallKey("DOWN", "magi.recallNewer", older = false)
            refreshRecall()

            // 대화만 이 판이다. 문제는 출처가 다른 글이라(왼쪽은 전부, 저쪽은 사람이 손댈 것만)
            // 같은 창의 **다른 탭**으로 간다 — 이름은 탭이 단다.
            root.add(planStrip, BorderLayout.NORTH)
            root.add(JBPanel<JBPanel<*>>(BorderLayout()).apply {
                isOpaque = false
                add(javax.swing.JPanel(BorderLayout()).apply {
                    isOpaque = false
                    add(recoveryStrip, BorderLayout.NORTH)
                }, BorderLayout.SOUTH)
                add(scroll, BorderLayout.CENTER)
            }, BorderLayout.CENTER)
            root.add(javax.swing.JPanel(BorderLayout()).apply {
                isOpaque = false
                add(bottom, BorderLayout.CENTER)
            }, BorderLayout.SOUTH)
            runtimeTick.start()
            foldTick.start()
            updateComposerHint()
            // 못 붙으면 **말하고 다시 붙어 본다.** 바로 아래 [offerHand] 는 못 세운 것을
            // 그대로 말하는데 이 줄은 안 했다 — 같은 init 의 두 줄이 실패를 다르게 다뤘다.
            //
            // 안 하면 이렇게 된다. IDE 를 먼저 열고 터미널에서 데몬을 나중에 띄우는 것이
            // **보통의 차례**인데, 그때 `.session` 이 아직 없어 [Published.of] 가 null 을
            // 주고 [follow] 는 false 로 돌아온다. 그 false 를 아무도 안 읽었다: 화면에
            // 한 줄도 안 나가고, [reattach] 는 [ended] 에서만 불리는데 스트림이 선 적이
            // 초기 연결 분기 및 상태 고지:
            // 트랜스크립트 스트림이 연결되지 않았을 때 [ended] 콜백이 수신되지 않아 UI가 멈춘 채 잔류하는 현상을 방지합니다.
            // 빈 전사에 정상 연결된 상태와 아예 연결되지 못한 상태를 구분하기 위해 [Attach] sealed 인터페이스로 구체적 사유를 분류합니다.
            //
            // 분기별 대응 조치:
            // 1. Attach.NoWorkspace: 프로젝트 디렉터리 경로 오류 (프로젝트 설정 확인 필요)
            // 2. Attach.NoSession: 데몬 미기동 상태 (IDE를 먼저 띄우고 데몬을 나중에 띄우는 일반적인 흐름)
            // 3. Attach.Failed: 데몬 프로세스는 존재하나 소켓 통신 오류 발생
            //
            // 컴파일 타임 전수 검사(Exhaustive check)를 보장하기 위해 `else` 절을 사용하지 않고 모든 분기를 명시합니다.
            // 첫 프레임부터 인사가 서 있어야 한다. [paintLink] 가 상태가 **바뀔 때** 다시
            // 그리므로, 아무 상태도 아직 안 바뀐 이 순간을 그것만으로는 못 덮는다 — 붙기를
            // 시도하기 전의 빈 판이 바로 사용자가 불안해한 그 화면이다.
            scroll.viewport.addChangeListener(viewportChanged)
            redrawLog()
            when (val a = follow()) {
                Attach.Ok -> {}
                Attach.NoWorkspace -> lost(MagiBundle.msg("chat.noworkspace"))
                Attach.NoSession -> lost(MagiBundle.msg("chat.nodaemon"))
                is Attach.Failed -> lost(MagiBundle.msg("chat.unreachable", a.why))
            }
            // MCP 도구 어댑터(Hand)는 프로젝트 단위로 1개만 등록합니다.
            // 세션 탭마다 개별 서버를 기동할 경우 루프백 포트 낭비 및 고정 식별자 충돌("jetbrains is already attached")로 거절 알림이 발생합니다(코드 리뷰 반영).
            if (pinned == null) offerHand()
        }

        /**
         * 도구 창 종료 시 등록된 리소스 및 스트림을 해제합니다.
         *
         * 해제 누락 방지 계약:
         * 트랜스크립트 스트림 스레드, HandServer 루프백 포트, 데몬 측의 어댑터 등록을 순서대로 정리합니다.
         * 이를 정리하지 않으면 창이 닫힌 후에도 백그라운드 스레드가 유지되고, 데몬이 종료된 IDE 창을 유효한 도구 어댑터로 인식하여
         * 파일 편집 요청을 닫힌 창으로 라우팅하는 문제가 발생합니다.
         *
         * 해제 순서:
         * 1. 로컬 루프백 소켓을 먼저 닫아 인바운드 편집 요청을 즉시 차단합니다.
         * 2. 이후 데몬으로 `detachHand` 요청을 비동기 전송합니다. 소켓 지연 등으로 전송에 실패하더라도 로컬 포트가 이미 닫혀 있으므로 오작동을 방지할 수 있습니다.
         */
        override fun dispose() {
            runtimeTick.stop()
            // 마크다운 브라우저 및 에디터 변경 마커는 메인 패널(pinned == null)의 전유 리소스입니다.
            // 고정 세션 탭이 닫힐 때 메인 패널의 리소스가 함께 해제되는 것을 방지합니다(리뷰 F5).
            //
            // **dispose 시점의 클래스 지연 로딩(Lazy Loading) 방지**:
            // IDE 종료 시점에 dispose가 호출될 때 플러그인 클래스로더가 이미 닫혀 있을 수 있습니다.
            // 런타임에 한 번도 참조되지 않은 클래스에 접근할 경우 NoClassDefFoundError가 발생하여 아래의 핵심 정리 로직이 누락되는 문제가 있었습니다:
            //   SEVERE ObjectTree — NoClassDefFoundError: …/RichAnswer
            //     at MagiToolWindow$View.dispose
            // 이에 따라 각 리소스 해제 호출부를 `runCatching`으로 개별 격리하여 단일 실패가 전체 정리를 중단시키지 않도록 방어합니다.
            if (pinned == null) {
                runCatching { richAnswers.forget() }
                runCatching { EditMarkers.release() }
            }

            // 스트림 닫기 전 closing 플래그를 먼저 설정하여 ended 콜백에서의 자동 재연결 트리거를 차단합니다.
            closing.set(true)
            reconnect.close()
            sendDrafts.close()
            answerTransitions.dispose()
            answers.close()
            slashPopup?.cancel()
            suggestCoordinator.dispose()
            // 메인 패널만 전역 레지스트리와 도구 어댑터를 해제합니다(리뷰 F1·F2):
            // 고정 세션 탭에서 이를 해제하면 메인 패널, 상태 표시줄, 계획 뷰 전체의 도구 어댑터 연결이 파괴됩니다.
            if (pinned == null) runCatching { MagiWindows.remove(project) }
            debounce.stop()
            tail.stop()
            foldTick.stop()
            inputGate.dispose()
            scroll.viewport.removeChangeListener(viewportChanged)
            tailScroll.close()
            replayGrace.stop()
            runCatching { following?.close() }
            following = null
            runCatching { handRegistration.close() }

        }

        /**
         * 도구 어댑터(HandServer)를 기동하고 magi 데몬에 등록합니다.
         *
         * 등록 거절 사유 가시화:
         * 동일 워크스페이스를 여러 IDE 인스턴스로 열 경우 첫 번째 인스턴스만 등록에 성공하고 두 번째는 거절됩니다.
         * 거절 사유를 명시하지 않으면 사용자가 편집 도구 미작동 원인을 파악할 수 없으므로 상태 알림을 명확히 표시합니다(`docs/UI.ko.md` §7 시나리오 5).
         */
        private fun offerHand() {
            val server = runCatching { HandServer.start(Hand(IdeHand(project))) }.getOrNull()
                ?: return report(MagiBundle.msg("hand.noport"))
            if (!handRegistration.install(server)) return
            onDaemon { comp ->
                val headers = mapOf("X-Magi-Hand" to server.token)
                val r = handRegistration.attach(
                    detach = {
                        workspace.onDaemonWithoutChat({ why ->
                            com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).warn(why)
                        }) { owner ->
                            val result = owner.detachHand(server.url, headers)
                            if (!result.ok) com.intellij.openapi.diagnostic.Logger.getInstance(javaClass)
                                .warn("conditional hand cleanup failed: ${result.error}")
                        }
                    },
                    work = { comp.attachHand(server.url, headers) },
                ) ?: return@onDaemon
                if (closing.get()) return@onDaemon
                // 성공 시 별도 알림 없이 인디케이터 툴팁에 표시하며, 거절 시 사유를 사용자에게 보고합니다.
                if (r.ok) {
                    clearNotice()
                    handSaid(MagiBundle.msg("hand.tools", r.tools?.joinToString(", ") ?: MagiBundle.msg("hand.attached")))
                } else report(MagiBundle.msg("hand.failed", r.error ?: MagiBundle.msg("common.noreason")))
            }
        }

        /**
         * 전사에 붙는다. 재생 먼저 그다음 라이브 — 그리고 이제 **커서를 준다**: 마지막 사실의
         * seq([lastSeq])를 since 로 실어 증분만 받는다. 컴팩션이 seq 를 보존하므로 커서는 믿어도
         * 된다(docs/CLIENTS §2). 대화가 바뀌면 0 으로, 거절은 [Transcript.Sink.note] 가 먼저 온다.
         */
        /**
         * 전사에 붙는 시도의 결과. **불리언이 아니다.**
         *
         * 예전엔 셋을 `false` 하나로 접어 돌려줬다. 그러면 화면은 둘 중 하나만 할 수 있다 —
         * 아무 사유도 안 대거나(사람은 왜 안 되는지 모른 채 창을 닫았다 연다), 아니면 「데몬이
         * 없다」고 **지어내거나**. 둘 다 접은 자리가 만든 것이지 화면의 잘못이 아니다.
         *
         * 셋인 이유는 사람이 할 일이 셋이라서다. 붙일 자리가 없는 것은 프로젝트 쪽 문제고,
         * `.session` 이 없는 것은 데몬을 띄우면 되고, 던진 것은 데몬이 있는데 말이 안 통하는
         * 것이다. `End` 의 갈래 셋과 같은 사유다 — **받는 쪽이 할 일이 다르면 갈래다.**
         *
         * `when` 에 `else` 를 안 쓴다. 넷째가 생기면 컴파일러가 울어야 한다 — 안 그러면 새
         * 사유가 옛 문장 뒤에 조용히 숨고, 그건 접어 뒀던 때와 같은 상태다.
         */
        private sealed interface Attach {
            data object Ok : Attach

            /** 붙일 자리가 없다. 작업공간 경로를 못 찾았다 — 데몬 유무와 무관하다. */
            data object NoWorkspace : Attach

            /** 자리는 아는데 `.session` 이 없다. **데몬이 아직 안 떴다** — 가장 흔한 차례다. */
            data object NoSession : Attach

            /** 열다 실패했다. 데몬이 있는데 말이 안 통한다. [Failed.why] 는 던진 것이 한 말 그대로다. */
            data class Failed(val why: String) : Attach
        }

        private fun follow(): Attach = synchronized(followLock) {
            if (closing.get()) return Attach.Failed("transcript is closing")
            // 자물쇠 하나(리뷰 4): 호출자가 init·reattach 백오프·moved 프레임 셋으로 늘었다.
            // 잠그지 않으면 동시 follow 둘이 각자 스트림을 열고 진 쪽이 안 닫힌 채 같은 sink 에
            // 계속 먹인다 — clear 와 재생이 뒤섞여 행이 두 벌 선다.
            val sock = socket() ?: return Attach.NoWorkspace
            val published = runCatching { Published.of(sock) }.getOrNull()
            val sid = pinned ?: published?.session ?: return Attach.NoSession
            following?.let { runCatching { it.close() } }
            // 던진 것을 **그대로** 싣는다. `getOrNull` 로 버리고 여기서 문장을 지으면 「데몬이
            // 이렇게 말했다」 자리에 내가 만든 낱말이 앉는다 — 접어 두던 때와 같은 거짓이고,
            // 사유가 하나뿐이라 더 그럴듯해서 더 나쁘다.
            if (sid != followedSid) {
                retryNotice = null
                val previous = followedSid
                SwingUtilities.invokeLater {
                    previous?.let { readingPositions[it] = ReadingPosition(scroll.verticalScrollBar.value, tailScroll.followingEnd,
                        synchronized(opened) { opened.toSet() }, synchronized(closed) { closed.toSet() }, column.anchor()) }
                    if (readingPositions.size > 50) readingPositions.remove(readingPositions.keys.first())
                    val saved = readingPositions[sid]
                    opened.clear(); closed.clear()
                    saved?.let { opened.addAll(it.opened); closed.addAll(it.closed) }
                    restoreReading = saved
                    column.reset()
                    tailScroll.restore(saved?.top ?: 0, saved?.follow ?: true)
                }
                lastSeq = 0 // 옛 커서를 새 대화로 들고 가면 앞을 못 본다
            }
            val release = published?.version?.removePrefix("v")?.substringBefore('-')?.split('.').orEmpty()
            val major = release.getOrNull(0)?.toIntOrNull() ?: 0
            val minor = release.getOrNull(1)?.toIntOrNull() ?: 0
            expectsReplayMarker = major > 0 || minor >= 42
            val since = lastSeq.takeIf { it > 0 }
            if (since == null) {
                // 전량 재생이 온다 — 두 벌이 안 쌓이게 비우고 받는다. 커서가 서면 증분이라 비울
                // 것이 없고, 이 갈림을 아는 자리는 여기뿐이다(비움이 began 에 있던 사유는 그때의
                // 「커서를 안 보낸다」였다).
                authors.forget()
                shaper.clear()
                beginReplay()
            }
            // 스트림보다 **먼저** 적는다 — 워커의 첫 프레임이 대입보다 빨리 오면 위의 세션
            // 가드가 제 프레임을 남의 것으로 버린다. 실패해도 남는 값은 다음 시도의 lastSeq
            // 리셋 판정을 안 바꾼다(같은 sid 재시도).
            followedSid = sid
            val started = runCatching {
                Transcript({ DaemonClient.connect(sock) }, sid).follow(sink, since)
            }.getOrElse { return Attach.Failed(it.message ?: it.toString()) }
            following = started
            if (closing.get()) {
                started.close()
                following = null
                return Attach.Failed("transcript is closing")
            }
            return Attach.Ok
        }

        /**
         * 못 붙었다고 화면에 한 번 적고 다시 붙어 본다. **되풀이되는 실패는 안 적는다** —
         * 같은 줄을 무한히 쌓으면 사람이 읽던 전사가 밀려난다([reattach] 의 규칙).
         */
        private fun lost(why: String) {
            mood(Look.error, "✕", MagiBundle.msg("chat.link.broken", why), Phase.Disconnected)
            reattach()
        }

        /**
         * 끊긴 전사에 다시 붙는다. **창이 닫혔으면 안 붙는다.**
         *
         * 스트림만 되살리는 것으로는 모자란다. 끊겨 있는 동안 올라온 물음은 이 창이 **못 본
         * 이벤트로 지나갔으므로**, 붙자마자 지금 무엇을 묻고 있는지 다시 물어야 한다. 창을 열 때
         * 한 번 묻는 것과 같은 사유가 재접속마다 있다 — 닿음이 돌아온 것 자체가 사건이다.
         *
         * 물러서며 기다린다(1초에서 30초까지 배로). 데몬이 오래 없으면 30초마다 유닉스 소켓에
         * 한 번 붙어 보는 값이고, 실패는 화면에 안 적는다 — 같은 줄을 무한히 쌓으면 사람이
         * 읽던 전사가 밀려난다.
         */

        private fun reattach() {
            if (!closing.get()) reconnect.request()
        }

        /**
         * 전사를 통째로 다시 그린다. **덧붙이기가 아니라 재생이다** — 셰이퍼의 변이에 재배치가
         * 있어서(재부상, 인라인 답) 붙이기만 하는 판은 순서를 잃는다. 지우는 사건은 없으므로
         * (docs/TRANSCRIPT.ko.md §4) 이 재생은 언제나 같은 것을 더 그릴 뿐이다.
         *
         * 행이 글자가 아니라 **컴포넌트**인 이유: 텍스트 판 하나에 다 밀어 넣던 동안 전사가
         * 여백 없는 로그 덤프로 읽혔다(사용자 실측). 행마다 판을 주면 사이 여백·대기 막대·접힌
         * 인자 펼치기가 전부 스윙의 보통 물건이 된다.
         */
        // 디스크 새로고침의 코얼레스 창(리뷰 F1). `turn.finished` 는 사실이라 재생에도 실린다
        // — 창을 열면 과거 턴 전부가 프레임 단위로 흘러 들어오고, 프레임마다 refresh 를 치면
        // 워크스페이스 통째 훑기가 "bash 있던 턴 수"만큼 돈다. 그래서 드레인은 모으기만 하고,
        // 반 초 뒤 한 번에 민다 — broad 가 섰으면 개별 경로는 생략(통째가 덮는다).
        private val diskPaths = java.util.concurrent.ConcurrentHashMap.newKeySet<String>()
        private val diskBroad = java.util.concurrent.atomic.AtomicBoolean(false)
        private val diskArmed = java.util.concurrent.atomic.AtomicBoolean(false)

        /**
         * 셰이퍼의 디스크 대장([Rows.drainDisk])을 가져다 IDE 의 VFS 를 깨운다 — 데몬(외부
         * 프로세스)이 고친 파일을 에디터가 포커스 전환 없이도 보게. 판정(어느 파일, 언제
         * 통째)은 core 가 했고 여기는 호출만 한다. 실행은 풀드 스레드다(리뷰 F4):
         * refreshAndFindFileByPath 는 캐시에 없는 경로면 **그 스레드에서 동기 IO** 를 하는
         * API 라 EDT 에 올리면 안 되고, markDirtyAndRefresh(async=true)는 스레드 무관이라
         * EDT 를 고를 이유가 없다.
         */
        private fun refreshDisk() {
            val d = shaper.drainDisk()
            if (d.paths.isEmpty() && !d.broad) return
            if (d.broad) diskBroad.set(true) else diskPaths.addAll(d.paths)
            if (!diskArmed.compareAndSet(false, true)) return
            ApplicationManager.getApplication().executeOnPooledThread {
                Thread.sleep(500)
                diskArmed.set(false) // 스냅숏 전에 내린다 — 이후 도착분은 새 플러시를 무장한다
                val broad = diskBroad.getAndSet(false)
                val paths = ArrayList(diskPaths).also { diskPaths.clear() }
                val base = project.basePath ?: return@executeOnPooledThread
                val lfs = com.intellij.openapi.vfs.LocalFileSystem.getInstance()
                if (broad) {
                    lfs.refreshAndFindFileByPath(base)?.let {
                        com.intellij.openapi.vfs.VfsUtil.markDirtyAndRefresh(true, true, false, it)
                    }
                    return@executeOnPooledThread
                }
                for (rel in paths) {
                    // 모델이 보낸 원문이라 윈도우즈 백슬래시가 실릴 수 있다 — VFS 는 '/' 만
                    // 알아듣고, 틀린 구분자는 에러가 아니라 조용한 no-op 이다(리뷰 F5).
                    val slashed = rel.replace('\\', '/')
                    val abs = if (java.nio.file.Paths.get(slashed).isAbsolute) slashed else "$base/$slashed"
                    lfs.refreshAndFindFileByPath(abs)?.let {
                        com.intellij.openapi.vfs.VfsUtil.markDirtyAndRefresh(true, false, false, it)
                    }
                }
            }
        }

        /**
         * 이 대화에서 컴패니언이 만진 파일들 — 우측 판 「변경」 구역의 원천.
         * **전사에 안 붙었으면 null**(모름)이다: 빈 목록으로 답하면 「없다」를 지어낸다.
         */
        fun touchedFiles(): List<String>? =
            if (everBegan) shaper.touchedThisTurn() else null

        /**
         * 렌더 패널의 열쇠. `msgId` 는 non-null 이라 엘비스가 죽은 가드였고(컴파일러가 이미
         * 울었다), 빈 문자열이 오는 이벤트들이 **한 열쇠를 공유해** 한 브라우저가 남의 답을
         * 그릴 자리였다(리뷰 F4).
         */

        /**
         * 흐르는 동안의 다시 그리기 — 120ms 에 한 번으로 묶되 **꼬리를 남긴다.** 그냥 버리면
         * 마지막 120ms 어치 글자는 다음 사실이 「바뀐 것 없음」을 돌려주는 턴에서 영영 안 뜬다
         * (리뷰 F5). 시계는 nanoTime — 벽시계는 뒤로 밀릴 수 있고 그러면 타자기가 언다.
         */
        private val nextDraw = java.util.concurrent.atomic.AtomicLong(0)
        private val tail = javax.swing.Timer(130) { redrawLog() }.apply { isRepeats = false }

        /**
         * 압축 막대. 압축은 스텝 사이의 긴 모델 호출이라 그동안 전사가 그냥 멈춘다 — 밖에서 보면
         * 멈춘 턴과 같다. 코어가 센 값([dev.sayaya.magi.ide.usecase.FoldBar])만 그리고, 조각 수를
         * 모르면 비율을 지어내지 않고 비결정형으로 돈다. 접기가 없으면 숨는다.
         */

        /** 계획 줄을 그린다. 계획이 바뀌거나 펼침이 바뀔 때만 다시 짓는다 — 0.5초 타이머가 부른다. */
        private fun paintPlan() {
            val todos = plan()
            val s = dev.sayaya.magi.ide.usecase.PlanStrip.of(todos)
            if (s == null) {
                if (planStrip.isVisible) { planStrip.isVisible = false; planKey = ""; planStrip.parent?.revalidate() }
                return
            }
            val key = planOpen.toString() + "\u0001" + todos!!.joinToString("\u0001") { it.status + ":" + it.content }
            if (key == planKey && planStrip.isVisible) return
            planKey = key
            val words = if (s.finished) MagiBundle.msg("plan.strip.done", s.total)
                else MagiBundle.msg("plan.strip", s.step, s.total, s.current)
            planHead.text = (if (planOpen) "\u25BE " else "\u25B8 ") + words
            planHead.toolTipText = MagiBundle.msg("plan.strip.tip")
            planList.removeAll()
            todos.forEach { t ->
                val glyph = when (t.status) { "completed" -> "\u2713"; "in_progress" -> "\u25D0"; else -> "\u25CB" }
                planList.add(com.intellij.ui.components.JBLabel("$glyph  ${t.content}").apply {
                    foreground = if (t.status == "completed") Look.faint else Look.body
                    border = JBUI.Borders.empty(1, 0)
                })
            }
            planList.isVisible = planOpen
            planHead.horizontalAlignment = if (planOpen) javax.swing.SwingConstants.LEADING else javax.swing.SwingConstants.CENTER
            planStrip.isVisible = true
            planStrip.revalidate(); planStrip.repaint()
            planStrip.parent?.revalidate()
        }

        /**
         * 지난 멈춤이 따르는 대화에 남긴 것을 데몬 `recovery-state` 문에 묻고 띠를 다시 칠한다. 문을 모르는
         * 낡은 데몬이거나 물을 수 없으면 띠를 내린다 - 모르는 것을 그리지 않는다.
         */
        private fun askRecovery() {
            ApplicationManager.getApplication().executeOnPooledThread {
                if (closing.get()) return@executeOnPooledThread
                val sid = followedSid ?: return@executeOnPooledThread
                val sock = socket() ?: return@executeOnPooledThread
                val got = runCatching { DaemonClient.connect(sock).use { Companion(it, sid).recoveryState() } }.getOrNull()
                val left = got?.takeIf { it.ok }?.recovery
                SwingUtilities.invokeLater { if (sid == followedSid && !closing.get()) paintRecovery(left) }
            }
        }

        /**
         * 판정과 다시 시도. **아무것도 다시 돌리지 않는다** - 데몬이 기록하고 다시 읽은 상태로 띠를 다시 세운다.
         * 보내기([say])와 같은 연결 길을 탄다.
         */
        private fun settleRecovery(onDone: () -> Unit = {}, work: (Companion) -> dev.sayaya.magi.ide.model.Response) {
            val target = followedSid
            if (target.isNullOrBlank() || closing.get()) return
            val connect = sendConnection ?: { sid: String, trouble: (String) -> Unit, w: (Companion) -> Unit ->
                workspace.onDaemon(sid, trouble, w)
            }
            connect(target, { report(it); SwingUtilities.invokeLater { onDone() } }) { comp ->
                val r = work(comp)
                SwingUtilities.invokeLater {
                    onDone()
                    if (target != followedSid || closing.get()) return@invokeLater
                    if (r.ok) paintRecovery(r.recovery) else report(r.error ?: MagiBundle.msg("common.noreason"))
                }
            }
        }

        /** 복구 띠를 그린다. 상태가 같으면 다시 짓지 않는다. EDT 에서 부른다. */
        private fun paintRecovery(left: dev.sayaya.magi.ide.model.RecoveryState?) {
            val s = dev.sayaya.magi.ide.usecase.RecoveryStrip.of(left)
            if (s == null) {
                dismissedRecoveries.remove(followedSid.orEmpty())
                if (recoveryStrip.isVisible) { recoveryStrip.isVisible = false; recoveryKey = ""; recoveryStrip.parent?.revalidate() }
                return
            }
            val key = left?.messageId.orEmpty() + ":" + s.toString()
            val recoverySession = followedSid.orEmpty()
            if (dismissedRecoveries[recoverySession] == key) { recoveryStrip.isVisible = false; return }
            if (key == recoveryKey && recoveryStrip.isVisible) return
            recoveryKey = key
            recoveryCalls.removeAll()
            listOf("recovery.task" to s.task, "recovery.lastCompleted" to s.lastCompleted).forEach { (label, value) ->
                if (value.isNotBlank()) recoveryCalls.add(JBLabel(MagiBundle.msg(label) + ": " + value).apply { toolTipText = Markup.text(value) })
            }
            fun buttons() = javax.swing.JPanel(FlowLayout(FlowLayout.CENTER, JBUI.scale(4), 0)).apply { isOpaque = false; alignmentX = 0f }
            when (s.kind) {
                dev.sayaya.magi.ide.usecase.RecoveryStrip.Kind.Resumable -> {
                    recoveryHead.text = MagiBundle.msg("recovery.resumable")
                    recoveryCalls.add(JBLabel(MagiBundle.msg("recovery.nextStep")))
                    val target = followedSid
                    recoveryCalls.add(buttons().apply {
                        add(javax.swing.JButton(MagiBundle.msg("recovery.resume")).apply {
                            putClientProperty("resume", true)
                            addActionListener {
                                if (target != followedSid || !isEnabled) return@addActionListener
                                isEnabled = false
                                settleRecovery(onDone = { isEnabled = true }) { comp ->
                                    val recoveryReply = comp.recoveryState()
                                    if (target != followedSid || closing.get() || !recoveryReply.ok || recoveryReply.recovery?.kind != "resumable") recoveryReply
                                    else comp.say("continue", turnOpen = false)
                                }
                            }
                        })
                        add(javax.swing.JButton(MagiBundle.msg("recovery.close")).apply {
                            putClientProperty("dismissRecovery", true)
                            addActionListener {
                                if (target != followedSid) return@addActionListener
                                if (dismissedRecoveries.size >= 50) dismissedRecoveries.remove(dismissedRecoveries.keys.first())
                                dismissedRecoveries[recoverySession] = key
                                recoveryStrip.isVisible = false
                                recoveryStrip.parent?.revalidate()
                            }
                        })
                    })
                }
                dev.sayaya.magi.ide.usecase.RecoveryStrip.Kind.NeedsCheck -> {
                    recoveryHead.text = MagiBundle.msg("recovery.needs_check", s.calls.size)
                    s.calls.forEach { c ->
                        val what = c.tool + (if (c.target.isNotEmpty()) " \u00b7 " + c.target else "") +
                            (if (c.deferred) "  " + MagiBundle.msg("recovery.deferred") else "")
                        recoveryCalls.add(JBLabel(what).apply { foreground = Look.body; border = JBUI.Borders.emptyTop(4) })
                        val row = buttons()
                        if (c.details.isNotBlank()) row.add(JButton(MagiBundle.msg("recovery.inspect")).apply {
                            addActionListener {
                                val text = javax.swing.JTextArea(c.details, 12, 60).apply {
                                    isEditable = false; lineWrap = true; wrapStyleWord = true; caretPosition = 0
                                }
                                javax.swing.JOptionPane.showMessageDialog(root, JBScrollPane(text), MagiBundle.msg("recovery.inspect"), javax.swing.JOptionPane.INFORMATION_MESSAGE)
                            }
                        })
                        dev.sayaya.magi.ide.usecase.RecoveryStrip.VERDICTS.forEach { v ->
                            row.add(javax.swing.JButton(MagiBundle.msg("recovery.verdict." + v)).apply {
                                putClientProperty("verdict", v)
                                putClientProperty("call", c.callId)
                                addActionListener { settleRecovery { it.resolveCall(c.callId, v) } }
                            })
                        }
                        recoveryCalls.add(row)
                    }
                    recoveryCalls.add(JBLabel(MagiBundle.msg("recovery.check_tip")).apply { foreground = Look.faint; border = JBUI.Borders.emptyTop(4) })
                }
                dev.sayaya.magi.ide.usecase.RecoveryStrip.Kind.Failed -> {
                    recoveryHead.text = MagiBundle.msg("recovery.failed")
                    if (s.reason.isNotEmpty()) recoveryCalls.add(JBLabel(s.reason).apply { foreground = Look.error })
                    recoveryCalls.add(buttons().apply {
                        add(javax.swing.JButton(MagiBundle.msg("recovery.retry")).apply {
                            putClientProperty("retry", true)
                            addActionListener { settleRecovery { it.retryRecovery() } }
                        })
                    })
                }
            }
            recoveryStrip.isVisible = true
            recoveryStrip.revalidate(); recoveryStrip.repaint()
            recoveryStrip.parent?.revalidate()
        }

        @Volatile private var foldAsked = 0

        /**
         * 접기 줄이나 압축 결과 줄이 서거나 고쳐지면 데몬 `context` 문에 그 순간의 구성을 묻고 그 줄에 붙인다.
         * 스트림의 `context.usage` 는 총량만 실어서, 조각 구성은 문만 답한다(`Rows.Ctx`). 문이 없는 옛 데몬이면 막대 없이 둔다.
         */
        private fun askFoldContext() {
            val mark = shaper.foldMarks
            if (mark == foldAsked) return
            foldAsked = mark
            ApplicationManager.getApplication().executeOnPooledThread {
                if (closing.get()) return@executeOnPooledThread
                val sock = socket() ?: return@executeOnPooledThread
                val got = runCatching { DaemonClient.connect(sock).use { Companion(it, followedSid.orEmpty()).context() } }
                    .getOrNull()?.takeIf { it.ok }?.context?.takeIf { it.window > 0 } ?: return@executeOnPooledThread
                // 그 사이 새 접기가 왔으면 그쪽 물음이 붙인다.
                if (shaper.foldMarks != mark) return@executeOnPooledThread
                val ctx = Rows.Ctx(got.used, got.window, got.used * 100.0 / got.window, got.parts, got.topics, got.compactions)
                if (shaper.pinFoldContext(ctx)) redrawLog()
            }
        }

        /** 접힌 줄 아래의 컨텍스트 구성 - 좌측바와 같은 띠([Look.GaugeBar])와 조각별 범례(색 점과 몫%). 모르면 null. */
        private fun foldGauge(r: Row): javax.swing.JComponent? {
            if (!r.folded) return null
            val gauge = dev.sayaya.magi.ide.usecase.ContextGauge.of(r.ctx ?: return null) ?: return null
            if (gauge.segments.isEmpty()) return null
            val kilo = dev.sayaya.magi.ide.usecase.ContextGauge::kilo
            val total = kilo(gauge.used) + (if (gauge.window > 0) " / " + kilo(gauge.window) else "") +
                " " + MagiBundle.msg("plan.usage.tokens") + (gauge.percent?.let { " \u00b7 $it%" } ?: "")
            val bar = Look.GaugeBar().apply {
                segments = gauge.segments.map { Look.partColor(it.part) to it.fraction }
                toolTipText = total
            }
            val keys = javax.swing.JPanel(FlowLayout(FlowLayout.LEFT, JBUI.scale(8), 0)).apply { isOpaque = false }
            gauge.segments.forEach { seg ->
                keys.add(JBLabel(Look.partName(seg.part) + " " + seg.share + "%", Look.dot(Look.partColor(seg.part)), javax.swing.SwingConstants.LEFT).apply {
                    foreground = Look.faint
                    font = com.intellij.util.ui.JBFont.small()
                    iconTextGap = JBUI.scale(4)
                })
            }
            keys.add(JBLabel(total + " (" + MagiBundle.msg("plan.usage.estimated") + ")").apply {
                foreground = Look.faint
                font = com.intellij.util.ui.JBFont.small()
            })
            return javax.swing.JPanel(BorderLayout(0, JBUI.scale(4))).apply {
                isOpaque = false
                border = JBUI.Borders.empty(4, 14, 2, 8)
                add(bar, BorderLayout.NORTH)
                add(keys, BorderLayout.CENTER)
            }
        }

        private fun paintFold() {
            // 말풍선은 행이다 — 서고 걷히는 일은 코어 [Rows] 가 한다. 여기서는 문구와 막대만 고친다.
            val p = shaper.foldProgress ?: return
            val bar = dev.sayaya.magi.ide.usecase.FoldBar.of(p)
            foldBar.isIndeterminate = bar.fraction == null
            bar.fraction?.let { foldBar.value = (it * 1000).toInt() }
            val words = foldText(bar)
            if (foldLabel.text != words) foldLabel.text = words
        }

        private fun redrawSoon() {
            if (closing.get() || project.isDisposed) return
            val now = System.nanoTime()
            val due = nextDraw.get()
            if (now < due) { SwingUtilities.invokeLater { if (!closing.get() && !project.isDisposed) tail.restart() }; return }
            if (!nextDraw.compareAndSet(due, now + 120_000_000L)) {
                SwingUtilities.invokeLater { if (!closing.get() && !project.isDisposed) tail.restart() }
                return
            }
            redrawLog()
        }

        private fun redrawLog() {
            if (replaying || closing.get() || project.isDisposed) return
            if (!dirty.compareAndSet(false, true)) return
            SwingUtilities.invokeLater {
                dirty.set(false)
                if (replaying || closing.get() || project.isDisposed) return@invokeLater
                // 무거운 렌더는 **최근 답 몇 장**에만. 리스트 앞에서부터 캡을 먹으면 방금 온
                // 답이 부분집합으로 떨어진다(실측) — 살릴 열쇠를 먼저 정하고 행을 짓는다.
                val allRows = foldCouncils(shaper.list())
                fun identity(r: Row): String = if (r.rowId.isNotEmpty()) "${followedSid}:${r.rowId}" else if (r.msgId.isNotBlank() || r.callId.isNotBlank())
                    "${r.msgId}:${r.who}:${r.callId}" else RowText.foldKey(r)
                // Heights and the reading position follow each row, not its number (VirtualTranscript.rekey).
                tailScroll.streaming(shaper.open)
                column.rekey(allRows.map { identity(it) })
                val extent = scroll.viewport.extentSize.height
                val y = if (tailScroll.followingEnd) column.endPosition(allRows.size, extent) else scroll.viewport.viewPosition.y
                val range = column.range(allRows.size, y, extent)
                val focus = java.awt.KeyboardFocusManager.getCurrentKeyboardFocusManager().focusOwner
                fun selected(c: java.awt.Component): Boolean =
                    (c is javax.swing.text.JTextComponent && c.selectionStart != c.selectionEnd) ||
                        (c is java.awt.Container && c.components.any { selected(it) })
                val pinnedIds = paintedRows.filter {
                    (focus != null && SwingUtilities.isDescendingFrom(focus, it.panel)) || selected(it.panel)
                }.map { identity(it.row) }.toSet()
                val attached = (range.toList() + listOfNotNull(column.restorationIndex()) + allRows.indices.filter { identity(allRows[it]) in pinnedIds }).distinct().sorted()
                val rows0 = attached.map { allRows[it] }
                column.attach(attached)
                val previous = paintedRows.associateBy { identity(it.row) }
                // Completed rich renderers belong to this view. Drafts do not reload CEF
                // or evict any completed answer while tokens arrive.
                // A browser outlives the range: leaving it and coming back must not reload the page,
                // lose the measured height, or open a gap where the wheel does nothing.
                fun richIn(of: List<Row>) = of.filter { (it.who == Who.Agent && !it.draft && RichAnswer.needsRich(it.text)) }
                    .map { richRenderKey(it) }
                val shown = column.visible(allRows.size, y, extent)
                val richKeys = if (pinned != null) emptySet() else richRecent.see(
                    richIn(rows0.withIndex().sortedByDescending { (local, _) ->
                        val index = attached[local]
                        val distance = if (index < shown.first) shown.first - index else (index - shown.last).coerceAtLeast(0)
                        val direction = TranscriptCoordinator.of(scroll).direction
                        // see() retains the last entries: near rows ahead of travel get priority.
                        distance * 2 + if ((direction > 0 && index < shown.first) || (direction < 0 && index > shown.last)) 1 else 0
                    }.map { it.value }),
                    (if (shown.isEmpty()) emptyList() else richIn(allRows.subList(shown.first, shown.last + 1))) + richIn(rows0.filter { identity(it) in pinnedIds }),
                )
                if (pinned == null) richAnswers.keepOnly(richKeys.toList())
                // Delayed row sizing changes geometry, not the user's follow intent.
                // Rebuild selection bookkeeping while retaining unchanged row components.
                copying.beginBuild()
                val rows = rows0
                // 빈 전사는 **아무 말도 안 하던 자리**였다. 창을 처음 열면 판이 비고, 지금
                // 붙는 중인지 데몬이 없어 못 붙었는지는 제목표시줄의 수준과 `link` 글리프의
                // 툴팁에만 있었다 — 사용자 실측("뜨는중인지 무슨 문제가 있는지 불안해").
                // 사유는 [mood] 에서 꺼낸다: 글리프와 한 자리라 둘이 어긋날 수가 없다(R6).
                var preservedRows = 0
                val next = rows.map { r ->
                    val old = previous[identity(r)]
                    val open = shows(r)
                    val rich = pinned == null && !r.draft && richRenderKey(r) in richKeys && richAnswers.mayTry(richRenderKey(r))
                    val samePresentation = old != null && old.open == open && old.rich == rich &&
                        old.session == currentSendSession() && old.user == youName
                    val panel = when {
                        samePresentation && old.row == r -> old.panel.also { copying.retain(it, r) { allRows } }
                        samePresentation && old.row.draft && r.draft && r.who == Who.Thinking && !open &&
                            RowText.foldable(old.row) == RowText.foldable(r) && old.row.copy(text = r.text) == r ->
                            old.panel.also { copying.retain(it, r) { allRows } }
                        samePresentation && old.row.draft && r.draft && r.who == Who.Agent &&
                            old.row.copy(text = r.text) == r && old.panel.getClientProperty("magi.draft.body") is StreamingMarkdown -> {
                            (old.panel.getClientProperty("magi.draft.body") as StreamingMarkdown).update(r.text)
                            old.panel.putClientProperty("magi.draft.updates", (old.panel.getClientProperty("magi.draft.updates") as? Int ?: 0) + 1)
                            copying.retain(old.panel, r) { allRows }
                            old.panel
                        }
                        samePresentation && old.row.draft && r.draft &&
                            (r.who == Who.Agent || (r.who == Who.Thinking && open && RowText.foldable(old.row) == RowText.foldable(r))) &&
                            old.row.copy(text = r.text) == r && old.panel.getClientProperty("magi.draft.body") is javax.swing.JTextArea -> {
                            val body = old.panel.getClientProperty("magi.draft.body") as javax.swing.JTextArea
                            val text = r.text + if (r.who == Who.Agent) " ▌" else ""
                            // Preserve the document prefix as well as the component. setText removes
                            // the whole document first, invalidating a long row twice per update.
                            val prefix = old.row.text
                            if (r.text.startsWith(prefix)) {
                                body.replaceRange(text.substring(prefix.length), prefix.length, body.document.length)
                            } else body.text = text
                            old.panel.putClientProperty("magi.draft.updates", (old.panel.getClientProperty("magi.draft.updates") as? Int ?: 0) + 1)
                            copying.retain(old.panel, r) { allRows }
                            old.panel
                        }
                        else -> rowPanel(r).also { copying.install(it, r) { shaper.list() } }
                    }
                    if (old?.panel === panel) preservedRows++
                    if (old?.row?.draft == true && !r.draft && r.who == Who.Agent) {
                        com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info(
                            "magi: stable stream finished updates=${old.panel.getClientProperty("magi.draft.updates") ?: 0} preservedRows=$preservedRows")
                    }
                    // Remember what the row holds, not what was wanted: a row that got no browser is tried again.
                    PaintedRow(r, open, RichAnswer.paintedAsRich(rich, panel), currentSendSession(), youName, panel)
                }
                val components: List<java.awt.Component> = if (rows.isEmpty()) listOf(
                    Look.welcome(MagiBundle.msg("chat.welcome.title"), mood.why, mood.colour, MagiBundle.msg("chat.welcome.hint"))
                ) else next.map { it.panel }
                var structureChanged = false
                // Swapping row components moves focus; its reveal must not move the view (TranscriptViewport.quietly).
                fun arrange() {
                    components.forEachIndexed { index, component ->
                        if (index >= column.componentCount || column.getComponent(index) !== component) {
                            structureChanged = true
                            if (component.parent === column) column.setComponentZOrder(component, index)
                            else {
                                if (index < column.componentCount) column.remove(index)
                                column.add(component, index)
                            }
                        }
                    }
                    while (column.componentCount > components.size) {
                        structureChanged = true
                        column.remove(column.componentCount - 1)
                    }
                    paintedRows = next
                    column.doLayout()
                    column.revalidate()
                }
                (scroll.viewport as? TranscriptViewport)?.quietly { arrange() } ?: arrange()
                // Text components repaint their changed region. Do not invalidate the whole
                // transcript on each token or viewport notification (including native browsers).
                if (structureChanged) column.repaint()
                // Only an answer still arriving pulls the view to the end (TailScroll.streaming).
                tailScroll.streaming(shaper.open)
                tailScroll.contentChanged()
            }
        }

        /**
         * 단일 행 렌더링.
         * 텍스트 구성 및 데이터 모델링은 셰이퍼([Rows])가 담당하며, 이 뷰 컴포넌트는 레이아웃과 스타일링만 수행합니다(`docs/TRANSCRIPT.ko.md` §0 단일 책임 원칙).
         */
        private fun renderRow(r: Row): JBPanel<JBPanel<*>> = rowPanel(r)

        private fun rowPanel(r: Row): JBPanel<JBPanel<*>> {
            if (r.who == Who.System && r.callId == "compact") return JBPanel<JBPanel<*>>(BorderLayout()).apply {
                isOpaque = false
                border = Look.row()
                add(foldBubble, BorderLayout.CENTER)
                paintFold()
            }
            val surface = when (r.who) {
                Who.User -> Look.primary
                Who.Agent -> Look.accent
                Who.System -> Look.muted
                else -> null
            }
            val p = object : JBPanel<JBPanel<*>>(BorderLayout(0, 2)) {
                override fun paintComponent(g: java.awt.Graphics) {
                    super.paintComponent(g)
                    if (surface != null) {
                        val canvas = g.create() as java.awt.Graphics2D
                        try {
                            canvas.setRenderingHint(java.awt.RenderingHints.KEY_ANTIALIASING, java.awt.RenderingHints.VALUE_ANTIALIAS_ON)
                            canvas.color = Look.bubbleFill(surface)
                            canvas.fillRoundRect(2, 2, width - 5, height - 5, Look.BUBBLE_ARC, Look.BUBBLE_ARC)
                            canvas.color = Look.bubbleEdge(surface)
                            canvas.drawRoundRect(2, 2, width - 5, height - 5, Look.BUBBLE_ARC, Look.BUBBLE_ARC)
                        } finally { canvas.dispose() }
                    }
                }
            }
            p.border = when {
                r.who == Who.Tool && r.pending -> Look.pendingToolRow()
                r.who == Who.Tool -> Look.toolRow()
                r.pending -> Look.pendingRow()
                else -> Look.row()
            }
            p.isOpaque = false
            p.putClientProperty("magi.message.surface", surface)
            // 개별 말풍선 텍스트 복사 버튼:
            // 시각적 스타일(발화자, 실행 상태 등)은 `RowText.plain`을 통해 표준 텍스트 서식으로 직렬화하여 클립보드에 전달합니다.
            val actions = javax.swing.JPanel(java.awt.FlowLayout(java.awt.FlowLayout.RIGHT, 2, 0)).apply { isOpaque = false }
            val sourceSession = currentSendSession()
            if (sourceSession != null && r.outputText != null && r.outputSeq != null) {
                // 아이콘 단추 — 복사 아이콘 옆에 같은 크기로 선다. 글자 단추였을 때는 행에서 가장 큰
                // 것이 이 단추였고, 행마다 반복되어 대화보다 단추가 먼저 읽혔다(실물 화면, 2026-09-26).
                actions.add(JButton(com.intellij.icons.AllIcons.Actions.EditSource).apply {
                    toolTipText = MagiBundle.msg("chat.output.open")
                    accessibleContext.accessibleName = MagiBundle.msg("chat.output.open")
                    isBorderPainted = false
                    isContentAreaFilled = false
                    isFocusPainted = false
                    margin = JBUI.emptyInsets()
                    border = JBUI.Borders.empty(2)
                    val iconSize = java.awt.Dimension(icon.iconWidth + JBUI.scale(4), icon.iconHeight + JBUI.scale(4))
                    preferredSize = iconSize
                    minimumSize = iconSize
                    maximumSize = iconSize
                    iconTextGap = 0
                    putClientProperty("magi.action", true)
                    cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                    addActionListener { openOutput(r, sourceSession) }
                })
            }
            // 이 호출이 돌린 자식으로 가는 길 — 서브에이전트 목록은 도는 동안만 그 아이를 보여 준다.
            // 목록의 아이를 누른 것과 같은 곳(그 세션의 고정 탭)으로 간다.
            r.children?.firstOrNull()?.let { kid ->
                actions.add(JButton(com.intellij.icons.AllIcons.Actions.Forward).apply {
                    toolTipText = MagiBundle.msg("chat.child.open")
                    accessibleContext.accessibleName = MagiBundle.msg("chat.child.open")
                    isBorderPainted = false
                    isContentAreaFilled = false
                    isFocusPainted = false
                    margin = JBUI.emptyInsets()
                    border = JBUI.Borders.empty(2)
                    val iconSize = java.awt.Dimension(icon.iconWidth + JBUI.scale(4), icon.iconHeight + JBUI.scale(4))
                    preferredSize = iconSize
                    minimumSize = iconSize
                    maximumSize = iconSize
                    iconTextGap = 0
                    putClientProperty("magi.action", true)
                    putClientProperty("magi.child", kid)
                    cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                    addActionListener { MagiTabs.open(project, kid, "⛐" + kid.takeLast(6)) }
                })
            }
            actions.add(Look.copyButton(MagiBundle.msg("chat.copy.one")) { copying.copyOne(copying.current(p, r)) })
            // 헤더가 시각을 싣는 행(도구·말·카운슬)은 아이콘도 헤더에 싣는다 — [아이콘] [시각] 한 줄.
            // 헤더가 없는 행(생각 등)만 본문 옆에 세운다.
            var headTookActions = false
            fun headActions(): javax.swing.JComponent { headTookActions = true; return actions }
            when (r.who) {
                Who.User, Who.Agent -> {
                    val marks = buildList {
                        if (r.queued) add(MagiBundle.msg("chat.mark.queued") to Look.faint)
                        if (r.abandoned) add(MagiBundle.msg("chat.mark.dropped") to Look.muted)
                        if (r.pending) add(MagiBundle.msg("chat.mark.working") to Look.faint)
                    }
                    // 사용자 표시명 결정:
                    // SSO 플러그인 등이 `magi.set_user_label`로 등록한 값이 데몬 `status` 응답에 존재하면 우선 사용하고, 없으면 기본 라벨을 적용합니다.
                    val name = if (r.who == Who.User) (youName ?: MagiBundle.msg("chat.who.you"))
                    else MagiBundle.msg("chat.who.magi")
                    val hue = if (r.who == Who.User) Look.primary else Look.accent
                    p.add(Look.rowHead(name, hue, marks, RowText.clock(r.at), headActions()), BorderLayout.NORTH)
                    if (r.who == Who.Agent) {
                        // 에이전트 마크다운 답변 렌더링:
                        // 코드 블록, 테이블, 링크, 다이어그램 등 리치 서식이 필요한 경우에만 IDE 임베디드 브라우저 엔진([RichAnswer])을 활성화하고,
                        // 일반 텍스트는 경량 Swing 컴포넌트로 렌더링하여 프로세스 메모리를 절약합니다.
                        val rich = if (pinned == null && !r.draft && RichAnswer.needsRich(r.text)) {
                            richAnswers.panel(project, r.text, richRenderKey(r), this@View, surface = Look.messageBackground(Look.accent))
                        } else null
                        // Drafts format independently retained blocks without reloading the browser.
                        val body = if (r.draft) StreamingMarkdown(r.text).also {
                            p.putClientProperty("magi.draft.body", it)
                            com.intellij.openapi.diagnostic.Logger.getInstance(javaClass).info("magi: stable stream markdown renderer started")
                        } else rich ?: Look.rich(r.text)
                        p.add(body, BorderLayout.CENTER)
                    } else {
                        p.add(Look.prose(r.text), BorderLayout.CENTER)
                    }
                }
                // Thinking starts collapsed; the stable message key keeps a user's expansion
                // across streaming updates. Closed drafts do not grow the transcript.
                Who.Thinking -> {
                    // 접기 조작이 붙는지는 코어가 정한다(`RowText.foldable`) — 글리프와 실제 토글이
                    // 같은 판정을 지나야, 눌러도 아무 일이 없는 표시가 생기지 않는다.
                    val long = RowText.foldable(r)
                    val open = shows(r)
                    if (open) {
                        // 본문이 있는 생각은 길이와 관계없이 다시 접을 수 있습니다.
                        p.add(Look.aside(MagiBundle.msg("chat.think") + if (long) " ⌃" else ""), BorderLayout.NORTH)
                        p.add(Look.prose(r.text).also {
                            if (r.draft) p.putClientProperty("magi.draft.body", it)
                        }, BorderLayout.CENTER)
                    } else {
                        val head = if (r.draft) "" else r.text.lineSequence().firstOrNull().orEmpty().take(120)
                        p.add(Look.aside(MagiBundle.msg("chat.think") + " $head" + if (long) "  ⌄" else ""), BorderLayout.CENTER)
                    }
                    if (long) foldable(p, r)
                }
                Who.Tool -> {
                    val (glyph, hue) = when {
                        r.ok == null -> "…" to Look.faint
                        r.note -> MagiBundle.msg("chat.mark.readme") to Look.warn
                        r.ok == true -> "✓" to Look.success
                        else -> "✗" to Look.error
                    }
                    val open = shows(r)
                    val canFold = RowText.foldable(r)
                    p.add(Look.toolHead(r.tool.orEmpty(), glyph, hue,
                        when {
                            open -> "⌃"
                            // 인자도 결과도 없는 호출은 펼칠 것이 없다 — 그 행에 ⌄ 를 그리면 눌러도
                            // 아무 일이 없다(`RowText.foldable`).
                            canFold -> RowText.oneLine(r.args.orEmpty(), 100) + "  ⌄"
                            else -> RowText.oneLine(r.args.orEmpty(), 100)
                        }, RowText.clock(r.at), headActions(), running = r.background),
                        BorderLayout.NORTH)
                    if (open) {
                        // 펼침 상태: 도구 호출 인자 및 실행 결과 원문을 모노스페이스 폰트로 표시합니다.
                        val body = JBPanel<JBPanel<*>>().apply {
                            layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                            isOpaque = false
                            r.args?.let { add(Look.code(it)) }
                            r.out?.let { add(Look.code(it, Look.error)) }
                            // 파일 수정 도구 호출의 경우 이전/이후 변경 내역을 IDE Diff 뷰어로 확인할 수 있는 버튼을 제공합니다.
                            RowText.diffSides(r, MagiBundle.msg("row.edit.untitled"))?.let { (path2, old2, new2) ->
                                add(JButton(MagiBundle.msg("chat.diff.view")).apply {
                                    addActionListener {
                                        openToolDiff(path2, old2, new2)
                                    }
                                })
                            }
                        }
                        p.add(body, BorderLayout.CENTER)
                    } else {
                        // 접힘 상태: 에러 발생 시 첫 줄 메시지만 요약 표기합니다.
                        r.out?.let { p.add(Look.code("↳ " + it.lineSequence().firstOrNull().orEmpty(), Look.error),
                            BorderLayout.CENTER) }
                    }
                    // 도구가 알린 진행 단계: 행 아래 한 줄. 호출마다 칸 하나를 지켜, 알림이 오면 바뀐 노드만 고친다.
                    r.stages?.let { st ->
                        val v = stageViews.getOrPut(r.callId) { ProgressStages() }
                        v.update(st)
                        p.add(v, BorderLayout.SOUTH)
                    }
                    if (canFold) foldable(p, r)
                }
                Who.Council -> if (r.opened) {
                    // 카운슬 세션 라운드 개시 헤더: 개별 멤버 판정과 시각적으로 구별되도록 렌더링합니다.
                    val has = RowText.foldable(r)
                    val open = has && shows(r)
                    val head = MagiBundle.msg("chat.council.round", r.round)
                    p.add(Look.rowHead("⚖ $head", Look.body,
                        if (has) listOf((if (open) "⌃" else MagiBundle.msg("chat.council.saw") + "  ⌄") to Look.faint)
                        else emptyList(),
                        RowText.clock(r.at), headActions()), BorderLayout.NORTH)
                    val body = JBPanel<JBPanel<*>>().apply {
                        layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                        isOpaque = false
                        if (r.text.isNotBlank()) add(Look.prose(r.text))
                        r.rule?.takeIf { it.isNotBlank() }?.let { add(Look.aside(it)) }
                        // 증거 자료(Evidence)는 대화 흐름을 가리지 않도록 기본 접힘 처리하며, 펼침 시 모노스페이스로 렌더링합니다.
                        if (open) add(Look.code(r.evidence.orEmpty()))
                    }
                    p.add(body, BorderLayout.CENTER)
                    if (has) foldable(p, r)
                } else if (r.closing && r.convene > 0) {
                    // 카운슬 한 번은 한 줄이다: 받아들였나, 아닌가. 세 위원과 종합의 말은 이 줄을
                    // 눌러야 펼쳐진다(사용자 요청 2026-11-15) — 전사는 대화를 읽는 자리다.
                    val open = shows(r)
                    val accepted = RowText.councilAccepted(r) == true
                    val word = MagiBundle.msg(if (accepted) "chat.council.accepted" else "chat.council.held")
                    p.add(Look.rowHead("⚖ $word", if (accepted) Look.success else Look.warn,
                        listOf((if (open) "⌃" else "⌄") to Look.faint),
                        RowText.clock(r.at), headActions()), BorderLayout.NORTH)
                    if (open) {
                        val body = JBPanel<JBPanel<*>>().apply {
                            layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                            isOpaque = false
                            if (r.text.isNotBlank()) add(Look.prose(r.text))
                            r.why?.takeIf { it.isNotBlank() }?.let { add(Look.aside(it)) }
                        }
                        p.add(body, BorderLayout.CENTER)
                    }
                    foldable(p, r)
                } else {
                    val name = r.member ?: MagiBundle.msg("chat.who.council")
                    // 카운슬 멤버의 평가 관점([lens])을 표시하여 3인의 심의 기준을 구별합니다.
                    val lens = r.lens?.takeIf { it.isNotBlank() }?.let { " [$it]" }.orEmpty()
                    val marks = buildList {
                        // 판정 결과 텍스트는 `RowText.verdict`의 공통 어휘를 사용하며, 접근성을 위해 아이콘과 텍스트를 함께 표기합니다.
                        RowText.verdict(r.decision)?.let { v ->
                            val word = if (v.key.isBlank()) v.word else MagiBundle.msg(v.key)
                            add("${v.icon} $word" to when (r.decision) {
                                "done" -> Look.success; "continue" -> Look.warn; else -> Look.faint
                            })
                        }
                        // 멤버의 의견 미제시 상태는 무응답 마크로 명시합니다.
                        if (r.silent) add(MagiBundle.msg("chat.mark.noanswer") to Look.faint)
                    }
                    p.add(Look.rowHead("⚖ $name$lens", Look.seat(name) ?: Look.body, marks, RowText.clock(r.at), headActions()),
                        BorderLayout.NORTH)
                    val body = JBPanel<JBPanel<*>>().apply {
                        layout = javax.swing.BoxLayout(this, javax.swing.BoxLayout.Y_AXIS)
                        isOpaque = false
                        if (r.text.isNotBlank()) add(Look.prose(r.text))
                        // 심의 판정의 근거 인용(`cite`), 준수 사항(`keep`), 상세 이유(`why`)를 표시합니다:
                        // 증거 없이 승인된 판정과 근거가 명시된 판정을 시각적으로 검증할 수 있도록 지원합니다.
                        r.cite?.takeIf { it.isNotBlank() }?.let {
                            add(Look.aside(MagiBundle.msg("chat.verdict.on", it)))
                        }
                        r.keep?.takeIf { it.isNotBlank() }?.let { add(Look.aside(MagiBundle.msg("chat.verdict.keep", it))) }
                        r.why?.takeIf { it.isNotBlank() }?.let { add(Look.aside(it)) }
                        // 답하기 전에 한 생각. **표가 아니라서** 다른 줄들과 색을 나눈다 —
                        // 파서를 안 거쳐 온 글이라 위의 근거·유지 항목과 같은 무게로 읽히면 안 된다.
                        //
                        // 이것이 가장 필요한 자리는 `silent` 인 표다: 회신이 추론으로만 온 멤버는
                        // 「답이 없었다」한 줄로 그려졌고, 실제로 온 수천 자는 어디에도 없었다.
                        r.thought?.takeIf { it.isNotBlank() }?.let {
                            add(Look.aside(MagiBundle.msg("chat.verdict.thought", it), Look.muted))
                        }
                    }
                    p.add(body, BorderLayout.CENTER)
                }
                Who.System -> p.add(foldGauge(r)?.let { gauge ->
                    javax.swing.JPanel(BorderLayout()).apply {
                        isOpaque = false
                        add(Look.aside(r.text), BorderLayout.NORTH)
                        add(gauge, BorderLayout.CENTER)
                    }
                } ?: Look.aside(r.text), BorderLayout.CENTER)
                // ⚠ **실패는 색으로 말한다.** 예전에는 이것이 `Info` 였고 글자 앞의 ⚠ 하나가 그
                // 몫을 겸했다 — 회색 줄 사이의 회색 줄이라, 문제를 찾아 훑는 사람 눈에 안 걸린다.
                // 무엇인지는 행이 나르고 어떻게 보이는지는 여기가 정한다.
                Who.Error -> p.add(Look.aside(r.text, Look.error), BorderLayout.CENTER)
                // 붙은 그림. 행은 **경로만** 나르므로(글자에 박힌 글리프가 아니라) 그림을 실제로
                // 그리는 것은 이 자리가 할 수 있는 일이고, 아직은 경로를 보여 준다.
                Who.Image -> p.add(Look.aside(r.text, Look.muted), BorderLayout.CENTER)
            }
            if (!headTookActions) p.add(actions, BorderLayout.EAST)
            return p
        }

        /**
         * 패널 접기/펼치기 클릭 이벤트 핸들러를 등록합니다. 상태는 [opened] 세트에 영속화됩니다.
         *
         * Swing 이벤트 전파 처리:
         * JTextArea 등 텍스트 컴포넌트가 마우스 클릭을 소비하므로, 자식 컴포넌트 전체에 재귀적으로 리스너를 바인딩합니다.
         * 마우스 드래그를 통한 텍스트 선택 동작과 충돌하지 않도록 순수 클릭(누른 위치==뗀 위치)만 처리합니다.
         */
        private fun foldable(p: JBPanel<JBPanel<*>>, r: Row) {
            val flip = object : java.awt.event.MouseAdapter() {
                override fun mouseClicked(e: java.awt.event.MouseEvent) {
                    // **누른 행에 포커스를 준다.** 이 줄이 없으면 접기는 키보드로 닿을 수가 없다:
                    // 누르는 것이 포커스를 옮기지 않으면 그 키는 입력줄로 간다. 실물에서 잰 값은
                    // `focusOwner=JTextArea`(행이 아니라 본문)였다.
                    p.requestFocusInWindow()
                    flip(r)
                }
            }
            fun hook(c: java.awt.Component) {
                // 내부 버튼 컴포넌트(예: Diff 보기)는 접기 이벤트 대상에서 제외합니다(리뷰 F1).
                if (c is javax.swing.AbstractButton) return
                c.addMouseListener(flip)
                c.cursor = java.awt.Cursor.getPredefinedCursor(java.awt.Cursor.HAND_CURSOR)
                if (c is java.awt.Container) c.components.forEach { hook(it) }
            }
            hook(p)
            // **키보드로도 닿는다.** 탭으로 행에 포커스를 주고 Space·Enter 로 뒤집는다. 포커스가
            // 선 행은 테두리로 보인다 — 어디 있는지 안 보이는 포커스는 없는 것과 같다.
            p.isFocusable = true
            // 이 자리가 값을 치른 곳이라 계약을 적어 둔다. 실물에서 잰 것(2026-09-20, IU-261.22158.277
            // 샌드박스, 합성 대화)은 셋이다.
            //
            // 1. **누른 행이 포커스를 받아야 한다** — 위 마우스 핸들러가 그 일을 한다.
            // 2. **뒤집으면 그 행이 사라진다** — `flip` 은 `redrawLog()` 로 전사를 다시 짓는다. 그래서
            //    누른 행의 열쇠를 들고 있다가(`wantFocus`) 다시 지어진 같은 행에 포커스를 얹는다.
            //    이것이 없으면 연달아 접고 펴는 것이 한 번에서 끊긴다.
            // 3. **이 단축키는 자식에게도 걸린다** — 판에 걸면 IDE 는 포커스가 그 아래 단추에 있을
            //    때도 후보로 잡는다. 그대로 두면 「차이 보기」 위에서 Space 가 단추를 안 누르고 부모를
            //    접었다. 그래서 `update` 에서 `RowText.foldsOnKey` 로 범위를 좁힌다.
            //
            // ⚠ 키를 자동화로 보낼 때 `cliclick kp:` 는 이 IDE 에 **키를 안 넣는다**(재 보니 AWT 에
            // 이벤트가 하나도 안 온다). 그것으로 재고 「키보드가 안 된다」고 적었던 적이 있다 — 실패한
            // 것은 제품이 아니라 재는 도구였다. 경위는 #201.
            object : com.intellij.openapi.actionSystem.AnAction() {
                override fun getActionUpdateThread() =
                    com.intellij.openapi.actionSystem.ActionUpdateThread.EDT

                override fun update(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                    // 이 키가 이 행을 향한 것인지는 코어가 정한다(`RowText.foldsOnKey`) — 꺼 두면
                    // 그 키는 자식(「차이 보기」 단추)으로 내려간다.
                    e.presentation.isEnabled = RowText.foldsOnKey(
                        java.awt.KeyboardFocusManager.getCurrentKeyboardFocusManager().focusOwner, p,
                    )
                }
                override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) = flip(r)
            }.registerCustomShortcutSet(
                com.intellij.openapi.actionSystem.CustomShortcutSet(
                    com.intellij.openapi.actionSystem.KeyboardShortcut(
                        javax.swing.KeyStroke.getKeyStroke(java.awt.event.KeyEvent.VK_SPACE, 0), null),
                    com.intellij.openapi.actionSystem.KeyboardShortcut(
                        javax.swing.KeyStroke.getKeyStroke(java.awt.event.KeyEvent.VK_ENTER, 0), null),
                ),
                p,
            )
            // 다시 지어진 그 행이면 포커스를 받는다. `invokeLater` 인 이유는 이 패널이 아직 화면에
            // 붙기 전이라 그 자리에서 요청하면 거절되기 때문이다.
            if (wantFocus == RowText.foldKey(r)) {
                wantFocus = null
                javax.swing.SwingUtilities.invokeLater { p.requestFocusInWindow() }
            }
            val plain = p.border
            p.addFocusListener(object : java.awt.event.FocusAdapter() {
                override fun focusGained(e: java.awt.event.FocusEvent) {
                    p.border = javax.swing.BorderFactory.createCompoundBorder(
                        javax.swing.BorderFactory.createLineBorder(Look.primary, 1), plain,
                    )
                }
                override fun focusLost(e: java.awt.event.FocusEvent) { p.border = plain }
            })
        }

        /**
         * 도구 행의 나란히-보기 재료 — 판정은 core 의 한 벌([Rows.EditSides], 골든 있음)에
         * 위임한다. 여기 남는 것 하나: **적용된 행만**(ok==true) — ✗ 행에 「이전/이후」를 세우면
         * 일어나지 않은 이후를 주장한다(승인 제목을 "물음 시점/제안"으로 바꾼 그 사유).
         */

        private fun openOutput(row: Row, session: String) {
            if (closing.get() || project.isDisposed) return
            try {
                editorOpener.openOutput(session, row)
            } catch (e: Exception) {
                if (e is com.intellij.openapi.progress.ProcessCanceledException || e is java.util.concurrent.CancellationException) throw e
                report(MagiBundle.msg("chat.output.failed", e.message ?: e.toString()))
            }
        }

        /** 승인의 변화를 IDE 답게 연다 — 나란히(원문 두 면) 또는 패치 파일(코어 diff 원문). */
        private fun openApprovalDiff(w: Waiting, session: String) {
            if (closing.get() || project.isDisposed) return
            try {
                editorOpener.openApprovalDiff(session, w)
            } catch (e: Exception) {
                if (e is com.intellij.openapi.progress.ProcessCanceledException || e is java.util.concurrent.CancellationException) throw e
                report(MagiBundle.msg("chat.diff.failed", e.message ?: e.toString()))
            }
        }

        private fun openToolDiff(path: String, old: String, fresh: String) {
            if (closing.get() || project.isDisposed) return
            try {
                editorOpener.openEditDiff(path, old, fresh)
            } catch (e: Exception) {
                if (e is com.intellij.openapi.progress.ProcessCanceledException || e is java.util.concurrent.CancellationException) throw e
                report(MagiBundle.msg("chat.diff.failed", e.message ?: e.toString()))
            }
        }

        /**
         * 동사의 **실패만** 알린다 — 입력줄 위의 붉은 한 줄([notice]). 성공은 안 적는다: 보낸
         * 말이 전사 행으로 서는 것 자체가 증거고, "— 보냈다" 류 혼잣말이 대화 사이에 끼는 것이
         * 읽기를 끊었다(사용자 실측). 다음 성공([clearNotice])이 지운다 — 사건 라벨이 사건을
         * 덮는 무늬는 남지만, 여기 서는 것은 실패뿐이라 성공이 실패를 지우는 방향만 있다.
         */
        private fun report(text: String) = SwingUtilities.invokeLater {
            notice.foreground = Look.error
            notice.text = text
            notice.isVisible = true
            notice.parent?.revalidate()
        }
        /**
         * 플러그인 명령의 답 — 같은 줄에 선다. 거절은 붉게, 명령이 남긴 로그는 보통 글자색으로.
         * 성공을 적지 않는 [report] 의 규칙의 예외가 아니다: 명령의 로그는 혼잣말이 아니라 그
         * 명령이 준 유일한 답이고, 전사에는 그 행이 서지 않는다.
         */
        private fun tell(text: String, failed: Boolean) {
            notice.foreground = if (failed) Look.error else com.intellij.util.ui.UIUtil.getLabelForeground()
            notice.text = text
            notice.isVisible = true
            notice.parent?.revalidate()
        }
        private fun clearNotice() = SwingUtilities.invokeLater {
            notice.text = " "
            notice.isVisible = false
            notice.parent?.revalidate()
        }

        /** 거들기는 연결을 따로 판다 — 모델 호출이 락스텝 연결을 물면 그동안 다른 교환이 선다. */
        private fun assist() = socket()?.let { s -> Assist({ DaemonClient.connect(s) }) }

        /** 입력 꼬리의 @토큰 — "@셰이" 의 "셰이". 없으면 null. 공백이 끊는다. */
        private fun atToken(): String? = SuggestCoordinator.extractAtToken(input.text)

        private fun askFiles(token: String) {
            val scope = currentSendSession()
            val ticket = suggestCoordinator.startMention(token, scope) ?: return
            val deliver: (List<String>) -> Unit = deliver@ { files ->
                val currentScope = currentSendSession()
                if (closing.get() || !suggestCoordinator.canDeliverMention(ticket, currentScope)) return@deliver
                val cut = files.take(20)
                SwingUtilities.invokeLater {
                    if (closing.get() || !suggestCoordinator.canPresentMention(ticket, currentSendSession(), atToken())) return@invokeLater // 그새 더 쳤다 — 낡은 목록 금지
                    if (cut.isEmpty()) return@invokeLater
                    val chosen: (String) -> Unit = chosen@ { picked ->
                        if (closing.get() || !suggestCoordinator.acceptMentionChoice(ticket, currentSendSession())) return@chosen
                        // 토큰을 걷고 칩을 세운다 — 본문이 아니라 참조가 실린다(§4.2c).
                        val t = input.text
                        val at = t.lastIndexOf('@')
                        if (at >= 0) input.text = t.substring(0, at)
                        attach(FileRef(picked))
                        input.requestFocusInWindow()
                    }
                    if (fileChooser != null) {
                        fileChooser.invoke(cut, chosen)
                        return@invokeLater
                    }
                    com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                        .createPopupChooserBuilder(cut)
                        // 컷은 알파벳순 앞 20(glob 이 정렬한다) — 잘렸으면 제목이 말한다.
                        .setTitle(MagiBundle.msg("chat.mention.title", token) +
                            if (files.size > cut.size) " " + MagiBundle.msg("chat.mention.more", cut.size) else "")
                        .setItemChosenCallback { chosen(it) }
                        .createPopup()
                        .apply {
                            addListener(object : com.intellij.openapi.ui.popup.JBPopupListener {
                                override fun onClosed(e: com.intellij.openapi.ui.popup.LightweightWindowEvent) {
                                    // 고르지 않고 닫혔으면(ESC) 같은 토큰의 재팝업을 막는다 —
                                    // 다음 글자가 토큰을 바꾸면 자연히 풀린다.
                                    if (!e.isOk) {
                                        suggestCoordinator.dismissMention(ticket, currentSendSession())
                                    }
                                }
                            })
                            showUnderneathOf(input)
                        }
                }
            }
            val request = filesRequest
            if (request != null) request(token, deliver) else requestFiles(token, deliver)
        }

        private fun requestFiles(token: String, deliver: (List<String>) -> Unit) {
            ApplicationManager.getApplication().executeOnPooledThread {
                val sock2 = socket() ?: return@executeOnPooledThread
                // 토큰의 글롭 메타문자를 이스케이프한다(웹 globQuote 와 같은 넷) — 안 하면
                // "@page[1" 이 패턴 오류로 조용히 무반응이다.
                val safe = SuggestCoordinator.escapeGlob(token)
                val files = runCatching {
                    // 세션은 안 실린다 — tool 문은 워크스페이스의 것, workdir 는 데몬이 박는다.
                    DaemonClient.connect(sock2).use { Companion(it, "").globFiles("**/*$safe*") }
                }.getOrDefault(emptyList())
                deliver(files)
            }
        }

        private fun chooseActiveSlash(): Boolean {
            if (slashPopup?.isVisible != true) return false
            val index = slashList?.selectedIndex?.takeIf { it >= 0 } ?: 0
            chooseSlash?.invoke(index)
            return true
        }

        private fun askSlashCommands(typed: String) {
            val sid = currentSendSession()?.takeIf { it.isNotBlank() } ?: return
            val epoch = inputEpoch
            val connect = sendConnection ?: { target: String, trouble: (String) -> Unit, work: (Companion) -> Unit ->
                workspace.onDaemon(target, trouble, work)
            }
            connect(sid, {}) { comp ->
                val query = typed.drop(1)
                val commands = comp.pluginCommands().filter {
                    (it.name.contains(query, ignoreCase = true) || it.description.orEmpty().contains(query, ignoreCase = true)) &&
                        (query.isNotEmpty() || !it.name.startsWith("routine-") ||
                            it.name in listOf("routine-history", "routine-lifecycle", "routine-rollback"))
                }
                SwingUtilities.invokeLater {
                    if (closing.get() || !input.isShowing || !input.hasFocus() || inputEpoch != epoch ||
                        currentSendSession() != sid || input.text != typed || answers.active != null || commands.isEmpty()
                    ) return@invokeLater
                    val labels = commands.associateBy {
                        "/" + it.name + if (it.description.isNullOrBlank()) "" else "  ·  " + it.description
                    }
                    val choices = labels.keys.toList()
                    slashList = null
                    chooseSlash = { index ->
                        if (currentSendSession() == sid && inputEpoch == epoch && input.text == typed) {
                            choices.getOrNull(index)?.let { label ->
                                slashPopup?.cancel()
                                labels[label]?.let { input.text = "/" + it.name + " " }
                                input.caretPosition = input.document.length
                                input.requestFocusInWindow()
                            }
                        }
                    }
                    val popup = com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                        .createPopupChooserBuilder(choices)
                        .setRequestFocus(false)
                        .setRenderer(object : javax.swing.DefaultListCellRenderer() {
                            override fun getListCellRendererComponent(
                                list: javax.swing.JList<*>?, value: Any?, index: Int, selected: Boolean, focused: Boolean,
                            ): java.awt.Component {
                                slashList = list
                                list?.accessibleContext?.accessibleName = MagiBundle.msg("chat.command.palette")
                                super.getListCellRendererComponent(list, value, index, selected, focused)
                                border = JBUI.Borders.empty(0, 12)
                                preferredSize = java.awt.Dimension(super.getPreferredSize().width, JBUI.scale(36))
                                return this
                            }
                        })
                        .setItemChosenCallback { label -> chooseSlash?.invoke(choices.indexOf(label)) }
                        .createPopup()
                    slashPopup = popup
                    popup.showUnderneathOf(input)
                }
            }
        }

        private fun askSuggestion() {
            if (slashPrefix.matches(input.text)) {
                if (answers.active == null) askSlashCommands(input.text)
                return
            }
            atToken()?.let { askFiles(it); return } // @멘션은 제안 스위치와 무관하다(파일 찾기다)
            val enabled = suggestRequest != null || LocalPrefs.suggest(project)
            val prefix = input.text
            val scope = currentSendSession()
            val ticket = suggestCoordinator.startSuggestion(prefix, scope, enabled) ?: return
            val deliver: (String?) -> Unit = deliver@ { said ->
                val currentScope = currentSendSession()
                if (closing.get() || !suggestCoordinator.canDeliverSuggestion(ticket, currentScope)) return@deliver
                SwingUtilities.invokeLater {
                    // 그새 사람이 더 쳤으면 낡은 제안이다. 붙이지 않는다.
                    if (closing.get() || !suggestCoordinator.canPresentSuggestion(ticket, currentSendSession(), input.text)) return@invokeLater
                    suggestion = said?.takeIf { it.isNotBlank() }
                    // 보이는 것과 **Tab 이 붙이는 것**이 같아야 한다. 여긴 모델이 지은 글자라
                    // 코드가 섞여 오고, 안 거르면 `<T>` 같은 조각이 태그로 먹혀 사라진다 —
                    // 사람은 짧아진 제안을 보고 Tab 을 누르고, 입력창에는 안 보이던 것이 들어간다.
                    hint.isVisible = suggestion != null
                    hint.parent?.revalidate()
                    hint.text = suggestion?.let { MagiBundle.msg("chat.suggest", Markup.text(it)) } ?: " "
                }
            }
            val request = suggestRequest
            if (request != null) request(prefix, deliver) else {
                val a = assist() ?: return
                ApplicationManager.getApplication().executeOnPooledThread { deliver(a.suggest(prefix)) }
            }
        }

        private fun acceptSuggestion() {
            val s = suggestion ?: return input.transferFocus()
            input.text = input.text + s
            dropSuggestion()
        }

        /** 선 제안을 거둔다. 값과 그 값을 광고하는 줄이 **같이** 없어져야 한다. */
        private fun dropSuggestion() {
            suggestion = null
            hint.text = " "
            hint.isVisible = false
            hint.parent?.revalidate()
        }

        private fun socket() = workspace.socket()

        /**
         * 상태 표시줄이 묻는 두 사실 — 턴이 언제 열렸고 카운슬이 몇 라운드인가. 원천은 전사
         * 셰이퍼라 이 창이 살아 있는 동안만 답이 있다. 셰이퍼 자체를 내주지 않는 것은 문을
         * 좁게 두는 것이다 — 넓은 문은 언젠가 딴것도 지나간다.
         */
        fun turnOpenedAt(): String? = if (shaper.open) shaper.openedAt else null
        fun councilRound(): Int? = shaper.councilRound

        /** 지금 누구에게 묻는 중인가 — 라운드 옆에 서면 「멈춘 것」과 「기다리는 것」이 갈린다. */
        fun councilAsking(): String? = shaper.councilAsking

        /**
         * 계획 판이 묻는다. null = **모른다**(전사에 한 번도 못 붙었다), 빈 목록 = 계획이 없다 —
         * 둘을 한 값으로 뭉치면 화면이 모르는 것을 아는 척한다(§0.5-7).
         */
        fun plan(): List<Rows.Todo>? = if (everBegan) shaper.todos else null
        fun modelNow(): String? = shaper.model
        fun contextNow(): Rows.Ctx? = shaper.context

        /**
         * 컴패니언 런타임 환경 조회 및 전환 액션.
         * 웹 콘솔의 컴패니언 정보 카드와 동일한 기능을 도구 창 타이틀 바에서 바로 접근할 수 있도록 제공합니다.
         *
         * 공간 최적화 설계:
         * 과거 전사 패널 상단에 상시 배치되던 고정 라벨이 화면 공간을 불필요하게 점유하던 문제를 개선하여,
         * 상시 표시는 상태 표시줄 및 연결 인디케이터로 최소화하고 상세 정보와 제어 기능은 타이틀 바 팝업 액션으로 접어 두었습니다.
         *
         * 카드 표시 및 제어 항목:
         * - 읽기: 연결 상태(인디케이터 색상 및 글리프), 버전(`about`의 `version` 필드, 2026-09-09 실측 반영), 모델, 백엔드.
         * - 쓰기: 모델, 백엔드, 승인 모드 전환(데몬이 반환한 유효 목록 기반 선택).
         * - 파괴적 액션 보호: `restart`, `update`, `compact` 등 진행 중인 턴을 중단시킬 수 있는 명령은 실행 전 확인 다이얼로그를 거칩니다.
         */
        fun infoAction(): com.intellij.openapi.actionSystem.AnAction =
            object : com.intellij.openapi.actionSystem.AnAction(
                MagiBundle.msg("chat.info"), MagiBundle.msg("chat.info.tip"),
                com.intellij.icons.AllIcons.Actions.Properties) {
                override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) {
                    val seat = e.inputEvent?.component
                    // 필요한 4개 상태(facts, about, models, profiles)를 단일 비동기 블록에서 일괄 조회합니다.
                    // UI 오픈 후 비동기로 개별 수신할 경우 콤보박스가 깜빡이며 사용자의 선택을 덮어쓰는 레이스 컨디션을 방지합니다.
                    onDaemon { comp ->
                        val f = comp.facts()
                        val ver = comp.about().version
                        // 모델 목록 타임아웃 처리:
                        // 코어 백엔드가 5초 내 응답하지 못할 경우 `ok=true`와 함께 빈 목록 및 `why` 사유가 반환됩니다("no menu is a better answer than a stuck one").
                        // 단순 `ok` 여부만 확인할 경우 실패 사유가 유실되므로 `why` 메시지를 추출하여 콤보박스 자리에 표시합니다.
                        val models = comp.models().let {
                            if (it.ok && it.why == null) it.models.orEmpty() to null
                            else emptyList<String>() to (it.why ?: it.error)
                        }
                        val backs = comp.profiles().let {
                            if (it.ok) it.profiles.orEmpty().mapNotNull { p -> p.name } to null
                            else emptyList<String>() to it.error
                        }
                        // 지금 서빙 중인 프로바이더 — 웹·TUI 의 `/providers` 와 같은 목록. 못 받으면 프로필만 선다.
                        val provs = comp.providers().let { if (it.ok) it.providers.orEmpty() else emptyList() }
                        SwingUtilities.invokeLater { showInfo(seat, f, ver, models, backs, provs) }
                    }
                }
            }

        /** 정보 팝업 카드를 생성하고 표시합니다. 조회된 데이터를 기반으로 EDT에서 순수 렌더링만 수행합니다. */
        private fun showInfo(
            under: java.awt.Component?,
            f: Companion.Facts,
            version: String?,
            models: Pair<List<String>, String?>,
            backends: Pair<List<String>, String?>,
            providers: List<dev.sayaya.magi.ide.model.ProviderChoice> = emptyList(),
        ) {
            val m = mood
            val card = JBPanel<JBPanel<*>>(java.awt.GridBagLayout()).apply { border = Look.quiet }
            val c = java.awt.GridBagConstraints().apply {
                gridx = 0; gridy = 0; anchor = java.awt.GridBagConstraints.WEST
                insets = com.intellij.util.ui.JBUI.insets(3, 0, 3, 8)
            }
            fun row(label: String, right: javax.swing.JComponent) {
                c.gridx = 0; c.weightx = 0.0; c.fill = java.awt.GridBagConstraints.NONE
                card.add(JBLabel(label).apply { foreground = Look.faint }, c)
                c.gridx = 1; c.weightx = 1.0; c.fill = java.awt.GridBagConstraints.HORIZONTAL
                card.add(right, c)
                c.gridy++
            }
            // 연결 상태 표시 — 도구 창 인디케이터와 동일한 Mood 스냅샷을 사용하여 일관성을 유지합니다.
            row(MagiBundle.msg("chat.info.state"), JBLabel(m.glyph + "  " + m.why).apply { foreground = m.colour })
            // 버전 표시 — 데몬 응답이 누락된 경우 임의 추정 대신 미수신 안내 문구를 표시합니다(`docs/UI.ko.md` §0.5-7).
            row(MagiBundle.msg("chat.info.version"), JBLabel(version?.ifBlank { null } ?: MagiBundle.msg("set.unsaid")))

            /** 선택 가능한 목록이 있을 때 콤보박스를 구성하고, 비어 있을 때는 사유 라벨을 표시합니다. */
            fun picker(
                now: String?,
                listed: Pair<List<String>, String?>,
                draw: (String?) -> String = { it.orEmpty() },
                send: (Companion, String) -> Response,
            ): javax.swing.JComponent {
                val (choices, whyNot) = listed
                // 선택 가능한 목록이 없는 경우 비활성 콤보박스 대신 사유를 명시합니다.
                if (choices.isEmpty()) return JBLabel(
                    (now?.let(draw)?.ifBlank { null } ?: MagiBundle.msg("set.unsaid")) +
                        (whyNot?.lineSequence()?.first()?.take(80)?.ifBlank { null }
                            ?.let { "  — " + MagiBundle.msg("chat.info.nolist", it) } ?: "")
                ).apply { if (whyNot != null) foreground = Look.warn }
                val box = Look.narrowCombo<String>()
                // 모델 식별자 토큰을 데이터로 보유하고 표시는 렌더러를 통해 사용자 친화 텍스트로 변환합니다.
                box.renderer = com.intellij.ui.SimpleListCellRenderer.create<String> { label, value, _ ->
                    label.text = draw(value)
                }
                // 현재 설정된 값이 목록에 없는 경우 임시 항목으로 추가하여,
                // Swing ComboBox가 첫 번째 항목으로 강제 재설정되며 의도치 않은 변경 요청을 전송하는 결함을 방지합니다(리뷰 R6).
                (choices + listOfNotNull(now?.takeIf { it.isNotBlank() && it !in choices })).forEach { box.addItem(it) }
                box.selectedItem = now
                var painting = true
                box.addActionListener {
                    if (painting) return@addActionListener
                    val pick = box.selectedItem as? String ?: return@addActionListener
                    onDaemon { comp ->
                        val r = send(comp, pick)
                        if (r.ok) clearNotice() else report(MagiBundle.msg("chat.notsent", pick, r.error ?: MagiBundle.msg("common.noreason")))
                    }
                }
                painting = false
                return box
            }
            row(MagiBundle.msg("chat.info.model"), picker(f.model, models) { comp, v -> comp.setModel(v) })
            // 프로필 뒤에 서빙 중인 프로바이더(codex·claudecode·antigravity)가 선다 — 주소 항목은 use-backend,
            // 이름 항목은 use-profile 로 간다([BackendPick]).
            val pickBack = dev.sayaya.magi.ide.usecase.BackendPick
            val listedBacks = pickBack.entries(backends.first, providers)
            row(MagiBundle.msg("chat.info.backend"), picker(
                pickBack.current(f.profile, f.backend, providers),
                (if (backends.second == null) listOf("") + listedBacks else listedBacks) to backends.second,
                { name -> pickBack.label(name, providers, f.backend ?: MagiBundle.msg("plan.model.default")) },
            ) { comp, name ->
                when {
                    name.isBlank() -> comp.useBackend("")
                    pickBack.isProvider(name) -> comp.useBackend(name)
                    else -> comp.useProfile(name)
                }
            })
            row(MagiBundle.msg("chat.info.permission"),
                // 승인 모드 목록은 프로토콜 상수이므로 데몬 질의 없이 정적 정의를 사용합니다.
                picker(f.permission, Perms.TOKENS to null, Perms::label) { comp, v -> comp.setPermission(v) })

            val acts = JBPanel<JBPanel<*>>(java.awt.FlowLayout(java.awt.FlowLayout.LEFT, 6, 0))
            var popup: com.intellij.openapi.ui.popup.JBPopup? = null
            /** 카드 액션 버튼. [confirm] 메시지가 정의된 경우 실행 전 확인 다이얼로그를 띄웁니다. */
            fun act(label: String, confirm: String?, door: (Companion) -> Response) {
                acts.add(JButton(label).apply {
                    addActionListener {
                        if (confirm != null && !com.intellij.openapi.ui.MessageDialogBuilder
                                .yesNo(label, confirm).ask(project)) return@addActionListener
                        popup?.cancel()
                        onDaemon { comp ->
                            val r = door(comp)
                            // 처리 결과 메시지는 데몬 응답 본문을 반영합니다.
                            if (r.ok) report(r.out?.lineSequence()?.first()?.take(120)?.ifBlank { null } ?: label)
                            else report(MagiBundle.msg("chat.notsent", label, r.error ?: MagiBundle.msg("common.noreason")))
                        }
                    }
                })
            }
            act(MagiBundle.msg("chat.menu.compact"), MagiBundle.msg("chat.info.compact.ask")) { it.compact() }
            act(MagiBundle.msg("chat.info.restart"), MagiBundle.msg("chat.info.restart.ask")) { it.restart() }
            // 갱신만 단추가 아니라 **갈래**다. 기다리는 쪽이 먼저다 — 컴패니언을 갱신하겠다는
            // 것이 지금 돌고 있는 턴을 버리겠다는 뜻은 아니다. 다른 쪽도 둔다: 가끔은 그게 바로
            // 원하는 것이고, 기다리기만 하는 단추는 그것을 말할 방법을 찾아 헤매게 만든다.
            // 어느 쪽이 일어났는지는 데몬이 제 말로 답하므로 화면이 지어내지 않는다.
            acts.add(JButton(MagiBundle.msg("chat.info.update")).apply {
                addActionListener {
                    val idle = MagiBundle.msg("chat.info.update.idle")
                    val now = MagiBundle.msg("chat.info.update.now")
                    val pick = com.intellij.openapi.ui.Messages.showDialog(
                        project, MagiBundle.msg("chat.info.update.ask"),
                        MagiBundle.msg("chat.info.update"),
                        arrayOf(idle, now, MagiBundle.msg("common.cancel")), 0, null,
                    )
                    if (pick != 0 && pick != 1) return@addActionListener
                    popup?.cancel()
                    onDaemon { comp ->
                        val r = comp.update(if (pick == 0) "idle" else "")
                        if (r.ok) report(r.out?.lineSequence()?.first()?.take(120)?.ifBlank { null }
                            ?: MagiBundle.msg("chat.info.update"))
                        else report(MagiBundle.msg("chat.notsent", MagiBundle.msg("chat.info.update"),
                            r.error ?: MagiBundle.msg("common.noreason")))
                    }
                }
            })
            c.gridx = 0; c.gridwidth = 2; c.weightx = 1.0
            c.fill = java.awt.GridBagConstraints.HORIZONTAL
            card.add(acts, c)

            popup = com.intellij.openapi.ui.popup.JBPopupFactory.getInstance()
                .createComponentPopupBuilder(card, null)
                .setTitle(MagiBundle.msg("chat.info"))
                .setRequestFocus(true)
                .createPopup()
            if (under != null && under.isShowing) popup.showUnderneathOf(under) else popup.showInFocusCenter()
        }

        /**
         * 기어 메뉴의 동사 하나. 답을 버리지 않는 것은 [add] 와 같은 규칙이고, 보고가 전사로
         * 가는 것은 [report] 의 규칙이다 — 단추마다 한 벌씩 다시 적지 않으려고 여기로 접는다.
         */
        fun verb(label: String, act: (Companion) -> Response): com.intellij.openapi.actionSystem.AnAction =
            object : com.intellij.openapi.actionSystem.AnAction(label) {
                override fun actionPerformed(e: com.intellij.openapi.actionSystem.AnActionEvent) =
                    onDaemon { comp ->
                        val r = act(comp)
                        if (r.ok) clearNotice() else report(MagiBundle.msg("chat.notsent", label, r.error ?: MagiBundle.msg("common.noreason")))
                    }
            }

        /** 데몬에 한 번 붙어 무언가 하고 끊는다. 배선은 [Workspace] 가 갖는다 — 창 둘이 같이 쓴다. */
        private fun onDaemon(work: (Companion) -> Unit) =
            workspace.onDaemon(pinned, { say(Level.Unreachable(it)) }, work)

        fun refresh() = onDaemon { redraw(it) }

        /**
         * 프롬프트를 다시 묻고 다시 그린다. **이 라벨에는 수준만 쓴다.**
         *
         * 예전에는 보고를 여기로 받았다(`note` 인자). 단추가 답을 보낸 뒤 [refresh] 를 따로
         * 불렀고, 그러면 리프레시가 세우는 "사람을 기다리는 중이다"가 방금 받은 거절을 덮었기
         * 때문이다 — 그것도 연결을 새로 하나 더 열어 가면서, 어느 쪽이 먼저 EDT 에 닿을지는
         * 운이었다. 그래서 한 왕복 안으로 넣고 이기는 쪽을 코드에 박았다.
         *
         * 그건 **단추 경로만** 막았다. [interrupt] 와 [say] 가 세운 "안 갔다: 사유"는, 전사에
         * `movesPrompt` 프레임이 하나 들어와 [refresh] 가 돌면 그대로 덮였다 — 단추가 만든
         * 창은 닫았는데 **이벤트가 만드는 창은 그대로였다.** 순서를 더 박아도 안 닫힌다: 그
         * 프레임이 언제 올지는 이 창이 안 정한다.
         *
         * 지금은 [report] 가 사건을 전사로 내보내고 여기는 수준만 쓴다. 덮일 것이 없으니 이기는
         * 쪽을 정할 일도 없어서 `note` 가 없어졌다.
         *
         * 이 라벨에 남은 나머지 한 자리는 [onDaemon] 의 못 붙은 사유인데, **그것도 수준이다** —
         * 방금 일어난 일이 아니라 지금 데몬이 없다는 말이다.
         *
         * 「수준만 쓴다」는 이제 주석이 아니라 **타입**이다. 라벨은 [Level] 만 받으므로 사건은
         * 여기 들어올 이름이 없다 — 세는 것으로 붙들던 때는 자리 수가 그대로인 채 하나가 조용히
         * 사건으로 바뀔 수 있었다.
         */
        /** 데몬이 말해 준 사람 이름. 아무도 안 바꿨으면 null 이고, 그때는 낙하 낱말을 쓴다. */
        @Volatile private var youName: String? = null

        private fun redraw(comp: Companion) {
            val facts = comp.facts()
            youName = facts.user
            useTheme(facts.theme)
            val w = comp.waiting()
            SwingUtilities.invokeLater { drawPrompt(w, comp.session) }
            say(if (w == null) Level.Attached else Level.Waiting)
        }

        /**
         * 돌고 있는 턴을 세운다.
         *
         * 이 단추가 없었다. 동사는 `Companion.interrupt` 로 있었는데 **부르는 자리가 없어서**,
         * 파일을 고치는 플러그인에 도는 턴을 멈출 방법이 하나도 없었다. 안 쓰는 동사라고 지우면
         * 지우는 것 자체가 결정이 된다 — 「멈출 수 없다」는 안전 속성이지 코드 정리 대상이 아니다.
         *
         * **"세웠다"고 안 한다.** 코어의 `internal/app/app.go` 의 `Interrupt` 는 도는 턴이 없어도 `nil` 을
         * 돌려주므로, `ok` 는 요청이 닿았다는 뜻이지 무엇을 세웠다는 뜻이 아니다. 화면이 와이어가
         * 뒷받침 안 하는 말을 하면 사람은 안 멈춘 것을 멈춘 줄 안다. 실제로 무엇이 멈췄는지는
         * 전사에 나온다.
         *
         * 답은 안 버린다 — 같은 파일의 [add] 가 삼키다 고친 그 규칙이다.
         */
        /** 제목줄 액션의 손잡이. 보고 규칙은 [interrupt] 그대로다. */
        fun interruptFromTitle() = interrupt()

        private fun interrupt() = onDaemon { comp ->
            val r = comp.interrupt()
            if (r.ok) clearNotice() else report(MagiBundle.msg("chat.notsent", MagiBundle.msg("chat.stop"), r.error ?: MagiBundle.msg("common.noreason")))
        }

        private fun say() {
            if (inputGate.isComposing) return
            inputGate.onExplicitAction()
            syncAnswerContext()
            if (answers.active != null) { submitAnswer(input.text); return }
            val typed = input.text.trim()
            val picked = synchronized(nodes) { nodes.toList() }
            if (typed.isEmpty() && picked.isEmpty()) return
            val text = dev.sayaya.magi.ide.usecase.SendDrafts.withNodes(typed, picked, { MagiBundle.msg("chat.node.about", it) }, { MagiBundle.msg("chat.node.explain", it) })
            val carry = synchronized(refs) { refs.toList() }
            if (closing.get() || project.isDisposed) return
            val target = currentSendSession()
            if (target.isNullOrBlank()) { report(MagiBundle.msg("chat.nosession")); return }
            val attempt = sendDrafts.begin(target, input.text, carry, picked) ?: return
            if (typed.isNotEmpty()) recall.remember(typed)
            val turnOpen = shaper.open
            invalidateComposer()
            updateComposerHint()
            val connect = sendConnection ?: { sid: String, trouble: (String) -> Unit, work: (Companion) -> Unit ->
                workspace.onDaemon(sid, trouble, work)
            }
            connect(target, { finishSend(attempt, it) }) send@ { comp ->
                if (closing.get() || project.isDisposed) return@send
                // 플러그인 슬래시 명령(`/routine-draft …`): 첫 낱말이 데몬이 내놓은 명령이면 모델
                // 대신 그 명령을 돌린다. 예전에는 TUI 만 이 길을 알았고 여기서는 프롬프트로 갔다.
                // 턴이 도는 동안은 TUI 처럼 거절한다 — safeWhileRunning 에 플러그인 명령은 없다.
                val slash = if (picked.isEmpty()) dev.sayaya.magi.ide.usecase.SlashCommand.split(typed) else null
                if (slash != null && comp.pluginCommands().any { it.name == slash.first }) {
                    val (name, rest) = slash
                    if (turnOpen) {
                        finishSend(attempt, MagiBundle.msg("chat.command.busy", name))
                        return@send
                    }
                    val r = comp.runCommand(name, rest)
                    val line = if (r.ok) r.out?.takeIf { it.isNotBlank() } ?: MagiBundle.msg("chat.command.done", name)
                        else MagiBundle.msg("chat.command.failed", name, r.error ?: MagiBundle.msg("common.noreason"))
                    finishSend(attempt, null) {
                        if (currentSendSession() == target && !r.commandNoted) {
                            if (r.ok) {
                                shaper.appendCommandNote(line)
                                redrawLog()
                            } else {
                                tell(line, failed = true)
                            }
                        }
                    }
                    return@send
                }
                // 고정 탭의 게이트(계약의 절반): 한 워크스페이스의 동시 턴은 아무것도 조정하지
                // 않는다 — 다른 대화의 턴이 도는 중이면 조용한 건너뛰기 대신 **묻는다**. 파일
                // 충돌은 사용자가 이름 댄 고통이다(docs/UI.ko.md §4.2b).
                run {
                    // 양방향 게이트(리뷰): 고정 탭의 턴이 도는 동안 주 판에서 보내도 동시 턴이다.
                    // 「내 데몬」은 이름이 아니라 **소켓**으로 고른다 — roster 는 머신 문이라 첫
                    // live 행이 옆 프로젝트의 데몬일 수 있다(오탐과 미탐이 동시에).
                    val sockStr = socket()?.toString()
                    val mine = comp.roster().roster
                        ?.firstOrNull { it.live && !it.sighting && it.socket == sockStr }
                    if (mine?.state == "working" && mine.session != target) {
                        var go = false
                        SwingUtilities.invokeAndWait {
                            go = com.intellij.openapi.ui.Messages.showYesNoDialog(
                                project,
                                MagiBundle.msg("chat.busy.body", mine.session?.takeLast(6) ?: ""),
                                MagiBundle.msg("chat.busy.title"), MagiBundle.msg("chat.busy.yes"), MagiBundle.msg("chat.busy.no"), null,
                            ) == com.intellij.openapi.ui.Messages.YES
                        }
                        if (!go) {
                            finishSend(attempt, MagiBundle.msg("chat.send.cancelled"))
                            return@send
                        }
                    }
                }
                // 턴이 열려 있나는 **이 창이 아는 사실**이다 — 전사를 흘려보며 답 없는
                // prompt.submitted 가 서 있는지 세고 있다(`Rows.open`). 데몬에게 묻는
                // 탐침은 도는 턴 대부분을 놓치므로(Companion.turnIsOpen 주석) 여기서 준다.
                val r = comp.say(text, carry, turnOpen)
                finishSend(attempt, if (r.ok) null else r.error ?: MagiBundle.msg("common.noreason"))
            }
        }

        private fun currentSendSession(): String? = if (sendSession != null) sendSession.invoke()
            else pinned ?: followedSid ?: socket()?.let { dev.sayaya.magi.ide.transport.Published.of(it)?.session }

        /** [then] 은 이 마무리가 건 [clearNotice] 뒤에 돈다 — 명령의 답이 지워지지 않게. */
        private fun finishSend(attempt: dev.sayaya.magi.ide.usecase.SendDrafts.Attempt, error: String?, then: (() -> Unit)? = null) = SwingUtilities.invokeLater {
            if (closing.get() || project.isDisposed) return@invokeLater
            val outcome = sendDrafts.complete(attempt, error, currentSendSession()) ?: return@invokeLater
            if (error == null) refreshRecall()
            if (error == null && outcome.sameSession) {
                if (outcome.clearInput) {
                    input.text = ""
                    dropSuggestion()
                    tailScroll.followEnd()
                }
                synchronized(refs) { refs.removeAll(attempt.refs) }
                synchronized(nodes) { nodes.removeAll(attempt.nodes) }
                drawChips()
                if (sendDrafts.failures.isEmpty()) clearNotice()
            } else if (error != null && outcome.sameSession) {
                report(MagiBundle.msg("common.notsent", error))
            }
            drawSendRecovery()
            updateComposerHint()
            then?.let { SwingUtilities.invokeLater(it) }
        }

        private fun drawSendRecovery() {
            recovery.text = MagiBundle.msg("chat.send.recovery") + " (${sendDrafts.failures.size})"
            recovery.toolTipText = MagiBundle.msg("chat.send.recovery.tip")
            recovery.isVisible = sendDrafts.failures.isNotEmpty()
            recovery.parent?.revalidate()
        }

        private fun recoverSend(attempt: dev.sayaya.magi.ide.usecase.SendDrafts.Attempt) {
            if (closing.get() || project.isDisposed) return
            if (answers.active != null || currentSendSession() != attempt.session || input.text.isNotEmpty()) {
                report(MagiBundle.msg("chat.send.recovery.blocked"))
                return
            }
            input.text = attempt.text
            synchronized(refs) { attempt.refs.forEach { if (!refs.contains(it)) refs.add(it) } }
            synchronized(nodes) { attempt.nodes.forEach { if (!nodes.contains(it)) nodes.add(it) } }
            drawChips()
            sendDrafts.recovered(attempt.id)
            drawSendRecovery()
            input.requestFocusInWindow()
        }

        private fun drawAnswerRecovery() {
            val list = answers.recoveries
            answerRecovery.text = MagiBundle.msg("chat.answer.recovery") + " (${list.size})"
            answerRecovery.toolTipText = MagiBundle.msg("chat.answer.recovery.tip")
            answerRecovery.isVisible = list.isNotEmpty()
            answerRecovery.parent?.revalidate()
        }

        private fun copyAnswerRecovery(item: dev.sayaya.magi.ide.usecase.AnswerDrafts.Recovery) {
            if (closing.get() || project.isDisposed) return
            com.intellij.openapi.ide.CopyPasteManager.getInstance().setContents(java.awt.datatransfer.StringSelection(item.text))
        }

        private fun deleteAnswerRecovery(item: dev.sayaya.magi.ide.usecase.AnswerDrafts.Recovery) {
            if (closing.get() || project.isDisposed) return
            answers.deleteRecovery(item.id)
            drawAnswerRecovery()
        }

        private fun showAnswerRecovery(item: dev.sayaya.magi.ide.usecase.AnswerDrafts.Recovery) {
            if (closing.get() || project.isDisposed) return
            if (answerRecoveryViewer != null) {
                answerRecoveryViewer.invoke(item, { copyAnswerRecovery(item) }, { deleteAnswerRecovery(item) })
                return
            }
            openAnswerRecoveryDialog(item)
        }

        private fun openAnswerRecoveryDialog(item: dev.sayaya.magi.ide.usecase.AnswerDrafts.Recovery) {
            AnswerRecoveryDialog(
                project = project,
                item = item,
                onCopy = { copyAnswerRecovery(it) },
                onDelete = { deleteAnswerRecovery(it) },
            ).show()
        }

        /**
         * 대기 중인 프롬프트를 그린다. **무엇을 그릴지는 [Waiting.ask] 가 정하고 여기는 그리기만 한다.**
         *
         * 갈래가 왜 셋인지는 그 주석에 있다. 여기서 지키는 것은 하나다 — **못 그릴 때 침묵하지 않는다.**
         * 단추 없는 물음만 떠 있으면 사람은 창이 고장 난 줄 모르고, 컴패니언은 답을 기다리며 막혀 있다.
         * 그 침묵이 바로 이전 판의 `else` 가 하던 일이었다.
         */
        private fun drawPrompt(received: Waiting?, scope: String? = currentSendSession()) {
            if (closing.get() || scope != currentSendSession()) return
            waitingSession = scope
            waitingQuestion = received
            syncAnswerContext()
            val w = received?.takeUnless { it.ask is Ask.Choose && answers.done() }
            buttons.removeAll()
            head.isVisible = w != null // 없는 물음의 자리를 비워 두지 않는다 — 죽은 띠가 된다
            // 물음이 서 있는 동안은 그 자리에 막대를 하나 세운다. 콘솔이 답 없는 물음에 긋는 것과
            // 같은 선이고(`.row.pending .txt`), 터미널도 같은 자리에 긋는다. 색으로만 말하지
            // 않는다 — 글자는 그대로 있고 막대는 **어디를 보라**는 표시다.
            prompt.border = if (w == null) Look.quiet else Look.pending()
            if (w == null) {
                prompt.text = " "
            } else {
                val ask = w.ask
                prompt.text = ReviewSurface.html(w)
                when (ask) {
                    is Ask.Choose -> {
                        ask.options.forEach { opt ->
                            buttons.add(JButton(opt).apply {
                                putClientProperty("magi.answerChoice", true)
                                isEnabled = !answers.busy()
                                addActionListener { submitAnswer(opt, scope?.let { dev.sayaya.magi.ide.usecase.AnswerDrafts.Key(it, w.id) }) }
                            })
                        }
                        buttons.add(JButton(MagiBundle.msg("chat.answer.direct")).apply {
                            addActionListener { enterAnswer() }
                        })
                    }
                    is Ask.Permission -> {
                        add(MagiBundle.msg("chat.perm.allow")) { it.allow(w.id) }
                        add(MagiBundle.msg("chat.perm.deny")) { it.deny(w.id) }
                        add(MagiBundle.msg("chat.perm.always")) { it.always(w.id) }
                    }
                    // 사유는 위 문구에 실었다. 단추는 안 만든다 — 지어낸 단추는 틀린 답을 보낸다.
                    is Ask.Undrawable -> Unit
                }
                // 변화 그 자체가 실려 온 승인(코어 계약상 치환·write — 앵커·replaceAll·multiedit 는 부재)은
                // 단추 하나로 **IDE 편집창**에서 본다: 치환 편집이면 인자의 old/new 원문
                // 나란히-보기, 그 밖은 코어의 diff 원문 탭. 독 안에 diff 를 구겨 넣던 인라인
                // 판(± 변경 보기)은 사용자 실측으로 걷었다 — "왜 플러그인 안에서 조이노? 그
                // 쪼끄만데서 다 보이겠나". diff 가 안 실린 승인은 위의 args 뷰가 그대로 선다.
                if (!w.diff.isNullOrBlank()) {
                    buttons.add(JButton(MagiBundle.msg("chat.change.view")).apply {
                        isEnabled = scope != null
                        addActionListener { scope?.let { openApprovalDiff(w, it) } }
                    })
                }
            }
            paintAnswerMode()
            buttons.revalidate(); buttons.repaint()
        }

        /** 목록을 다시 읽는다. 문이 없는 낡은 데몬이면 조용히 지난 목록 그대로 — ↑ 가 그 자리에서 안 될 뿐이다. */
        private fun refreshRecall() {
            val log = com.intellij.openapi.diagnostic.Logger.getInstance(javaClass)
            workspace.onDaemonWithoutChat({ log.info("magi: input history unavailable: $it") }) { c ->
                val result = runCatching { c.prompts() }
                val response = result.getOrNull()
                if (response?.ok != true) {
                    log.info("magi: input history unavailable: " + (result.exceptionOrNull()?.message ?: response?.error ?: "no response"))
                    return@onDaemonWithoutChat
                }
                val got = response.prompts.orEmpty()
                SwingUtilities.invokeLater {
                    if (!closing.get()) {
                        recall.load(got.map { it.text })
                        log.info("magi: loaded project input history count=${got.size}")
                    }
                }
            }
        }

        private fun invalidateComposer() { suggestCoordinator.bumpEpoch(); debounce.stop(); slashPopup?.cancel(); dropSuggestion() }

        private fun applyAnswerTransition(transition: AnswerTransitionCoordinator.Transition) {
            for (effect in transition.effects) {
                when (effect) {
                    is AnswerTransitionCoordinator.Effect.RestoreText -> restoreAnswerText(effect.text)
                    AnswerTransitionCoordinator.Effect.InvalidateComposer -> invalidateComposer()
                    AnswerTransitionCoordinator.Effect.PaintMode -> paintAnswerMode()
                    AnswerTransitionCoordinator.Effect.DrawRecovery -> drawAnswerRecovery()
                    AnswerTransitionCoordinator.Effect.RedrawPrompt -> drawPrompt(waitingQuestion)
                    is AnswerTransitionCoordinator.Effect.ReportError -> report(MagiBundle.msg("common.notsent", effect.error))
                }
            }
        }

        private fun syncAnswerContext() {
            val w = waitingQuestion
            val ctx = if (w != null && w.ask is Ask.Choose) {
                AnswerTransitionCoordinator.QuestionContext(waitingSession, w.id, w.what)
            } else null
            applyAnswerTransition(answerTransitions.sync(currentSendSession(), ctx, input.text))
        }

        private fun paintAnswerMode() {
            answerBar.isVisible = answers.active != null
            answerLabel.text = MagiBundle.msg("chat.answer.mode") + " · " + waitingQuestion?.what.orEmpty().take(100)
            answerLabel.toolTipText = waitingQuestion?.what
            sendButton.isEnabled = answers.active == null || !answers.busy()
            buttons.components.filterIsInstance<JButton>().forEach {
                if (it.getClientProperty("magi.answerChoice") == true) it.isEnabled = !answers.busy()
            }
            answerBar.parent?.revalidate()
            updateComposerHint()
        }

        private fun enterAnswer() {
            if (closing.get() || inputGate.isComposing) return
            inputGate.onExplicitAction()
            syncAnswerContext()
            applyAnswerTransition(answerTransitions.enter(input.text))
            input.requestFocusInWindow()
        }

        private fun cancelAnswer() {
            if (!inputGate.canCancel()) return
            inputGate.onExplicitAction()
            applyAnswerTransition(answerTransitions.cancel(input.text))
            input.requestFocusInWindow()
        }

        private fun submitAnswer(text: String, expected: dev.sayaya.magi.ide.usecase.AnswerDrafts.Key? = answers.active) {
            if (closing.get() || project.isDisposed || inputGate.isComposing) return
            syncAnswerContext()
            val (attempt, transition) = answerTransitions.submit(text, expected)
            if (attempt == null) return
            applyAnswerTransition(transition)
            val connect = sendConnection ?: { sid: String, trouble: (String) -> Unit, work: (Companion) -> Unit ->
                workspace.onDaemon(sid, trouble, work)
            }
            connect(attempt.key.session, { finishAnswer(attempt, it) }) reply@ { comp ->
                if (closing.get() || project.isDisposed) return@reply
                val r = comp.answer(attempt.key.callId, attempt.text)
                finishAnswer(attempt, if (r.ok) null else r.error ?: MagiBundle.msg("common.noreason"))
            }
        }

        private fun finishAnswer(attempt: dev.sayaya.magi.ide.usecase.AnswerDrafts.Attempt, error: String?) = SwingUtilities.invokeLater {
            if (closing.get() || project.isDisposed) return@invokeLater
            val outcome = answerTransitions.complete(attempt, error, currentSendSession(), input.text)
            if (!outcome.handled) return@invokeLater
            applyAnswerTransition(outcome.transition)
        }

        /**
         * 프롬프트 단추 하나. [act] 의 답을 **버리지 않는다.**
         *
         * 버리고 있었다. `(Companion) -> Unit` 이라 `allow`·`deny`·`always`·`answer` 가 돌려주는
         * [Response] 가 통째로 사라졌고, 데몬이 거절해도 화면은 다시 그리고 말았다 — 사람이 누른
         * 것이 갔는지 안 갔는지 알 방법이 없는, **눌러도 아무 일도 안 나는 창**이었다. 같은 파일의
         * `say()` 는 처음부터 "안 갔다"를 보고했다. 한 창이 한 동사는 보고하고 나머지 넷은 삼켰다.
         *
         * 이게 지금 더 중요한 이유. 코어의 거절 문구가 **없음의 사유를 못 가른다** — 종류가 어긋난
         * 답도 MagiBundle.msg("chat.gone")로 온다(`internal/app/app.go` 의 `RespondQuestion`). 그 문장을 고치는 일이
         * 논의 중인데, 받는 쪽이 버리고 있으면 고쳐 봐야 아무 데도 안 닿는다.
         */
        private fun add(label: String, act: (Companion) -> Response) {
            buttons.add(JButton(label).apply {
                addActionListener {
                    onDaemon { c ->
                        val r = act(c)
                        // 성공이 지운다 — say 하나에만 걸면 만료 프롬프트의 "안 갔다"가 다음
                        // 성공 뒤에도 지금 것처럼 서 있는다(이 유닛이 없애려던 그 무늬).
                        if (r.ok) clearNotice() else report(MagiBundle.msg("common.notsent", r.error ?: MagiBundle.msg("common.noreason")))
                        redraw(c)
                    }
                }
            })
        }

        /**
         * 수준을 쓰는 **하나뿐인 문**. 자리가 라벨에서 제목표시줄로 갔고([title]), 문이 하나에
         * [Level] 만 받는 규칙은 그대로다 — 문이 여럿이면 타입은 그중 하나만 지킨다
         * (`SourceTextTest`). 라벨 시절의 수준 색은 여기서 끝났다: 제목은 IDE 의 글자라 색을
         * 못 받는데, 색은 원래 글자를 대신하지 않는 보조였으니 잃는 것은 보조뿐이다.
         */
        private fun say(l: Level) {
            // 사람이 할 일이 생기는 못-닿음만 점으로 올린다(§0.5-7: 무통보 무동작 금지).
            // 나머지 수준은 상태 표시줄과 링크 점이 이미 말한다.
            if (l is Level.Unreachable) mood(Look.error, "✕", l.why, Phase.Disconnected)
        }
    }
}

/**
 * 살아 있는 창을 찾는 길. 액션이 전사에서 쌓인 것을 물어야 하는데, 그 자료는 창이 들고 있고
 * 창은 게으르게 만들어진다.
 *
 * **`companion object` 가 아니라 이름 있는 객체다.** 처음엔 `MagiToolWindow` 안에 companion 으로
 * 뒀는데, 그러면 코틀린이 만드는 `MagiToolWindow.Companion` 이 **usecase 의 `Companion` 클래스를
 * 가린다** — 같은 파일이 그 클래스를 쓰고 있어서 그 자리들이 통째로 컴파일을 못 했다. 도메인에
 * `Companion` 이라는 이름이 있는 한 이 파일에 companion object 를 두면 안 된다.
 *
 * `WeakHashMap` **만으로는 안 놓아준다.** 값인 [MagiToolWindow.View] 가 자기 키인 `Project` 를
 * 필드로 들고 있어서 키가 값에서 강하게 닿고, 그러면 엔트리가 영영 안 걷힌다 — WeakHashMap 의
 * 고전적인 오용이다. 여기 주석은 한때 그 반대를 적어 두고 있었다. 실제로 놓아주는 것은
 * [MagiToolWindow.View.dispose] 가 부르는 [remove] 이고, 약한 키는 그것이 못 돌았을 때를 위한
 * 둘째 줄이다.
 *
 * 그리고 **없으면 null 을 준다** — 액션이 "창이 아직 안 열렸다"고 말할 수 있어야 하고, 빈 답을
 * 내면 "이 파일은 아무도 안 건드렸다"와 구분이 안 된다.
 */
/**
 * 대화 하나를 하단 독의 **고정 탭**으로 연다.
 *
 * 기어 메뉴의 세션 피커가 하던 일을 여기로 꺼냈다. 부르는 데가 둘이 됐기 때문이다 — 피커와,
 * 「계획」 판의 서브에이전트 줄. 두 벌로 두면 한쪽만 고쳐지고, 그 한쪽이 스트림을 안 닫는
 * 쪽이면 새는 것은 화면이 아니라 소켓이다(이 창이 이미 한 번 겪은 결함).
 *
 * 이미 그 대화의 탭이 열려 있으면 **새로 만들지 않고 그것을 고른다.** 탭을 세션 id 로 알아보는
 * 것이지 이름으로 알아보지 않는다: 이름은 id 의 꼬리 여섯 자라 서로 다른 두 대화가 같은 이름을
 * 달 수 있고, 그때 이름으로 찾으면 남의 탭을 고른다.
 */
internal object MagiTabs {
    private val SID = com.intellij.openapi.util.Key.create<String>("magi.tab.session")

    fun open(project: Project, sid: String, label: String) {
        val tw = com.intellij.openapi.wm.ToolWindowManager.getInstance(project)
            .getToolWindow("magi") ?: return
        tw.activate({
            val cm = tw.contentManager
            cm.contents.firstOrNull { it.getUserData(SID) == sid }?.let {
                cm.setSelectedContent(it)
                return@activate
            }
            val tab = MagiToolWindow.View(project, pinned = sid)
            val content = ContentFactory.getInstance().createContent(tab.root, label, false)
            content.isCloseable = true
            content.putUserData(SID, sid)
            // 탭이 닫히면 스트림도 닫힌다 — 고아 스트림 금지.
            com.intellij.openapi.util.Disposer.register(content, tab)
            cm.addContent(content)
            cm.setSelectedContent(content)
            tab.refresh()
        }, true)
    }
}

internal object MagiWindows {
    private val live = java.util.WeakHashMap<Project, MagiToolWindow.View>()
    fun put(project: Project, view: MagiToolWindow.View) = synchronized(live) { live[project] = view }
    fun of(project: Project): MagiToolWindow.View? = synchronized(live) { live[project] }
    fun remove(project: Project) = synchronized(live) { live.remove(project) }
}
