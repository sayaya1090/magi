package dev.sayaya.magi.ide.transport

import dev.sayaya.magi.ide.model.Handover
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonArray
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.intOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.put
import java.io.BufferedReader
import java.io.InputStream
import java.io.InputStreamReader
import java.net.Socket
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.file.Files
import java.nio.file.Path
import java.security.KeyFactory
import java.security.KeyStore
import java.security.MessageDigest
import java.security.PrivateKey
import java.security.cert.CertificateException
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.spec.PKCS8EncodedKeySpec
import java.time.Duration
import java.util.Base64
import java.util.concurrent.atomic.AtomicLong
import javax.net.ssl.KeyManagerFactory
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLEngine
import javax.net.ssl.SSLParameters
import javax.net.ssl.X509ExtendedTrustManager

/**
 * 컴패니언의 A2A 엔드포인트로 일을 건네는 클라이언트(제안서 §5 3단계, `MAGI_A2A` 아래, 기본 꺼짐).
 *
 * IDE 는 이 기계의 컴패니언에게만 건네므로(시야 행은 대상이 아니다) 필요한 문은 계정의 루프백 문 하나다.
 * 이 기계의 신원(`fleet-key.pem`·`fleet-cert.pem`)을 클라이언트 인증서로 내고, 문의 키 — 역시 이 기계의
 * 키(D2) — 를 지문으로 고정한다.
 *
 * JVM 쪽 방법은 0단계에서 잰 그대로다(§5.3 (a)): `KeyFactory.getInstance("Ed25519")` 로 PKCS#8 키를 읽어
 * 메모리 PKCS12 키스토어에 넣고, `java.net.http.HttpClient` + 지문만 보는 [X509ExtendedTrustManager].
 * 키스토어 파일은 만들지 않는다.
 *
 * IntelliJ 를 모르므로 `:core:test` 가 그대로 돌리고, 실제 루프백 문에 대한 mTLS 는 Go 시험
 * `cmd/magi/a2aeditor_test.go` 가 [A2AProbe] 로 잰다.
 */
class A2AClient(val url: String, private val id: Identity, private val pin: String = id.fingerprint) : A2AFollowed {

    /** 이 기계의 신원. */
    class Identity(val key: PrivateKey, val cert: X509Certificate) {
        val fingerprint: String = fingerprintOf(cert)
    }

    /** 문이 돌려준 실패: JSON-RPC 오류, 또는 `/a2a` 가 없는 문의 HTTP 상태. */
    class Failure(val code: Int?, val reason: String, message: String, val status: Int) : Exception(message)

    private val http: HttpClient = HttpClient.newBuilder()
        .sslContext(sslContext())
        .sslParameters(SSLParameters().apply { protocols = arrayOf("TLSv1.3") })
        .version(HttpClient.Version.HTTP_1_1)
        .connectTimeout(Duration.ofSeconds(10))
        .build()

    private fun sslContext(): SSLContext {
        val pw = CharArray(0)
        val ks = KeyStore.getInstance("PKCS12").apply {
            load(null, null)
            setKeyEntry("magi", id.key, pw, arrayOf(id.cert))
        }
        val kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm()).apply { init(ks, pw) }
        return SSLContext.getInstance("TLSv1.3").apply { init(kmf.keyManagers, arrayOf(Pinned(pin, url)), null) }
    }

    /**
     * 문의 키만 본다. 자체서명 인증서라 이름도 발급자도 뜻이 없다 — 비교하는 것은 공개키다(`identity.VerifyAdmitted`).
     * 확장 TrustManager 라 호스트 이름 검사도 이것의 몫이고, 하지 않는 것이 의도다.
     */
    private class Pinned(private val pin: String, private val url: String) : X509ExtendedTrustManager() {
        private fun check(chain: Array<out X509Certificate>?) {
            val got = chain?.firstOrNull()?.let { fingerprintOf(it) } ?: ""
            if (got != pin) throw CertificateException("the door at $url is ${got.ifEmpty { "nobody" }}, not $pin")
        }
        override fun checkServerTrusted(chain: Array<out X509Certificate>?, authType: String?) = check(chain)
        override fun checkServerTrusted(chain: Array<out X509Certificate>?, authType: String?, socket: Socket?) = check(chain)
        override fun checkServerTrusted(chain: Array<out X509Certificate>?, authType: String?, engine: SSLEngine?) = check(chain)
        override fun checkClientTrusted(chain: Array<out X509Certificate>?, authType: String?) = throw CertificateException("a client, not a server")
        override fun checkClientTrusted(chain: Array<out X509Certificate>?, authType: String?, socket: Socket?) = throw CertificateException("a client, not a server")
        override fun checkClientTrusted(chain: Array<out X509Certificate>?, authType: String?, engine: SSLEngine?) = throw CertificateException("a client, not a server")
        override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
    }

    /** 열린 응답 하나 — SSE 면 이벤트를 하나씩, 아니면 한 번에 읽는다. */
    class Opened internal constructor(private val body: InputStream, private val sse: Boolean, private val status: Int) : AutoCloseable {
        private val reader = BufferedReader(InputStreamReader(body, Charsets.UTF_8))
        private var spent = false

        /** 다음 이벤트의 `result`, 끝이면 null. 오류 이벤트는 [Failure] 로 던진다. */
        fun next(): JsonObject? {
            if (!sse) {
                if (spent) return null
                spent = true
                return result(reader.readText())
            }
            val data = mutableListOf<String>()
            while (true) {
                val line = reader.readLine() ?: return null
                when {
                    line.isEmpty() -> if (data.isNotEmpty()) return result(data.joinToString("\n"))
                    line.startsWith("data:") -> data += line.removePrefix("data:").removePrefix(" ")
                }
            }
        }

        private fun result(text: String): JsonObject {
            val msg = runCatching { Json.parseToJsonElement(text).jsonObject }.getOrNull()
                ?: throw Failure(null, "", "not JSON-RPC (HTTP $status)", status)
            (msg["error"] as? JsonObject)?.let { throw failureOf(it, status) }
            return msg["result"] as? JsonObject ?: JsonObject(emptyMap())
        }

        override fun close() { runCatching { body.close() } }
    }

    /** 호출 하나를 보내고 열린 응답을 돌려준다. 본문은 핸드셰이크(지문 확인)가 끝난 뒤에야 나간다. */
    fun open(method: String, params: JsonObject): Opened {
        val body = buildJsonObject {
            put("jsonrpc", "2.0"); put("id", ids.incrementAndGet()); put("method", method); put("params", params)
        }.toString()
        val req = HttpRequest.newBuilder(URI.create(url))
            .header("Content-Type", "application/json")
            .header("Accept", "text/event-stream, application/json")
            .header("A2A-Version", VERSION)
            // 모든 호출에: 문은 컴패니언이 답하는 여섯 메서드 전부에서 looking 확장을 본다(2단계 메모).
            .header("A2A-Extensions", LOOKING_EXTENSION)
            .POST(HttpRequest.BodyPublishers.ofString(body))
            .build()
        val res = http.send(req, HttpResponse.BodyHandlers.ofInputStream())
        if (res.statusCode() == 404) {
            res.body().close()
            throw Failure(null, "", "$method: HTTP 404", 404)
        }
        val sse = res.headers().firstValue("Content-Type").orElse("").startsWith("text/event-stream")
        return Opened(res.body(), sse, res.statusCode())
    }

    /** 일을 건네고 그 스트림을 연다(SendStreamingMessage). 첫 이벤트가 태스크다. */
    fun send(text: String, label: String, looking: Boolean): Opened = open("SendStreamingMessage", buildJsonObject {
        put("message", buildJsonObject {
            put("messageId", "jetbrains-${System.nanoTime()}-${ids.incrementAndGet()}")
            put("role", "ROLE_USER")
            put("parts", buildJsonArray { add(buildJsonObject { put("text", text) }) })
            put("metadata", buildJsonObject {
                put(LOOKING_EXTENSION, buildJsonObject { put("looking", looking) })
                put(LABEL_KEY, label)
            })
            put("extensions", buildJsonArray { add(JsonPrimitive(LOOKING_EXTENSION)) })
        })
    })

    override fun subscribe(id: String, each: (JsonObject) -> Unit) {
        open("SubscribeToTask", buildJsonObject { put("id", id) }).use { s ->
            while (true) each(s.next() ?: return)
        }
    }

    override fun get(id: String): JsonObject =
        open("GetTask", buildJsonObject { put("id", id) }).use { it.next() ?: JsonObject(emptyMap()) }

    /** 아무것도 건네지 않는 호출 — 연결 확인용. */
    fun list(): JsonObject = open("ListTasks", JsonObject(emptyMap())).use { it.next() ?: JsonObject(emptyMap()) }

    companion object {
        /** `internal/adapter/a2a/wire.go` 의 값 — 양쪽에 철자 하나씩. */
        const val VERSION = "1.0"
        const val LOOKING_EXTENSION = "https://github.com/sayaya1090/magi/a2a/ext/looking/v1"
        const val LABEL_KEY = "magiLabel"

        private val ids = AtomicLong()

        /** 코어가 읽는 그대로(`cmd/magi/a2adoor.go` 의 a2aOn). */
        fun on(env: (String) -> String? = { System.getenv(it) }): Boolean =
            env("MAGI_A2A")?.trim()?.lowercase() in setOf("1", "true", "on", "yes")

        /** 인증서 공개키의 지문, 코어의 모양(`identity.FingerprintOf`: SPKI 의 SHA-256, 패딩 없는 base64). */
        fun fingerprintOf(cert: X509Certificate): String =
            "SHA256:" + Base64.getEncoder().withoutPadding()
                .encodeToString(MessageDigest.getInstance("SHA-256").digest(cert.publicKey.encoded))

        /** 설정 디렉터리의 이 기계 신원, 또는 null. 키는 PKCS#8 PEM(`identity.create`). */
        fun identity(configDir: Path): Identity? = runCatching {
            val pem = Files.readString(configDir.resolve("fleet-key.pem"))
            val der = Base64.getMimeDecoder().decode(
                pem.lineSequence().filterNot { it.startsWith("-----") }.joinToString(""))
            val key = KeyFactory.getInstance("Ed25519").generatePrivate(PKCS8EncodedKeySpec(der))
            val cert = Files.newInputStream(configDir.resolve("fleet-cert.pem")).use {
                CertificateFactory.getInstance("X.509").generateCertificate(it) as X509Certificate
            }
            Identity(key, cert)
        }.getOrNull()

        /**
         * 이 기계 컴패니언의 A2A 엔드포인트, 없으면 null(옛 길).
         *
         * 레코드(`<소켓>.session` 의 `a2a`, 데몬이 광고하는 URL)가 먼저, 없으면 루프백 문의 주소 파일.
         */
        fun endpointOf(socket: Path, configDir: Path): String? {
            runCatching {
                val rec = Json.parseToJsonElement(Files.readString(Path.of("$socket.session"))).jsonObject
                (rec["a2a"] as? JsonPrimitive)?.contentOrNull?.takeIf { it.startsWith("https://") }?.let { return it }
            }
            return runCatching {
                Files.readString(configDir.resolve("fleet-listen.addr")).trim().takeIf { it.isNotEmpty() }
                    ?.let { "https://$it/a2a/${socket.fileName.toString().removeSuffix(".sock")}" }
            }.getOrNull()
        }

        /** 플래그가 켜져 있고 엔드포인트와 신원이 다 있을 때만 클라이언트를 준다. 아니면 옛 길이다. */
        fun reach(socket: Path, configDir: Path, env: (String) -> String? = { System.getenv(it) }): A2AClient? {
            if (!on(env)) return null
            val url = endpointOf(socket, configDir) ?: return null
            val id = identity(configDir) ?: return null
            return A2AClient(url, id)
        }

        internal fun failureOf(err: JsonObject, status: Int): Failure {
            val code = (err["code"] as? JsonPrimitive)?.intOrNull
            val reason = (err["data"] as? JsonArray)?.firstNotNullOfOrNull {
                ((it as? JsonObject)?.get("reason") as? JsonPrimitive)?.contentOrNull
            } ?: ""
            val message = (err["message"] as? JsonPrimitive)?.contentOrNull ?: ""
            return Failure(code, reason, message, status)
        }

        /**
         * 문 오류를 사람이 읽을 문장으로, 그리고 그것이 마지막인지(null 이면 끊긴 링크 — 마지막이 아니다).
         *
         * D4·D5(§5.2 신→구 칸): 거절은 상대 문장 그대로. `/a2a` 가 없는 문(404), 이쪽 메서드를 옛 것이라 하는 문,
         * 재시작 안 한 컴패니언 앞의 문은 어느 쪽이 낡았는지와 할 일을 말하고, 재시도하지 않는다.
         */
        fun explain(e: Throwable, who: String): String? {
            if (e !is Failure) return null
            if (e.status == 404) return "$who's door has no /a2a path: its magi is older than A2A (or was started " +
                "without MAGI_A2A). Upgrade magi there — this was not retried."
            return when (e.reason) {
                "MAGI_COMPANION_REFUSED" -> e.message
                "MAGI_UPGRADE_REQUIRED" -> "$who and this IDE's magi do not hand work to each other (${e.message}). " +
                    "Upgrade magi so both are the same version — this was not retried."
                "MAGI_RESTART_REQUIRED" -> "$who is running a magi older than the door in front of it, and cannot " +
                    "take work this way until it is restarted. Restart $who — this was not retried."
                else -> null
            }
        }

        const val RETRY_FIRST_MS = 5_000L
        const val RETRY_SLOWEST_MS = 120_000L

        /**
         * 태스크 하나를 끝까지 따른다: 스트림을 읽고, 끊기면 SubscribeToTask 로 다시 붙고(첫 이벤트가 스냅숏),
         * 그 사이 끝난 일은 GetTask 로 읽는다. 끝나면 null, 태스크가 말하지 않은 끝(잊혔다, 문이 낡았다)이면
         * 그 문장을 돌려준다. [stopped] 가 참이 되면 멈춘다.
         */
        fun follow(
            cl: A2AFollowed, seen: Seen, who: String, heard: () -> Unit, stopped: () -> Boolean,
            first: (() -> Unit)? = null, sleep: (Long) -> Unit = { Thread.sleep(it) },
        ): String? {
            first?.let { runCatching { it() } }
            if (seen.ended) return null
            var wait = 0L
            while (!stopped()) {
                if (wait > 0) sleep(wait)
                wait = minOf(maxOf(wait * 2, RETRY_FIRST_MS), RETRY_SLOWEST_MS)
                if (stopped()) return null
                try {
                    cl.subscribe(seen.id) { seen.event(it); heard(); wait = 0 }
                    if (seen.ended) return null
                } catch (e: Failure) {
                    when (e.reason) {
                        "UNSUPPORTED_OPERATION" -> {
                            // 아무도 구독하지 않는 사이 끝났다 — 끝난 태스크는 구독되지 않으니(명세 3.1.6) GetTask 가 말한다.
                            runCatching { seen.task(cl.get(seen.id)); heard() }
                            if (seen.ended) return null
                        }
                        "TASK_NOT_FOUND" ->
                            return "$who has no record of this request any more — it restarted, and what it was doing was not finished."
                        else -> explain(e, who)?.let { return it }
                    }
                } catch (_: Exception) {
                    // 끊긴 링크: 다음 시도에서 다시 붙는다.
                }
            }
            return null
        }
    }
}

/** [A2AClient.follow] 가 쓰는 두 호출 — 시험이 각본대로 답하게 하려고 따로 둔다. */
interface A2AFollowed {
    /** 스트림이 끝날 때까지 이벤트마다 [each] 를 부르고 돌아온다. 스트림을 열기 전 오류는 [A2AClient.Failure]. */
    fun subscribe(id: String, each: (JsonObject) -> Unit)
    fun get(id: String): JsonObject
}

/**
 * 한 태스크에 대해 들은 것 — 스트림 이벤트를 `hand-state` 가 싣던 [Handover] 모양으로 접는다(코어 TaskOf/Follow 의 역).
 * 그래서 두 와이어를 같은 분기가 그린다.
 */
class Seen {
    @Volatile var id = ""; private set
    @Volatile var state = ""; private set
    @Volatile var news = ""; private set
    @Volatile var answer = ""; private set

    fun task(t: JsonObject) {
        (t["id"] as? JsonPrimitive)?.contentOrNull?.let { id = it }
        (t["status"] as? JsonObject)?.let { status(it) }
        (t["artifacts"] as? JsonArray)?.forEach { (it as? JsonObject)?.let(::artifact) }
    }

    fun event(ev: JsonObject) {
        (ev["task"] as? JsonObject)?.let { task(it); return }
        ((ev["artifactUpdate"] as? JsonObject)?.get("artifact") as? JsonObject)?.let { artifact(it); return }
        ((ev["statusUpdate"] as? JsonObject)?.get("status") as? JsonObject)?.let { status(it) }
    }

    private fun status(s: JsonObject) {
        state = (s["state"] as? JsonPrimitive)?.contentOrNull ?: ""
        news = text((s["message"] as? JsonObject)?.get("parts"))
    }

    private fun artifact(a: JsonObject) {
        if ((a["name"] as? JsonPrimitive)?.contentOrNull == "answer") answer = text(a["parts"])
    }

    private fun text(parts: JsonElement?): String = (parts as? JsonArray).orEmpty()
        .mapNotNull { ((it as? JsonObject)?.get("text") as? JsonPrimitive)?.contentOrNull }
        .filter { it.isNotEmpty() }.joinToString("\n")

    val ended: Boolean get() = state in TERMINAL

    fun handover(): Handover = when (state) {
        "TASK_STATE_COMPLETED" -> Handover(done = true, answer = answer)
        "TASK_STATE_CANCELED" -> Handover(over = true, news = news.ifEmpty { "it was taken off their queue before it started" })
        in TERMINAL -> Handover(over = true, news = news)
        else -> Handover(news = news.ifEmpty { null })
    }

    private companion object {
        val TERMINAL = setOf("TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED")
    }
}
