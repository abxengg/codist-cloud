# codist-cloud

Connects [Codist](https://github.com/abxengg/codist) to a cloud model when you choose to: OpenAI, Anthropic, Google
Gemini, OpenRouter or any service that speaks OpenAI's protocol, with your own API key.

**Local stays the default.** Codist reviews with a model on your own machine. Your code goes to a cloud service only
after you turn cloud on for that repository, and one switch turns it off again.

**Status: the library is built (step 1, and the cost and limit of step 3); Codist uses it on a branch, in no release yet
(step 2).** The work is in the
[Codist Cloud milestone](https://github.com/abxengg/codist-cloud/milestone/1):

1. Send an API key to cloud model services, with presets, Anthropic's own API, and the key kept out of every log.
   **Built** ([#1](https://github.com/abxengg/codist-cloud/issues/1)): tested against fake servers, and run against
   Gemini's free tier on 2026-11-29; the other services not yet.
2. Choose a cloud model per repository, with consent, and the key in the system keychain.
3. Show which model read each commit, what it cost, and a daily spending limit. **Cost and limit built** in this
   library; the screen is not.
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
- **Busy services:** on 429, 529 or 5xx a call waits as the service asks, in `Retry-After` or, as Gemini does, in
  the `retryDelay` of its error body (else 2, 4, 8 seconds), and tries again, 4 times in all.
- **A service out of its limit:** one that asks for a wait longer than 2 minutes, as Gemini's free tier does once its
  20 requests of the day for a model are used, pauses the model until then. Calls fail at once with `ErrPaused`, in
  the service's words and with the time calls start again; nothing is sent, and `Status` says the same, so Codist
  waits instead of failing every file in turn.
- **JSON answers** follow Codist's schema: OpenAI's `json_schema` response format (plain JSON for a service that
  refuses it), and Anthropic's structured outputs, with limits it cannot enforce moved into field descriptions.
- **Claude:** effort `high` unless `CODIST_CLOUD_EFFORT` says otherwise; no temperature; thinking left to the model;
  server-side fallbacks on, so a request a safety check declines is answered by another Claude model in the same
  call. The default model is `claude-opus-5-5`.
- **Claude replies are streamed,** so a model thinking hard about a large file is not cut off by the SDK's 10-minute
  limit for a call that is not streamed. **The system prompt is cached:** it is the same for every file Codist
  reviews, and read back within 5 minutes it costs a twentieth of its price on `claude-opus-5-5`.
- **Usage:** prompt and reply tokens from each reply. The reply counts everything the model wrote, thinking included,
  since that is what is billed as output: Gemini leaves its thinking out of `completion_tokens` and puts it only in
  `total_tokens`, so its reply is the total less the prompt.

## Cost and the daily limit

Part of step 3 ([#3](https://github.com/abxengg/codist-cloud/issues/3)); the screen that shows it is not built yet.

- **Prices:** Anthropic's published prices for its current models are built in (`claude-opus-5-5`: $4 a million
  prompt tokens, $20 a million reply tokens, $0.20 for a prompt token read from the cache). A call a server-side
  fallback answered is priced by the model that answered. Other services change their prices too often to keep
  here: give one with `CODIST_CLOUD_PRICE="in,out"` or `"in,out,cache-read"`, in dollars per million tokens.
- **Spending** is counted in one folder for the person (`cloud-spend` in the configuration folder), so every
  repository and every Codist process adds to the same total. Each month is one file (`2026-11.jsonl`) with one line
  a call: the time, the model that answered, the tokens and the dollars. A call is added with a single append, never
  by reading the file and writing it back, so calls from several processes at once are all counted. Failed calls are
  counted too, since their tokens are billed. `Spend.Day` and `Spend.Month` add it up; months more than 13 months old
  are dropped.
- **The daily limit** is $5 unless `CODIST_CLOUD_DAILY_LIMIT` says otherwise (dollars, or `none`). Once the day
  reaches it, calls fail with `ErrDailyLimit` until midnight, local time, and `Status` says why, so Codist waits for
  midnight instead of giving up on commits.
  A call that starts under the limit is finished, so a day can end over it by the calls that were running. A model
  with no known price cannot keep a limit, so `Limit` refuses it until a price or `none` is given. A spending file
  that cannot be read stops cloud calls rather than starting again from nothing; one broken line (a write cut short
  by a crash) loses only that call.

`cloud.Model` fits codist-model's `Remote`: set it on a `model.Client` and every review, second look and fix call
goes to the cloud model, seen by the activity screen like any other call.

```go
s, _ := cloud.Find("anthropic")
m, err := cloud.New(s, "") // the default model, with the key FindKey finds
client := model.New(cfg.ModelURL, m.Name, cfg.ModelCtx)
client.Remote = m

spend, err := cloud.NewSpend(cloud.DefaultSpendDir()) // the limit from CODIST_CLOUD_DAILY_LIMIT, else $5
err = m.Limit(spend)                                  // calls fail with cloud.ErrDailyLimit past it
```

## Licence

Source available under the [PolyForm Noncommercial License 1.0.0](LICENSE): free for any noncommercial purpose, such
as personal study, research, hobby projects and testing, and for use by charities, schools, public research and
public health bodies and government institutions. **Using it for a business, or in anything sold, needs a commercial
licence** from the author: open an issue at [github.com/abxengg/codist](https://github.com/abxengg/codist/issues)
to ask. Third-party code included in Codist keeps its own licence.

Required Notice: Copyright 2026 Abinash (https://github.com/AbiXnash)
