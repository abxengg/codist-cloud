// Package cloud connects Codist to a cloud model when a person chooses to: OpenAI, Anthropic, Google Gemini,
// OpenRouter or any service that speaks OpenAI's protocol, with the person's own API key. Local stays the default;
// nothing is sent until cloud is turned on for a repository.
//
// A *Model answers Status and Chat, so it can be set as a model.Client's Remote. Its key never prints.
package cloud
