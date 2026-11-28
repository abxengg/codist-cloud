# codist-cloud

Connects [Codist](https://github.com/abxengg/codist) to a cloud model when you choose to: OpenAI, Anthropic, Google
Gemini, OpenRouter or any service that speaks OpenAI's protocol, with your own API key.

**Local stays the default.** Codist reviews with a model on your own machine. Your code goes to a cloud service only
after you turn cloud on for that repository, and one switch turns it off again.

**Status: the library is built (step 1); Codist does not use it yet (step 2).** The work is in the
[Codist Cloud milestone](https://github.com/abxengg/codist-cloud/milestone/1):

1. Send an API key to cloud model services, with presets, Anthropic's own API, and the key kept out of every log.
   **Built** ([#1](https://github.com/abxengg/codist-cloud/issues/1)): tested against fake servers; not yet run
   against a real service.
2. Choose a cloud model per repository, with consent, and the key in the system keychain.
3. Show which model read each commit, what it cost, and a daily spending limit.
4. Local model first, cloud model for the second look, against cloud for everything.
5. Measure cloud models against the local one on the labs, the 119 real bugs and the fixes.

## What it does

| Service | Name | Protocol | Key, after `CODIST_MODEL_KEY` |
|---|---|---|---|
| Anthropic | `anthropic` | Messages API, through Anthropic's Go SDK | `ANTHROPIC_API_KEY`, or a login made with `ant auth login` |
| OpenAI | `openai` | OpenAI's | `OPENAI_API_KEY` |
| Google Gemini | `gemini` | OpenAI's (Gemini's OpenAI-compatible address) | `GEMINI_API_KEY` |
| OpenRouter | `openrouter` | OpenAI's | `OPENROUTER_API_KEY` |
| Groq | `groq` | OpenAI's | `GROQ_API_KEY` |
| Mistral | `mistral` | OpenAI's | `MISTRAL_API_KEY` |
| Any other | its address, `https://…/v1` | OpenAI's | `CODIST_MODEL_KEY` |

- **The key** is read from `CODIST_MODEL_KEY`, then the service's own variable, then the system keychain under the
  name `codist` (macOS: `security add-generic-password -s codist -a openai -w`; Linux: `secret-tool store
  --label='Codist openai key' service codist account openai`). However it is printed it shows as `[key hidden]`,
  and it is taken out of any error text a service sends back.
- **Busy services:** on 429, 529 or 5xx a call waits as the service's `Retry-After` says (else 2, 4, 8 seconds) and
  tries again, 4 times in all. A wait longer than 2 minutes is not taken: the call fails with the service's words.
- **JSON answers** follow Codist's schema: OpenAI's `json_schema` response format (plain JSON for a service that
  refuses it), and Anthropic's structured outputs, with limits it cannot enforce moved into field descriptions.
- **Claude:** effort `high` unless `CODIST_CLOUD_EFFORT` says otherwise; no temperature; thinking left to the model;
  server-side fallbacks on, so a request a safety check declines is answered by another Claude model in the same
  call. The default model is `claude-opus-5-5`.
- **Usage:** prompt and reply tokens from each reply, for step 3.

`cloud.Model` fits codist-model's `Remote`: set it on a `model.Client` and every review, second look and fix call
goes to the cloud model, seen by the activity screen like any other call.

```go
s, _ := cloud.Find("anthropic")
m, err := cloud.New(s, "") // the default model, with the key FindKey finds
client := model.New(cfg.ModelURL, m.Name, cfg.ModelCtx)
client.Remote = m
```

## Licence

Source available under the [PolyForm Noncommercial License 1.0.0](LICENSE): free for any noncommercial purpose, such
as personal study, research, hobby projects and testing, and for use by charities, schools, public research and
public health bodies and government institutions. **Using it for a business, or in anything sold, needs a commercial
licence** from the author: open an issue at [github.com/abxengg/codist](https://github.com/abxengg/codist/issues)
to ask. Third-party code included in Codist keeps its own licence.

Required Notice: Copyright 2026 Abinash (https://github.com/AbiXnash)
