package dev.sayaya.magi.ide.transport

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.nio.file.Files

/**
 * A2A 로 건네는 위임의 클라이언트 쪽(제안서 §5 3단계). 실제 루프백 문에 대한 mTLS 는 Go 시험
 * `cmd/magi/a2aeditor_test.go` 가 [A2AProbe] 로 잰다.
 */
class A2AClientTest {
    private fun obj(s: String): JsonObject = Json.parseToJsonElement(s).jsonObject

    @Test
    fun `플래그는 코어가 읽는 그대로 읽고 기본은 꺼짐이다`() {
        assertFalse(A2AClient.on { null })
        assertFalse(A2AClient.on { "" })
        assertFalse(A2AClient.on { "0" })
        listOf("1", "true", "ON", "yes").forEach { v -> assertTrue(A2AClient.on { v }, v) }
    }

    @Test
    fun `엔드포인트는 레코드의 a2a 가 먼저, 없으면 루프백 문의 주소 파일, 둘 다 없으면 옛 길`() {
        val dir = Files.createTempDirectory("a2a")
        val sock = dir.resolve("daemon-design-abc.sock")
        assertNull(A2AClient.endpointOf(sock, dir), "문이 없으면 null — 소켓 hand 로 간다")
        Files.writeString(dir.resolve("fleet-listen.addr"), "127.0.0.1:4321\n")
        assertEquals("https://127.0.0.1:4321/a2a/daemon-design-abc", A2AClient.endpointOf(sock, dir))
        Files.writeString(dir.resolve("daemon-design-abc.sock.session"), """{"session":"s","a2a":"https://127.0.0.1:9/a2a/daemon-design-abc"}""")
        assertEquals("https://127.0.0.1:9/a2a/daemon-design-abc", A2AClient.endpointOf(sock, dir))
        assertNull(A2AClient.reach(sock, dir) { null }, "플래그가 꺼져 있으면 엔드포인트가 있어도 옛 길")
        assertNull(A2AClient.reach(sock, dir) { "1" }, "신원이 없으면 옛 길")
    }

    /**
     * `CompanionTest` 의 「건넨 일의 지금은 넷이 갈라져 온다」를 A2A 경로로 옮긴 것. 스트림이 같은 [Handover]
     * 로 접혀야 같은 분기(PlanToolWindow 의 paint)가 두 와이어를 그린다 — 추락을 빈 답으로 접으면 안 된다.
     */
    @Test
    fun `A2A 로 건넨 일의 지금도 넷이 갈라져 온다 — 뭉치면 추락이 빈 답으로 보인다`() {
        val a = Seen()
        a.event(obj("""{"task":{"id":"r1","status":{"state":"TASK_STATE_WORKING"}}}"""))
        assertEquals("r1", a.id)
        assertFalse(a.handover().done || a.handover().over, "진행 중은 끝이 아니다")
        a.event(obj("""{"artifactUpdate":{"taskId":"r1","artifact":{"artifactId":"r1-answer","name":"answer","parts":[{"text":"됐다 — 여기"}]}}}"""))
        a.event(obj("""{"statusUpdate":{"taskId":"r1","status":{"state":"TASK_STATE_COMPLETED"}}}"""))
        val b = Seen()
        b.task(obj("""{"id":"r2","status":{"state":"TASK_STATE_FAILED","message":{"parts":[{"text":"저쪽이 추락했다"}]}}}"""))
        val ha = a.handover(); val hb = b.handover()
        assertTrue(ha.done && ha.answer == "됐다 — 여기")
        assertTrue(hb.over && hb.news == "저쪽이 추락했다" && !hb.done, "over 와 done 은 다른 사실이다")
    }

    private fun failure(code: Int, reason: String, message: String) =
        A2AClient.failureOf(obj("""{"code":$code,"message":"$message","data":[{"@type":"x","reason":"$reason","domain":"magi"}]}"""), 200)

    /** D5 거절은 상대 문장 그대로, D4 안내는 할 일을 말하고 재시도하지 않는다(§5.2). PlanToolWindow.kt:839-843 의 자리. */
    @Test
    fun `문 오류는 §5_2 가 약속한 문장이 된다`() {
        assertEquals("design has 8 waiting already",
            A2AClient.explain(failure(-32004, "MAGI_COMPANION_REFUSED", "design has 8 waiting already"), "design"))
        assertTrue(A2AClient.explain(A2AClient.Failure(null, "", "HTTP 404", 404), "design")!!.contains("no /a2a path"))
        assertTrue(A2AClient.explain(failure(-32603, "MAGI_RESTART_REQUIRED", "x"), "design")!!.contains("Restart design — this was not retried"))
        assertTrue(A2AClient.explain(failure(-32601, "MAGI_UPGRADE_REQUIRED", "x"), "design")!!.contains("not retried"))
        assertNull(A2AClient.explain(java.io.IOException("reset"), "design"), "끊긴 링크는 마지막이 아니다")
    }

    private class Scripted(
        val onSubscribe: (Int, (JsonObject) -> Unit) -> Unit,
        val onGet: () -> JsonObject = { JsonObject(emptyMap()) },
    ) : A2AFollowed {
        var subscribes = 0; var gets = 0
        override fun subscribe(id: String, each: (JsonObject) -> Unit) = onSubscribe(++subscribes, each)
        override fun get(id: String): JsonObject { gets++; return onGet() }
    }

    private fun working() = Seen().apply { task(obj("""{"id":"t1","status":{"state":"TASK_STATE_WORKING"}}""")) }

    @Test
    fun `끊긴 스트림은 다시 붙고 첫 이벤트는 지금의 태스크다`() {
        val s = working()
        val cl = Scripted({ _, each ->
            each(obj("""{"task":{"id":"t1","status":{"state":"TASK_STATE_WORKING"}}}"""))
            each(obj("""{"artifactUpdate":{"taskId":"t1","artifact":{"name":"answer","parts":[{"text":"green"}]}}}"""))
            each(obj("""{"statusUpdate":{"taskId":"t1","status":{"state":"TASK_STATE_COMPLETED"}}}"""))
        })
        val closing = A2AClient.follow(cl, s, "design", {}, { false }, first = { throw java.io.IOException("reset") }, sleep = {})
        assertNull(closing)
        assertEquals(1, cl.subscribes)
        assertEquals("green", s.handover().answer)
    }

    @Test
    fun `아무도 구독하지 않는 사이 끝난 일은 GetTask 로 읽는다`() {
        val s = working()
        val cl = Scripted({ _, _ -> throw failure(-32004, "UNSUPPORTED_OPERATION", "ended") }, {
            obj("""{"id":"t1","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"name":"answer","parts":[{"text":"chart drawn"}]}]}""")
        })
        assertNull(A2AClient.follow(cl, s, "design", {}, { false }, sleep = {}))
        assertEquals(1, cl.gets)
        assertEquals("chart drawn", s.handover().answer)
    }

    @Test
    fun `태스크를 잊은 컴패니언은 대기를 끝내고 재시작 안내는 재시도하지 않는다`() {
        val gone = Scripted({ _, _ -> throw failure(-32001, "TASK_NOT_FOUND", "no task") })
        assertTrue(A2AClient.follow(gone, working(), "design", {}, { false }, sleep = {})!!.contains("restarted"))
        assertEquals(1, gone.subscribes)
        val old = Scripted({ _, _ -> throw failure(-32603, "MAGI_RESTART_REQUIRED", "x") })
        assertTrue(A2AClient.follow(old, working(), "design", {}, { false }, sleep = {})!!.contains("Restart design"))
        assertEquals(1, old.subscribes)
    }
}
