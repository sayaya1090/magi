package dev.sayaya.magi.ide.transport

import java.nio.file.Path
import kotlin.system.exitProcess

/**
 * 이 플러그인의 A2A 클라이언트를 실제 문에 대고 돌리는 탐침 — `cmd/magi/a2aeditor_test.go` 가 2단계의 루프백 문과
 * 진짜 컴패니언을 띄우고 이것을 JVM 으로 실행한다. VS Code 쪽 `out/live/a2a_probe.js` 와 같은 줄 규약이다.
 *
 * 환경: A2A_URL(엔드포인트), A2A_CFG(`fleet-key.pem`·`fleet-cert.pem` 이 있는 디렉터리), A2A_PIN(문의 지문; 없으면
 * 이 기계 자신의 것), A2A_ACTION(list | hand), A2A_TEXT. 출력은 사실마다 한 줄. 성공 0, 거절 2.
 */
object A2AProbe {
    @JvmStatic
    fun main(args: Array<String>) {
        println("runtime java=${System.getProperty("java.version")} vendor=${System.getProperty("java.vendor")}")
        val id = A2AClient.identity(Path.of(System.getenv("A2A_CFG").orEmpty()))
            ?: run { println("error no identity"); exitProcess(2) }
        val cl = A2AClient(System.getenv("A2A_URL").orEmpty(), id, System.getenv("A2A_PIN")?.takeIf { it.isNotBlank() } ?: id.fingerprint)
        val code = try {
            if ((System.getenv("A2A_ACTION") ?: "list") == "list") {
                cl.list(); println("ok"); 0
            } else {
                val seen = Seen()
                val s = cl.send(System.getenv("A2A_TEXT") ?: "probe", "— asked by probe", false)
                val first = s.next() ?: throw IllegalStateException("the door closed the stream before the work was taken")
                seen.event(first)
                println("taken ${seen.id}")
                val closing = A2AClient.follow(cl, seen, "design", {}, { false }, first = {
                    s.use { while (true) seen.event(it.next() ?: break) }
                })
                val h = seen.handover()
                when {
                    closing != null -> { println("stopped $closing"); 2 }
                    h.done -> { println("answer ${h.answer}"); 0 }
                    else -> { println("stopped ${h.news.orEmpty()}"); 2 }
                }
            }
        } catch (e: Exception) {
            println("error ${A2AClient.explain(e, "design") ?: (e.message ?: e.toString())}")
            2
        }
        System.out.flush()
        exitProcess(code)
    }
}
