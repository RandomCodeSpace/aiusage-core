# Pi 1.12.0 live session evidence

Captured on Linux amd64 on 2026-12-26 with `@earendil-works/pi-coding-agent` 1.12.0 from npm and Node 24.22.2. The package integrity is `sha512-DI7YaoRnLoudJD1Foj+eN1aqTuXowMkM8Biix+IAstlSNPOMSdcESqQO8/YGLenf/JZOBzt5Cgc4FZs+ZANtXQ==`. The home, agent, session and working directories were temporary.

## Capture

The provider `ollama` pointed at a local proxy in front of Ollama that records only usage counters. The model was `deepseek-v4.1-flash:cloud`. The temporary `models.json` set rates of 100 (input), 200 (output) and 10 (cache read) USD per million tokens. These rates are not real prices. They make Pi write a cost that a test can check.

1. One prompt reads a small file with `read`. This is `before.jsonl`.
2. The session continues. A small temporary extension gives the tool `condense`, which makes its own model request. A `bash` call then waits until Pi refreshes the prompt cache. This is `after.jsonl`.
3. `--fork` copies the session to a new file. A `codemode` script calls `read` two times, and a compaction follows. This is `fork.jsonl`.

The fork did not change the source file. It copied the entries with the same ids and times.

## Counters

Ollama reported 14601 tokens for 11 requests. The adapter counts 14508 tokens in 9 rows. The difference of 93 tokens (41 input, 52 output) is the request of `condense`. Pi stores it in `toolResult.message.usage`. The adapter does not count that field, because the same request can also be in the session file of a sub-agent. See below.

The adapter before this change did not read `usage` entries. It missed the cache refresh: 1515 tokens.

## Writer contract

- The session header is still version 3.
- Pi 0.86.0 and later writes `type: "usage"` entries with their own provider and model. Pi itself writes only the kind `cache_warm`, and the adapter counts only this kind. Extensions can write other kinds since 1.8.0.
- Pi 0.99.0 and later writes `nestedCalls` on tool results. These calls are not in a provider response.

## Sanitization

Ids, order, times, models, counters and costs are original. All text, tool arguments and tool results are `redacted-content`. Paths are placeholders. Fields that the adapter does not read are removed.

| File | SHA-256 of the raw file | SHA-256 of the fixture |
| --- | --- | --- |
| before.jsonl | `5963d39ebf9ae3d991e71bc85f0fdc23391399745b96b47308dc2df66ad75015` | `0b8509ce12dde7b1a51796a93721b9c8c2e5c2802c57d796bae8667b59a208fd` |
| after.jsonl | `1464af28da698fa8f610007bdd40dfebef4dc3e5a3ca478670aa42740bb3a11c` | `8e7094b8b6a7aeea06462cd653d4ac7400392caede05e0fc15aeb620db81575f` |
| fork.jsonl | `70680479e75bc0a1aca6928c0ffc745f3d22dffc3aeb4f0360e4276ba45c3894` | `2685a69595fac1f8d209ee0eb637119c8106afa1b01c8dead4bda6c17557e2a4` |

Reasoning and cache write counters were zero or absent in the live capture.

## Reasoning proof with stub counters

Live reasoning was zero or absent, because Ollama reports no reasoning count. Pi 1.12.0 was therefore run one more time, isolated in the same way, against a local stub with the `openai-completions` API. **The counters in `writer-1.12.0-reasoning.jsonl` are stub values, not provider usage.** The program and the file format are real.

| Stub field | Value | Stored field | Value |
| --- | ---: | --- | ---: |
| prompt_tokens | 1000 | input | 300 |
| prompt_tokens_details.cached_tokens | 600 | cacheRead | 600 |
| prompt_tokens_details.cache_write_tokens | 100 | cacheWrite | 100 |
| completion_tokens | 500 | output | 500 |
| completion_tokens_details.reasoning_tokens | 120 | reasoning | 120 |
| total_tokens | 1500 | totalTokens | 1500 |

Reasoning is inside output: the stored total is 1500, not 1620. `TestWriter1120ReasoningIsInsideOutput` checks these values.

SHA-256 of the raw file: `08bdcba7f68fa1c4a8d8164cb2e77d1a917e89480d6aafbb139a1eb93b25303d`. SHA-256 of the fixture: `f7274efb1f0da2de2fa0ea4b19c1ed30e9dc260f8c32ac1e0d9701d9087b1fa8`.

## Usage of a sub-agent with stub counters

Pi 1.12.0 ran two more times, isolated in the same way, against a local stub. **The counters in `writer-nested` are stub values, not provider usage.** A temporary extension gave each run one tool. The tool starts a child session with `createAgentSession()` and `SessionManager.create()`, which stores it in the normal sessions folder.

| Run | How the tool reports | Child request | Stored in the parent as | Stored in the child as |
| --- | --- | ---: | --- | --- |
| result | returns `usage` with its result | 1110 tokens | `toolResult.message.usage` | assistant message |
| append | calls `pi.appendUsage()` with the kind `subagent` | 1116 tokens | `usage` entry | assistant message |

The adapter counts the assistant message only. `TestChildSessionUsageCountsOnce` checks this. The `condense` result in `after.jsonl` has the same form as the tool result here, so the file does not show whether a child session exists.

The official example `subagent` starts its child with `--no-session`. A third run showed that Pi then writes no child file, no `toolResult.message.usage` and no `usage` entry. The counters are only in the private `details` of the tool, which the adapter does not read.

| File | SHA-256 of the raw file | SHA-256 of the fixture |
| --- | --- | --- |
| writer-nested/append-child.jsonl | `ee3af1b3f51ee83c25317514a4bb8cf6dcffe818854424c931b032ced5be2a82` | `1e7245b3fea345812851835a013fee9a21549040a92463c0596078008bd90135` |
| writer-nested/append-parent.jsonl | `2e804adb0592adf0821206f71fb52ef7680ad908e5782905648d3788a5f6bdae` | `e7354cebcde27dfa5d8f8e33aa7968bce3186dfd29d8704710e83fdc00ad412b` |
| writer-nested/result-child.jsonl | `344760ee536004eb0d55019134eeee6c8b16236108646ef662e1dcf17c686b68` | `51ae3ae52292e9f5a0f07d7fd9828ccd5243723aafcf5dd6b98144e043b2c855` |
| writer-nested/result-parent.jsonl | `14823705c2052e0c7e13b573c0828189fa9298d097f9406655f2a9feb3c576a6` | `e7eef44f35607167ef2156ce5de3966a14743abb6cce179c436385d7817997ed` |
