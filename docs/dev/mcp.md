# MCP server

PatchMan is an MCP server, so AI agents can use its tools. Code: `internal/mcp/`. The hosted server
serves `/api/mcp` per user and token, and the desktop app serves the same tools as `patchman-local`.

## How a tool works

- Tools are registered in `internal/mcp/server.go` with `reg` / `regCtx`, grouped by `register*`
  functions. A group is the unit of per-token permission (`internal/mcpscope`). `BuildServer` skips the
  groups a token doesn't allow, so the tool is neither listed nor callable.
- A tool usually calls the backend's own HTTP API in-process through `caller.callCtx`, which adds
  `X-PatchMan-Client: mcp`. So access control, audit and secret masking stay in the handlers, written
  once.
- Replies go through `compactReply` (`compact.go`). It caps a reply at **80 KB**
  (`maxReplyBytes`) by trimming the largest list, and `withNextStep` (`nextstep.go`) adds a `hint:`
  line for agents on common failures.

## Tool-list cost and lean mode

Every agent session pays for the tool list in context. `TestMeasureToolSurface` (`measure_test.go`,
run with `-v`) logs the numbers and fails when a budget is exceeded:

| What | Budget | Measured (2026-12-07) |
|---|---|---|
| Full `tools/list` | 116 KB | 115.2 KB (~29K tokens, 2026-12-16) |
| Instructions | 6 KB | 5.4 KB |
| Lean `tools/list` + lean instructions | 16 KB | 15.8 KB hosted, 15.1 KB desktop (~3.9K tokens) |
| Worst `find_tools` reply (default limit / limit 10) | 10 KB / 14 KB | 9.7 KB / 12.9 KB ("kafka lag": 3.7 KB) |

Raise a budget only on purpose. Annotations send only non-default hints (`hintsFor`): MCP's defaults are
readOnly false, destructive true, idempotent false, openWorld true.

**Lean mode** (`lean.go`) is opt-in per client: `?tools=lean` on the MCP URL, the
`X-PatchMan-Tools: lean` header, or the stdio bridge's `--lean` flag / `PATCHMAN_MCP_TOOLS=lean`
(Settings → MCP has a switch that adds them to the copied setups). The server still registers every
tool the token's scopes allow. A receiving middleware then:

- trims `tools/list` to `leanCore` (recall, remember, list_collections, get_request, send_http_request,
  run_saved_request) plus `find_tools` and `call_tool`;
- answers `find_tools(q)` by ranking every registered tool (name parts, then description words) and
  returning the top hits with their input schema, more names without one, and the connection or Git
  rules when those tools match;
- re-dispatches `call_tool(name, arguments)` to the real tool in the same session. The real tool's
  confirmation (elicitation), progress and scopes apply unchanged. A hidden tool also answers a direct
  call by its real name.

The server is stateless (rebuilt per request), so dynamic `enable_tools` + `tools/list_changed` isn't
possible; the proxy works on every client. `call_tool` is annotated as the worst case (destructive,
open-world), so a client's "always allow call_tool" covers every tool. PatchMan's own confirmation
still asks for destructive open-world tools when the client supports elicitation.

## Data reply shaping (`shape.go`)

Data tools register with `regShaped` and embed `shapeIn`, which adds a `detail` parameter:

| detail | What the agent gets |
|---|---|
| `compact` (default) | Long string values inside the result list cut at 300 chars (`…(+N chars)`), repeated log messages grouped (`repeat: N`), reply kept under 24 KB |
| `full` | Nothing cut or grouped; only the 80 KB hard cap applies |
| `summary` | Item count, columns and value distributions; no rows |

Rules:
- Whenever anything was left out, the reply carries one `truncated` string that says what was cut and the exact call that returns the rest. That call is the tool's own paging (DB `offset`/`limit`, ES `search_after`, data view `pitId` + `searchAfter`, Kafka `mode=offset`, Cloud Logging `pageToken`), or `detail=full`. Never cut silently.
- Compact defaults are sent to the backend only when the caller gave none. An explicit `limit`, `size` or `n` always wins:
  - `run_db_query`: 50 rows (`full`: backend default 500);
  - `es_request`: the body is sent as given (Elasticsearch's own default is 10 hits); only the reply is shaped;
  - `es_data_view_search`: 20 (`full`: 50);
  - `kafka_consume`: 20 (`full`: 100);
  - `gcp_logs_search`: 30 (`full`: 200).
- Shaping is MCP-only and opt-in per tool (`shapeProfile`); REST endpoints and the UI are unchanged. Only the profile's list is shaped, so ES aggregations are never cut, and an empty list (count/aggregation first) gets no "more exist" note.
- Dedup is per profile (`msgKeys`): ES / Cloud Logging messages are grouped; DB and NRQL rows never are. The fingerprint strips ids, hex and numbers of 4+ digits, so status codes (404 vs 500) stay apart.
- Shaped today: `run_db_query` (single statement), `es_request`, `es_data_view_search`, `kafka_consume`, `gcp_logs_search`, `pubsub_peek`, `newrelic_nrql`.
- To shape a new tool: embed `shapeIn`, register it with `regShaped`, add a `shapeProfile` with its list path and a `next` hint that names a real parameter of that tool, and add a fixture test in `shape_test.go`.

## Adding a tool (checklist)

1. **Input struct** with `json` and `jsonschema` tags. The schema text is what the agent reads, so say
   what each field is and where to get its value ("see list_x_connections").
2. **Register it** in the right `register*` group, with a description that says what it returns and
   whether it only reads. Append `connNote` for connection tools.
3. **Annotate it** in `internal/mcp/annotations.go` (`readRemote`, destructive, …).
   `TestEveryToolAnnotated` fails otherwise. If it's an everyday tool, consider `leanCore` in `lean.go`;
   otherwise make sure `find_tools` finds it by its obvious keywords (`TestFindToolsRanksAndCarriesSchema`).
4. **Update the tool count** in `server_test.go` (currently 163) and add the name to the expected-tools
   list there.
5. **Keep the reply small.** Return what an agent needs, not the raw upstream payload:
   - `compactServiceMap` turns a graph into lines.
   - `leanCollections` returns a tree with filters.
   - `dropDetailCharts` leaves out time series unless asked.

   A reply that hits the 80 KB cap loses data silently.
6. **Filters belong in the input.** If a list can be large, take name / id / depth filters. An agent
   can't "scroll".
7. **Secrets:** go through handlers that mask for MCP. Never add a tool that returns a stored secret.
8. **Test the reply shaping**: the compactor, filters and the hint text (examples:
   `collections_lean_test.go`, `service_detail_test.go`).
9. If the tool belongs in a workflow prompt (`step2.go`, for example incident investigation), mention
   it there.

## Agent memory (notes / recall / remember)

- Cards are notes with a card type in memory folders (`internal/notecards`, `handlers/note_cards.go`).
- `remember` takes `evidence` (verified / stated / inferred / hearsay) and `importance`
  (core / normal / detail). Confidence comes from the evidence unless stated. Unrated cards keep 0.8
  and rank neutrally (`notecards/evidence.go`).
- Don't change ranking weights without a test. Old cards must not sink.
