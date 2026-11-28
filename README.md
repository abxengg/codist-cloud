# codist-cloud

Connects [Codist](https://github.com/abxengg/codist) to a cloud model when you choose to: OpenAI, Anthropic, Google
Gemini, OpenRouter or any service that speaks OpenAI's protocol, with your own API key.

**Local stays the default.** Codist reviews with a model on your own machine. Your code goes to a cloud service only
after you turn cloud on for that repository, and one switch turns it off again.

**Status: planned.** Nothing here is built yet. The work is in the
[Codist Cloud milestone](https://github.com/abxengg/codist-cloud/milestone/1):

1. Send an API key to cloud model services, with presets, Anthropic's own API, and the key kept out of every log.
2. Choose a cloud model per repository, with consent, and the key in the system keychain.
3. Show which model read each commit, what it cost, and a daily spending limit.
4. Local model first, cloud model for the second look, against cloud for everything.
5. Measure cloud models against the local one on the labs, the 119 real bugs and the fixes.

## Licence

Source available under the [PolyForm Noncommercial License 1.0.0](LICENSE): free for any noncommercial purpose, such
as personal study, research, hobby projects and testing, and for use by charities, schools, public research and
public health bodies and government institutions. **Using it for a business, or in anything sold, needs a commercial
licence** from the author: open an issue at [github.com/abxengg/codist](https://github.com/abxengg/codist/issues)
to ask. Third-party code included in Codist keeps its own licence.

Required Notice: Copyright 2026 Abinash (https://github.com/AbiXnash)
