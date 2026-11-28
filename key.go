package cloud

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// hidden is what a key looks like anywhere it is printed.
const hidden = "[key hidden]"

// Key is an API key. However it is printed (fmt, slog, JSON) it shows as "[key hidden]", so a log line, an error,
// the activity screen, a trail or the training export cannot carry it. Only the request headers see the key.
type Key struct{ v string }

func (k Key) String() string {
	if k.v == "" {
		return "[no key]"
	}
	return hidden
}

// GoString keeps %#v from printing the key.
func (k Key) GoString() string { return k.String() }

// LogValue keeps slog from printing the key.
func (k Key) LogValue() slog.Value { return slog.StringValue(k.String()) }

// MarshalJSON keeps JSON from carrying the key.
func (k Key) MarshalJSON() ([]byte, error) { return json.Marshal(k.String()) }

// Set says whether there is a key.
func (k Key) Set() bool { return k.v != "" }

// hide takes the key out of text that came back from a service: some services quote the key they refused.
func (k Key) hide(s string) string {
	if len(k.v) < 8 { // too short to be a real key, and replacing it would mangle the text
		return s
	}
	return strings.ReplaceAll(s, k.v, hidden)
}

// FindKey looks for the key to a service: CODIST_MODEL_KEY first, then the service's own variable
// (OPENAI_API_KEY…), then the system keychain under the name "codist" and the service's name. It says where the key
// was found, never the key.
func FindKey(s Service) (Key, string) {
	if v := strings.TrimSpace(os.Getenv("CODIST_MODEL_KEY")); v != "" {
		return Key{v}, "CODIST_MODEL_KEY"
	}
	if s.KeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(s.KeyEnv)); v != "" {
			return Key{v}, s.KeyEnv
		}
	}
	if v := strings.TrimSpace(keychain(s.Name)); v != "" {
		return Key{v}, "the system keychain"
	}
	return Key{}, ""
}

// StoreHint is how to put a key for a service in the system keychain, for a message that asks for one.
func StoreHint(service string) string {
	switch runtime.GOOS {
	case "darwin":
		return "security add-generic-password -s codist -a " + service + " -w"
	case "linux":
		return "secret-tool store --label='Codist " + service + " key' service codist account " + service
	}
	return ""
}

// keychain reads a key from the system keychain: the macOS Keychain, or the Secret Service (GNOME Keyring, KWallet)
// on Linux. A variable so tests can stand in for it.
var keychain = func(service string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // macOS may ask the person to allow it
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "security", "find-generic-password", "-s", "codist", "-a", service, "-w")
	case "linux":
		cmd = exec.CommandContext(ctx, "secret-tool", "lookup", "service", "codist", "account", service)
	default:
		return "" // Windows Credential Manager: not yet; CODIST_MODEL_KEY works there
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}
