package openaiapi

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// KeyID names a key in the usage table, the rate limiter and stored state
// without keeping the key itself (config.KeyID, which Settings uses too).
func KeyID(key string) string { return config.KeyID(key) }

// keyExpired says whether k no longer works at now.
func keyExpired(k config.APIKey, now time.Time) bool {
	t := k.Expiry()
	return !t.IsZero() && !now.Before(t)
}

// keyAllows says whether the key a /v1 request came with may use the
// instance name. Without a key (no keys set, or outside /v1) every model is.
func keyAllows(ctx context.Context, name string) bool {
	k, _ := ctx.Value(apiKeyCtxKey{}).(config.APIKey)
	return k.Allows(name)
}

// keyRestricted says whether the request's key names the models it may use.
func keyRestricted(ctx context.Context) bool {
	k, _ := ctx.Value(apiKeyCtxKey{}).(config.APIKey)
	return len(k.Models) > 0
}

// noAccess is OpenAI's answer for a model a key may not use; it doesn't say
// whether the model exists.
func noAccess(name string) *apiError {
	return &apiError{status: http.StatusNotFound, code: "model_not_found", param: "model",
		msg: fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", name)}
}

// groupDigits writes n with thousands separators: 2,000,000.
func groupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// matchKey finds the configured key among those r sends. Every pair is
// compared in constant time, so the timing doesn't tell which key is close.
func matchKey(r *http.Request, keys []config.APIKey) (config.APIKey, bool) {
	var found config.APIKey
	ok := false
	for _, s := range presentedKeys(r) {
		for _, k := range keys {
			if subtle.ConstantTimeCompare([]byte(s), []byte(k.Key)) == 1 && !ok {
				found, ok = k, true
			}
		}
	}
	return found, ok
}

// keyByID finds a configured key by keyID.
func keyByID(keys []config.APIKey, id string) (config.APIKey, bool) {
	for _, k := range keys {
		if KeyID(k.Key) == id {
			return k, true
		}
	}
	return config.APIKey{}, false
}
