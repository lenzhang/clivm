// Android: place in src/debug/java/clivm, and start from a debug-only initializer.
package clivm

import android.content.Context
import android.content.pm.ApplicationInfo
import java.io.Closeable
import java.io.InputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import kotlin.concurrent.thread
import org.json.JSONObject

class CLIVMAppBridge(
    context: Context,
    private val handlers: Map<String, (JSONObject) -> JSONObject>,
    port: Int = 7332
) : Closeable {
    private val server: ServerSocket

    init {
        check((context.applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE) != 0)
        server = ServerSocket(port, 4, InetAddress.getByName("127.0.0.1"))
        thread(name = "clivm-debug", isDaemon = true) {
            while (!server.isClosed) {
                val socket = try { server.accept() } catch (_: java.io.IOException) { break }
                runCatching { socket.use { serve(it) } }
            }
        }
    }

    override fun close() = server.close()

    private fun line(input: InputStream): String {
        val text = StringBuilder()
        while (text.length < 4096) {
            val c = input.read()
            require(c >= 0)
            if (c == 10) return text.toString().trimEnd('\r')
            text.append(c.toChar())
        }
        error("Header too long")
    }

    private fun serve(socket: Socket) {
        socket.soTimeout = 5000
        val input = socket.getInputStream().buffered()
        require(line(input) == "POST /__clivm/rpc HTTP/1.1")
        var size = 0
        var headers = 0
        while (true) {
            val header = line(input)
            if (header.isEmpty()) break
            require(++headers <= 64)
            if (header.startsWith("Content-Length:", ignoreCase = true)) {
                size = header.substringAfter(':').trim().toInt()
            }
        }
        require(size in 1..1048576)
        val data = ByteArray(size)
        java.io.DataInputStream(input).readFully(data)
        val body = rpc(String(data, Charsets.UTF_8)).toString().toByteArray(Charsets.UTF_8)
        val head = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n" +
            "Content-Length: ${body.size}\r\nConnection: close\r\n\r\n"
        socket.getOutputStream().apply {
            write(head.toByteArray(Charsets.US_ASCII))
            write(body)
            flush()
        }
    }

    private fun rpc(body: String): JSONObject {
        val reply = JSONObject().put("jsonrpc", "2.0").put("id", JSONObject.NULL)
        fun failure(code: Int, message: String) =
            reply.put("error", JSONObject().put("code", code).put("message", message))
        val req = try { JSONObject(body) } catch (_: Exception) { return failure(-32700, "Parse error") }
        if (req.opt("id") !is Number || req.optString("jsonrpc") != "2.0")
            return failure(-32600, "Invalid request")
        reply.put("id", req.get("id"))
        val params = req.optJSONObject("params") ?: return failure(-32602, "Invalid params")
        val method = req.optString("method")
        return try {
            val result = when (method) {
                "ping" -> JSONObject().put("ok", true)
                "capabilities" -> {
                    val caps = JSONObject()
                    handlers.keys.forEach { caps.put(it, JSONObject().put("status", "available")) }
                    JSONObject().put("capabilities", caps)
                }
                "fixture.apply", "fixture.verify", "sql.query", "kv.get",
                "clock.freeze", "clock.advance", "events.drain" -> {
                    val handle = handlers[method] ?: return failure(-32601, "Unsupported method")
                    handle(params)
                }
                else -> return failure(-32601, "Unknown method")
            }
            reply.put("result", result)
        } catch (_: Exception) { failure(-32000, "Handler failed") }
    }
}
