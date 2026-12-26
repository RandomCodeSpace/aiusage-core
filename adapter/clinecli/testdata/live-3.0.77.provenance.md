# Cline CLI 3.0.77 capture

Captured on linux/amd64 on 2026-12-26 from 18:48:52Z to 18:52:05Z. The npm package
`cline@3.0.77` was installed into a new directory. HOME and all XDG directories
were empty. The provider was `openai-compatible` with `glm-5.3-flash:cloud`, through
a local proxy in front of the local Ollama. The proxy logged only token counters.

## Steps

1. `cline --json --auto-approve true` with one short prompt that reads a small
   text file. Copy of the session files: `first`.
2. `cline -i --id <session>`: one short prompt in the same session.
3. `/fork` in the same terminal, and one short prompt in the fork.
4. Import of a Claude Code session with `SessionImportService` of the official
   package `@cline/core` 0.2.3. Cline Desktop uses this service. It writes into the
   same data directory. The Claude Code transcript was written by hand: its ids and
   counters are not real usage. The imported documents are the real output of Cline.
5. `cline -i --id <imported session>`: one short prompt.
6. A new session with one prompt that starts one subagent. Copy of all session
   files: `second`.

## Requests in the proxy log

Input includes the cached tokens.

| Step | Input | Cached | Output | On disk |
| --- | --- | --- | --- | --- |
| 1 | 2967 | 0 | 207 | yes |
| 1 | 3273 | 2816 | 95 | yes |
| 2 | 5924 | 0 | 195 | yes |
| 2 | 6265 | 5760 | 3 | yes |
| 3 | 6282 | 6016 | 36 | yes, in the fork |
| 5 | 148 | 0 | 429 | no: summary of the imported history |
| 5 | 5535 | 0 | 56 | yes |
| 6 | 5442 | 0 | 86 | yes |
| 6 | 2133 | 0 | 3 | yes, in the document of the subagent |
| 6 | 5559 | 5248 | 3 | yes |

The nine requests on disk have 44,064 tokens. The fork also holds copies of the
first four (18,929 tokens), and the imported session holds two messages of the
other tool (2,116 tokens). An adapter that counts each message with metrics gives
65,109.

## Writer facts

Source: tag `cli-v3.0.77`, commit `04dc845136b7f7fdaed5b094bd50f876ae677545`.

- The fork (`forkCurrentSession`) and the checkpoint restore start a new session
  with the old messages and the old message ids. The fork writes `metadata.fork`.
  A restore through the hub writes `metadata.restoredFromSessionId`.
- Two paths record no source, in 3.0.60 and 3.0.77: a restore without a hub
  (`LocalRuntimeHost.restoreSession`), and the recovery of a session that the hub
  lost (`recoverMissingActiveSession`).
- `createMessage` gives each own message the id `msg_` and eight characters.
  Imported messages have no id, and `normalizeStoredMessageModelMetadata` gives them
  a bare nanoid of 21 characters.
- The import exists since 3.0.61. `origin.mode` is `import` since 3.0.62. The
  manifest has `metadata.importedFrom.importedAt` in all these versions.
- `normalizeUsage` subtracts the reported reasoning tokens from `outputTokens`
  since 3.0.66. The message metrics have no field for them. A test with a fixed
  response (50 output tokens, 30 of them reasoning) gave `outputTokens: 20`.
  Ollama did not report reasoning tokens in this capture.

## Sanitization

Text, thinking, tool input, tool output, prompts, titles, the system prompt, the
team name, the source hash and all paths are replaced. The process id is 0. Ids,
timestamps, model names, tool names and counters are real.
