# CLIVM L1 App Bridge

Use a debug build on an isolated test guest. Both examples listen on guest loopback
at port 7332. Route that port through the device adapter's private transport.
The bridge has no authentication. Keep it off LAN, relay and share routes.
Any process with access to the listener can invoke registered handlers.

Send a single JSON-RPC 2.0 request per HTTP/1.1 `POST /__clivm/rpc` with
`Content-Type: application/json`, Content-Length and a UTF-8 body up to 1 MiB.
Use numeric IDs, object params and no notifications. Return HTTP 200 with the
same ID and either an object result or an error. The Go client limits replies
to 8 MiB and times out after five seconds. It never retries mutations.

```json
{"jsonrpc":"2.0","id":1,"method":"fixture.verify","params":{"name":"empty"}}
{"jsonrpc":"2.0","id":1,"result":{"verified":false,"detail":"one row remains"}}
{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Unsupported method"}}
```

The last two lines show alternative replies. Use -32602 for invalid params,
-32000 for app failures. An unmet verification returns a successful RPC with
`verified=false`. Omit credentials, query contents and row data from errors.

| Method | Params | Result |
| --- | --- | --- |
| ping | `{}` | `{"ok":true}` |
| capabilities | `{}` | `{"capabilities":{"kv.get":{"status":"available"}}}` |
| fixture.apply | `{"name":"empty","params":{}}` | `{"applied":true,"detail":"cleared"}` |
| fixture.verify | `{"name":"empty"}` | `{"verified":true,"detail":"0 rows"}` |
| sql.query | `{"db_name":"main","query":"SELECT count(*) AS n FROM items"}` | `{"rows":[{"n":0}]}` |
| kv.get | `{"namespace":"prefs","key":"theme"}` | `{"found":true,"value":"dark"}` |
| clock.freeze | `{"freeze_at":"2026-01-01T00:00:00Z"}` | `{"current_time":"2026-01-01T00:00:00Z"}` |
| clock.advance | `{"advance_ms":1000}` | `{"current_time":"2026-01-01T00:00:01Z"}` |
| events.drain | `{"epoch":3,"since":5}` | `{"cursor":6,"events":[{"seq":6,"epoch":3,"timestamp":"2026-01-01T00:00:01Z","category":"network","summary":"GET /items 200","attribution":"direct","action_id":"a1"}]}` |

## Wiring an app

Copy the relevant file and retain the bridge during the debug session. Swift
requires the DEBUG compilation condition and Network.framework. Android uses
the debug source set, the debuggable flag and the INTERNET manifest permission.
Create the Android instance on a worker thread and call `close()` at shutdown.
The examples below expose a single test preference. Add methods by registering
handlers with the parameter and result objects above. Only register supported
methods. Both snippets implement ping and capability discovery automatically.

```swift
#if DEBUG
let bridge = try CLIVMAppBridge(handlers: [
    "kv.get": { p in
        guard p["namespace"] as? String == "prefs", p["key"] as? String == "theme",
              let theme = UserDefaults.standard.string(forKey: "theme")
        else { return ["found": false] }
        return ["found": true, "value": theme]
    }
])
#endif
```

```kotlin
val prefs = context.getSharedPreferences("prefs", 0)
val bridge = clivm.CLIVMAppBridge(context, mapOf(
    "kv.get" to { p ->
        val theme = if (p.optString("namespace") == "prefs" && p.optString("key") == "theme")
            prefs.getString("theme", null) else null
        org.json.JSONObject().put("found", theme != null).put("value", theme)
    }
))
```

Handlers run serially on a background queue. Use the app's own transaction
and synchronization boundaries. Map database names to approved read-only
connections, enforce read-only access in the database, and bound row counts.
A missing key returns `found=false`. A stored null returns `found=true` with
a JSON null. Business code must read the injected clock. Keep timestamps in
RFC 3339 UTC and leave the device clock unchanged.

Drain only the requested epoch in strictly increasing sequence after `since`.
Return an empty array and the unchanged cursor when idle. Preserve action IDs
from actual app instrumentation. Report indirect attribution honestly using
`correlated`, `temporal`, `background` or `unknown`. Redact event fields at source.
