# Protocol for endpoints without tool calling

The endpoint you are talking to does not support function calling, so the tools
are invoked through JSON in the message body. Answer with **one JSON object and
nothing else** on every turn.

To call a tool:

```json
{"tool": "query_logs", "arguments": {"query": "{service_name=\"mail01\"} |= \"550\"", "limit": 50}}
```

The tool result arrives in the next user message as `{"tool_result": "..."}`.

When you are finished, return the final answer object described in your
instructions, either bare or wrapped:

```json
{"final": { "diagnosis": { ... }, "telemetry_review": { ... } }}
```

Never mix prose with the JSON object.
