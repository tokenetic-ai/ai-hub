package supervisor

import (
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// Remote makes an Instance stand for a chat model on another server (a
// cloud model) for the length of one reply. Such an Instance is never in a
// Manager: it has no process, isn't scheduled, takes no VRAM and can't be
// reached through /v1. The chat's reply path uses it like a local model:
// BaseURL and the props come from here, and every request goes through
// Client, which speaks the remote's dialect.
type Remote struct {
	// Base is the address the routes are added to (…/v1/chat/completions).
	Base string
	// Props are the model's capabilities as its server lists them.
	Props InstanceProps
	// Client sends the requests: it adds the key, turns the body into the
	// remote's form, checks and counts the budget.
	Client *http.Client
}

// NewRemote is an Instance for the remote model called name in chats.
func NewRemote(name string, r *Remote) *Instance {
	return &Instance{Conf: config.InstanceConf{Name: name}, Remote: r}
}

// HTTPClient is the client for requests to this model: def for a local one.
func (inst *Instance) HTTPClient(def *http.Client) *http.Client {
	if inst.Remote != nil {
		return inst.Remote.Client
	}
	return def
}
