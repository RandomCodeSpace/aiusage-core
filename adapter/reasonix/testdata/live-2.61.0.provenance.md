# Reasonix 2.61.0 ledger captures

Captured on 2026-12-26 on Linux amd64 with the npm packages `reasonix@2.61.0` (`latest`) and `reasonix@1.39.11` (`legacy-v1`). Each run had an empty environment, a temporary home and a temporary working directory.

| Program | Binary SHA-256 | Go build revision |
| --- | --- | --- |
| 2.61.0 | `f221a49dc63ec74b01843f9216c3a71c3cc1c97e8bb4e588ee7993fd33fd9f57` | `cd20bb50be3b1eac5fad0648373a158c35767ae4`, the commit of tag `v2.61.0` |
| 1.39.11 | `1421610350e9331d58556ed86cecd75edd215e1bbd25744cd1bf48da9d66510b` | `e81658de81ab957d8f9f6277f6a7b48b8400261f`, the commit of tag `v1.39.11` |

All fixtures are byte-identical to the ledger that the program wrote. The ledger has no content, path or session name, so nothing was removed.

| Fixture | Writer | Counters come from | First state | Size, SHA-256 |
| --- | --- | --- | --- | --- |
| `live-2.61.0.jsonl` | 2.61.0 | Ollama, `deepseek-v4.1-flash:cloud` | 776 bytes | 1205, `7dc89edbf1bfd66014d2089bde168fd06cf29b0a45a76b9adf5af249c6c1c378` |
| `live-1.39.11-to-2.61.0.jsonl` | 1.39.11, then 2.61.0 in a copy of the same home | Ollama, the same model | 1282 bytes | 1711, `2cca8bdda91ac4cdfb220d2b51a5a3246a3c4c549094ee4eb22d0d55a9b5f781` |
| `writer-2.61.0-cache-write.jsonl` | 2.61.0 | a local stub, **not a real provider** | 441 bytes | 875, `a523e138f92351b7a709d92816bc6bc39072169fe3b6c11fc9b82c7ec8f7b966` |
| `writer-2.61.0-reasoning.jsonl` | 2.61.0 | a local stub, **not a real provider** | 360 bytes | 427, `cb6977b44cf37a5149e2d9ed2ef8df43f82feb09895679a02b065345b2a63503` |

Commands: `reasonix run --output-format json '<read one small file>'`, then `reasonix run -c --output-format json '<one-word answer>'`. The provider was `kind = "openai"` with the local Ollama as `base_url` and a dummy key.

A proxy in front of Ollama logged the token counters of each answer. They are equal to the ledger, request for request:

| Ledger | Proxy: prompt / cached / completion |
| --- | --- |
| `live-2.61.0.jsonl` | 6540 / 0 / 40, 6603 / 6528 / 14, 6748 / 6528 / 3 |
| `live-1.39.11-to-2.61.0.jsonl` | 4787 / 0 / 46, 4850 / 4736 / 3, 5397 / 4736 / 3, 6529 / 5760 / 3 |

## What changed since 1.25.3

Sources: tags `v1.25.3`, `v1.39.11` and `v2.28.0` to `v2.61.0` of `esengine/DeepSeek-Reasonix`.

- The file, its folder and the meaning of a record are the same in 1.39.11 and 2.61.0. `internal/state/stats/record.go` is the 2.x writer. Both lines append to the same ledger. 2.x does not copy or migrate the 1.x ledger: the first 1282 bytes of the second fixture did not change. `usage-catalog/v8.sqlite` in the cache folder is an index of the ledger and is not read.
- **2.52.0 added `cache_write`.** It is a subset of `cache_miss` (`internal/contract/provider/usage.go`). The adapter put these tokens in the input bucket. In the stub capture, input was 2100 instead of 100 and cache creation was 0 instead of 2000. The total was correct. The 1.x line does not write this field. 2.52.0 also added `cache_write_billed` and `estimated`, which the adapter does not read.
- **2.x can move the ledger.** `[storage] state` in `config.toml` of the home names a new state folder (`internal/contract/config/storage_config.go`, in `v2.28.0`, the first 2.x on npm, and later). `REASONIX_STATE_HOME` outranks it. A live run wrote only to the new folder, and the adapter found no file there. The adapter now reads both folders. A move copies the ledger and then deletes the source; equal records have equal keys, so a half-finished move does not count twice. 1.39.11 ignored the key in a live run, wrote to the home, and dropped the table when it rewrote `config.toml`.

## Limits

- No live answer had a cache write or a separate reasoning counter. The two stub captures show how the real writer stores them. For reasoning, the stub sent 1000 prompt tokens (640 cached) and 70 completion tokens, 50 of them reasoning. The ledger has `reasoning` 50, `completion` 70 and `total` 1070, so reasoning is inside output. `TestWriter2610ReasoningIsInsideOutput` checks this.
- With `kind = "anthropic"`, Ollama reported 6234 input tokens at the start of the stream, and 768 input plus 5760 cached tokens at its end. Reasonix keeps the maximum of each counter, so its ledger says 11994 prompt tokens for a request of 6528. The ledger does not hold the data to correct this.
- Optional cost amounts stay unmapped, as before.
