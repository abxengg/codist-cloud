package cloud

import "strings"

// The two protocols a cloud service speaks. Most speak OpenAI's (/chat/completions); Anthropic has its own Messages
// API, reached through Anthropic's Go SDK, since Claude is not reached well through OpenAI's protocol.
const (
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// Service is a cloud model service: where it is, how to talk to it and where its key is usually kept.
type Service struct {
	Name     string // what a person writes in the settings: openai, anthropic, gemini...
	URL      string // the address, with the version path the service uses (…/v1)
	Protocol string // ProtocolOpenAI or ProtocolAnthropic
	KeyEnv   string // the service's own variable for the key, read after CODIST_MODEL_KEY
	Model    string // the model used when none is named; "" when the person must choose one
}

// Services are the services Codist knows. Model names change often, so only Anthropic's has a default; for the rest
// the person names a model, and Status lists what the service offers when the name is wrong.
var Services = []Service{
	{Name: "anthropic", URL: "https://api.anthropic.com", Protocol: ProtocolAnthropic, KeyEnv: "ANTHROPIC_API_KEY", Model: "claude-opus-5-5"},
	{Name: "openai", URL: "https://api.openai.com/v1", Protocol: ProtocolOpenAI, KeyEnv: "OPENAI_API_KEY"},
	{Name: "gemini", URL: "https://generativelanguage.googleapis.com/v1beta/openai", Protocol: ProtocolOpenAI, KeyEnv: "GEMINI_API_KEY"},
	{Name: "openrouter", URL: "https://openrouter.ai/api/v1", Protocol: ProtocolOpenAI, KeyEnv: "OPENROUTER_API_KEY"},
	{Name: "groq", URL: "https://api.groq.com/openai/v1", Protocol: ProtocolOpenAI, KeyEnv: "GROQ_API_KEY"},
	{Name: "mistral", URL: "https://api.mistral.ai/v1", Protocol: ProtocolOpenAI, KeyEnv: "MISTRAL_API_KEY"},
}

// Find is the service with that name, or, for an address (https://…), a service at that address that speaks
// OpenAI's protocol: any other provider, or a company's own gateway.
func Find(name string) (Service, bool) {
	name = strings.TrimSpace(name)
	for _, s := range Services {
		if strings.EqualFold(s.Name, name) {
			return s, true
		}
	}
	if strings.HasPrefix(name, "https://") || strings.HasPrefix(name, "http://") {
		return Service{Name: "custom", URL: strings.TrimRight(name, "/"), Protocol: ProtocolOpenAI}, true
	}
	return Service{}, false
}

// Names lists the known services, for a message that asks a person to choose one.
func Names() string {
	var n []string
	for _, s := range Services {
		n = append(n, s.Name)
	}
	return strings.Join(n, ", ")
}
