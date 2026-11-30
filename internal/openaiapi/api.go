package openaiapi

import (
	"net/http"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/speech"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// V1API is the OpenAI-compatible /v1 API. The web server embeds it, so the
// services it holds are the server's own.
type V1API struct {
	Mgr *supervisor.Manager
	Cfg *config.Config
	V1  *http.ServeMux // the OpenAI-compatible API, behind serveV1

	// Chats is nil when the chat database couldn't be opened; the rest of
	// the manager keeps working and the chat API answers 503.
	Chats *chat.ChatService

	// Tika is nil unless config.yaml has an enabled tika section.
	Tika *tika.TikaClient
	// ImageGen is nil unless image_generation is enabled.
	ImageGen *imagegen.ImageGen
	// Speech is nil unless text_to_speech is enabled.
	Speech *speech.SpeechService

	// ImageFiles keeps pictures made over /v1 for an hour, for their URLs.
	ImageFiles *blobCache
	// audioCaps remembers which instances hear audio (name -> audioCap).
	audioCaps sync.Map
	// askedAudio: the runs (name@start) LocalHearing already asked about in
	// the background.
	askedAudio sync.Map
	// audioReplies holds spoken chat replies' transcripts (id -> audioReply).
	audioReplies sync.Map
	// bgJobs are background responses being generated (id -> *bgJob).
	bgJobs sync.Map
	// Ephemeral are realtime client secrets (value -> ephemeralKey).
	Ephemeral sync.Map

	// Limits enforces each API key's limits and the internet's cap.
	Limits *apiLimiter
	// Usage counts each API key's requests and tokens.
	Usage *apiUsage

	// HostOK is the server's Host header check (a request with a valid key
	// needs none).
	HostOK func(hostport string) bool
}
