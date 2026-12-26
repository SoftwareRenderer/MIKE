# LLM Streaming: Provider Interfaces, Wait Times and Sampler Overrides

This owns how MIKE asks a provider for a completion: which wire the request is written in, how long a
response may stay silent, and which sampler parameters a call carries. `backend/llama` is where both lanes
live. What a provider reports back — token counts and the context window built from them — belongs to
`docs/context-window.md`.

The core principle for LLM streaming is that a long wait is not necessarily a fault. A completion is finished by its last token, not by a clock. The system measures wait times and provides notices, but only ends a call if the operator has set a specific ceiling.

This is critical for self-hosted models (e.g., vLLM) where grammar-constrained tool calls can result in long periods of silence (up to 90 seconds) while the server buffers tokens, even while the TCP connection remains established.

## Wait Time Measurement

| Component | Location | Purpose | Ends Call? |
|---|---|---|---|
| Silence Clock | `backend/llama/client.go` | Measures time since the last received line. | Only if ceiling is reached. |
| Notice Floors | `streamNoticeFirstToken` (15s), `streamNoticeMidResponse` (30s) | Determines when to notify the user of a wait. | No. |
| `stream_idle_seconds` | `types.Provider` | The operator's defined ceiling for a quiet response. | Yes (default `0` = none). |
| TCP Keepalive | `httputil.streamTransport` | Detects if the host has vanished. | Yes (approx. 75s). |
| Retry Window | `backend/exec/loop.go` | The total time allowed for transient retry attempts. | Stops transient retrying. |

## Streaming Phases

Silence is categorized into two phases, which determine the applicable notice floor:

1. **`StreamPhaseFirstToken`**: Silence before the first token arrives. This is typically prompt processing (prefill).
2. **`StreamPhaseMidResponse`**: Silence after the first token has been received. This is typically output buffering by the provider.

The client's own read operation is the only reliable signal to reset these clocks.

## The Silence Ceiling

The transport measures silence, but `backend/exec` decides the policy via `SetSilencePolicy(ceiling, onWait)`. 

- **Policy**: The ceiling is fetched per provider (`ProviderStreamIdle`). This allows different limits for a fast hosted API versus a slower self-hosted model.
- **Reporting**: If a ceiling is reached, the system returns `llama.ErrStreamSilent`, which is rendered as `llm_stream_silent`. This is distinct from `llm_connection_failed` (a transport fault) to prevent users from troubleshooting their network when the issue is provider latency.

## Retrying Quiet Providers

When `ErrStreamSilent` occurs, the retry backoff is at least as long as the observed silence. This prevents hammering a stalled provider with the same large request every few seconds. 

In contrast, transport faults use a shorter backoff ladder. All retries are bounded by `llmRetryWindow`. If a turn fails after retries, it is sent to Review for human intervention.

## Context-Window Refusal Recovery

`LlamaError.IsContextWindowExceeded` recognizes a request-rejected response whose structured `error.param` is
`input_tokens`; it does not classify an error by matching its message text. `streamTurn` then makes one recovery
call with a request rebuilt from `lc.messages`. The recovery removes oldest complete turns until the estimate
is below the refused request, applies the known-window reserve, preserves the latest user turn and complete
tool pairs, and does not invoke summarization. Ordinary 4xx refusals are not recovered. A second context
refusal, or a refusal where no smaller request exists, is surfaced as `llm_request_rejected`; the transient
retry ladder remains bounded separately.

## Socket Health (Keepalives)

`httputil.NewStreamClient()` uses a custom `KeepAliveConfig` (`Idle 30s, Interval 15s, Count 3`) to detect dead hosts in ~75s, significantly faster than the OS default (~12 minutes).

**Important Distinctions**:
- **Not a liveness test**: A wedged application over a live socket will still answer keepalives.
- **HTTP/1.1**: The connection is cleartext HTTP/1.1, so HTTP/2 pings are not used.

## Provider Interfaces

A provider row names the wire its requests are written in. `Provider.Interface` (`backend/types/provider.go`)
takes `openai` — the default, `POST {base}/chat/completions` — or `anthropic`, `POST {base}/v1/messages`.
`EffectiveInterface` answers an empty row as `openai`, so a row stored before the field exists needs no
migration. `validateProviderInterface` (`backend/config/provider_interface.go`) refuses any other value on
save and at provider-file boot, naming the provider.

**One client, two writers.** `LlamaClient.SetInterface` chooses the lane and `ChatStream` and `ChatCompletion`
dispatch on it. An unset client writes the OpenAI lane, so a call site that never asked keeps the behaviour
this package had before. `newLlamaClient` (`backend/exec/model_slot.go`) is the only caller, and it sits beside
`SetOutputBudget`.

**One URL field serves both wires.** The address a person types is the host, or the host with its `/v1`, so
`AnthropicEndpoint` adds `/v1` only where it is missing and both spellings dial the same endpoint. A gateway
that hangs the API under a prefix of its own keeps working. `AnthropicHeaders` carries the key in `x-api-key`
beside `anthropic-version`; a gateway that needs no key is a normal deployment, and it is sent the version
alone.

**One reserve, two meanings.** Messages requires `max_tokens`, where the other wire is sent none. The executor
derives it from the model's `context_window` — `outputBudget` in `backend/exec/model_slot.go` returns
`promptReserve`, half of the window outside the summarization threshold. At the default 90% threshold, the
reserve is 5% and `outboundPromptBudget` leaves a 95% outbound prompt ceiling. `anthropicMaxTokens` clamps the
answer budget between `anthropicOutputFloor` and `anthropicOutputCeiling`, so a model that reports no window is
still handed an answer-sized number.

**Thinking, and what it costs.** `reasoning_effort` of `low`, `medium` or `high` sends a `thinking` block
whose `budget_tokens` comes from `reasoningEffortTokens`; `none`, `off` and an unknown level send no
`thinking` field at all. A budget that would leave the answer no room under `max_tokens` is dropped, because
this API refuses a budget that is not below it. `temperature` is omitted while thinking is on, because that
API fixes it. `top_p` travels under the name Messages knows; a sampler field it has no name for is left
unsent rather than renamed, because an unknown field in this body is a refusal.

**What a turn is written as.** A leading `system` message is hoisted to the top-level `system`. A mid-list
`system` and an `advisory` role travel as `user`, because Messages keeps no slot for them. Consecutive
same-role messages merge into one turn, since this API alternates strictly. A tool answer is a `tool_result`
block inside the `user` turn that answers it; a tool call is a `tool_use` block carrying its `id`, and the
tools ride as `{name, description, input_schema}`. `anthropicTurns` and `anthropicTools`
have that grammar.

**Both lanes owe the caller the same answer.** One `silenceWatch` (`watchSilence` in
`backend/llama/client.go`) runs beside either reader, so the ceiling, the two notice floors and
`ErrStreamSilent` behave identically on both. One `post` sends both, so the marshal, the adapter headers and
the timeout are shared. Both hand back the same `types.ChatChoice` frames, the same `types.ChatUsage`, and
the same `LlamaError` for a non-200, so the exec loop cannot tell which wire ran. A provider mapping
contributes its headers to a Messages request and never its body rules, because a field this API does not know
is a refusal. `anthropicStopReason` maps
`stop_reason` onto the finish reasons the loop detector reads: `end_turn` and `stop_sequence` become `stop`,
`tool_use` becomes `tool_calls`, `max_tokens` becomes `length`. `message_stop` is the terminal frame
`ErrStreamAborted` measures against, so a stream cut before it is an aborted stream.

## Sampler Overrides

Sampling parameters (e.g., `temperature`, `top_p`, `seed`) are sourced exclusively from the model row in Settings (`types.ModelSampling`).

- **Nil Fields**: If a field is nil, it is omitted from the request, allowing the provider to use its own defaults.
- **Zero Values**: A value of `0` is treated as a deliberate decision (e.g., greedy decoding) and is sent to the provider.
- **Application**: Overrides are applied in `newLlamaClient` and are used for all calls associated with that model, including utility calls (summaries, commit labels).
- **Validation**: `validateModelSampling` ensures values are within bounds before they are saved to the configuration.

## Collapsed Reasoning

`collapse_reasoning` (Settings → Preferences) is a bandwidth decision, because reasoning is usually the bulk
of a turn's output. It is on unless the stored row says `false`: `CollapseReasoning`
(`backend/config/config.go`) answers an absent row as on, and so does the client. It is read
once per run into `loopContext.collapsedReasoning`
(`backend/exec/loop.go`) and once per agent run, so a turn never changes its own wire midway. The frame it
sends is contracted in `docs/api-contract.md → A collapsed turn's reasoning rides as a count, never as text`.

- **Suppressed at the buffer, not at the socket.** A collapsed `streamFlusher` (`backend/exec/loop_stream.go`) never
  buffers the text: `appendReasoning` counts characters and `flush` announces the total once per tick, and
  only while it grew. `agentReasoningFeed` (`backend/exec/loop_agent.go`) does the same for an adapter that
  reports its thinking a word at a time, floored at `agentReasoningProgressInterval`.
- **A retry restarts the count.** `reset()` clears it with the buffers, because the retried call reasons from
  nothing and a client following a rate that doubled would report tokens the provider never sent.
- **The rule lives in `types.ShouldHideReasoning`** (`backend/types/reasoning.go`), shared with the message
  window's redaction pass. Reasoning that is the call's whole answer is still owed to the reader: `sendHeldReasoning`
  says it once, after the final flush, and only for a call the provider finished — an errored call's rows are
  never written, so nothing is owed its reasoning. `announceClosingReasoning` ends the count every collapsed
  call announced and names the stored row behind it, and the agent path asks the same pair of the
  `PersistEntry` rows it is writing.
- **Nothing here touches what the model sees.** The conversation history keeps the full reasoning either way;
  only the wire is thinner.
- **The run's ending closes what the call's ending did not.** A `status` frame naming one of the terminal states
  tells the client to stop drawing a count. The frames of a run it was told ended stay undrawn until a `running`
  frame or a retry hint says a call is being made again. The rule, and why it belongs to `StreamState` rather
  than to the Stop button, is in
  `docs/api-contract.md → A collapsed turn's reasoning rides as a count, never as text`.
  Tests: `stream-handler.unit.ts`, `frontend/tests/e2e/stop-thinking-notice.spec.ts`.

## Tests

- `backend/llama/client_test.go`: Ceiling enforcement and silence handling.
- `backend/exec/quiet_stream_test.go`: Wait frames and `llm_stream_silent` error reporting.
- `backend/exec/llm_crash_test.go` & `llm_request_rejected_test.go`: Transport faults vs. refusals.
- `backend/exec/context_fit_recovery_test.go`: One smaller recovery request, repeated-refusal bounds and ordinary 4xx handling.
- `backend/llama/client_errors_test.go`: Structured context-refusal classification without message matching.
- `backend/config/config_test.go`: `stream_idle_seconds` defaults.
- `backend/config/sampling_test.go`: Sampler bounds and save validation.
- `backend/llama/client_sampling_test.go`: Sampler key transmission and nil handling.
- `backend/exec/sampling_override_test.go`: Application of overrides to non-task turns.
- `backend/exec/loop_reasoning_test.go` & `backend/types/reasoning_test.go`: what a collapsed turn sends, what
  it never sends, and the rule that decides the held text.
- `backend/httputil/client_test.go`: Stream client timeout and transport isolation.
- `backend/llama/anthropic_request_test.go`: The Messages body — system hoisting, turn merging, tool blocks,
  images, the thinking budget and the sampler fields a request carries.
- `backend/llama/anthropic_stream_test.go`: The event grammar, tool-call merging by block index, usage, the
  stop reasons, a stream cut before `message_stop`, and a quiet stream reaching the ceiling.
- `backend/llama/anthropic_completion_test.go`: The non-streaming lane's usage, timing and error shape.
- `backend/config/provider_interface_test.go`: The value a save accepts and the provider-file boot refusal.
- `backend/config/probe_interface_test.go`: Test Connection and Fetch Models against each wire, in both
  base-URL spellings.

## Verification

`go test ./backend/stream/ ./backend/llama/` verifies frame grammar and token accounting. `make check-race` verifies the one-writer-per-socket rule in the stream package.
`go test ./backend/llama/ -run Anthropic` verifies the Messages lane's body, its event grammar and its
endings. `go test ./backend/config/ -run 'Interface|Wire'` verifies the choice, the refusal a wrong value
earns, and the two probes on each wire.
