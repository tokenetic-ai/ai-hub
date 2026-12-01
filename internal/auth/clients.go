package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Connected apps. An app, such as the AI HUB browser extension, can't use
// the page's cookie: it asks for a code (pairing.go in package app), the
// person approves it on AI Hub's page while signed in, and the app gets a
// token of its own for their account. The app sends it as
// "Authorization: Bearer aihc_…"; only its hash is stored. Such an app may
// do what a user may (chat), whatever the account's role, and the person can
// remove it from their account at any time.

// ClientTokenPrefix marks a connected app's token, so it is never taken for
// another kind of key.
const ClientTokenPrefix = "aihc_"

// clientUseEvery: how often an app's "last used" time is written.
const clientUseEvery = time.Minute

// MaxClientName is the longest name an app may give itself.
const MaxClientName = 80

var errClientNotFound = errors.New("there is no such connected app")

// Client is a connected app, as the account's owner sees it.
type Client struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Created  int64  `json:"created"`
	LastUsed int64  `json:"last_used"`
}

// BearerToken is a connected app's token from the Authorization header, or
// "" when the request carries none.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, ClientTokenPrefix) || len(token) > 128 {
		return ""
	}
	return token
}

// CleanClientName keeps a name an app gave itself short and printable.
func CleanClientName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	name = b.String()
	if rs := []rune(name); len(rs) > MaxClientName {
		name = string(rs[:MaxClientName])
	}
	if name == "" {
		name = "An app"
	}
	return name
}

// NewClient connects an app to account userID and returns its token.
func (us *UserStore) NewClient(userID, name string) (string, Client, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", Client{}, err
	}
	idb := make([]byte, 9)
	if _, err := rand.Read(idb); err != nil {
		return "", Client{}, err
	}
	token := ClientTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	now := time.Now().UnixMilli()
	c := Client{ID: hex.EncodeToString(idb), Name: CleanClientName(name), Created: now, LastUsed: now}
	_, err := us.Db.Exec(`INSERT INTO client_tokens (id, token_hash, user_id, name, created_at, last_used_at) VALUES (?, ?, ?, ?, ?, ?)`,
		c.ID, TokenID(token), userID, c.Name, now, now)
	if err != nil {
		return "", Client{}, err
	}
	return token, c, nil
}

// ClientSession returns the account a connected app's token belongs to, or
// nil when it doesn't (removed, or the account's password changed).
func (us *UserStore) ClientSession(token string) *User {
	if us == nil || !strings.HasPrefix(token, ClientTokenPrefix) || len(token) > 128 {
		return nil
	}
	var u User
	var id string
	var used int64
	err := us.Db.QueryRow(`SELECT u.id, u.name, u.role, c.id, c.last_used_at FROM client_tokens c JOIN users u ON u.id = c.user_id WHERE c.token_hash = ?`, TokenID(token)).
		Scan(&u.ID, &u.Name, &u.Role, &id, &used)
	if err != nil {
		return nil
	}
	if now := time.Now(); now.Sub(time.UnixMilli(used)) > clientUseEvery {
		_, _ = us.Db.Exec(`UPDATE client_tokens SET last_used_at = ? WHERE id = ?`, now.UnixMilli(), id)
	}
	return &u
}

// Clients lists the apps connected to account userID, newest first.
func (us *UserStore) Clients(userID string) ([]Client, error) {
	rows, err := us.Db.Query(`SELECT id, name, created_at, last_used_at FROM client_tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Client{}
	for rows.Next() {
		var c Client
		if err := rows.Scan(&c.ID, &c.Name, &c.Created, &c.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RemoveClient disconnects one of account userID's apps.
func (us *UserStore) RemoveClient(userID, id string) error {
	res, err := us.Db.Exec(`DELETE FROM client_tokens WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errClientNotFound
	}
	return nil
}

// RemoveClientToken disconnects the app a token belongs to (the app signing
// itself out).
func (us *UserStore) RemoveClientToken(token string) {
	_, _ = us.Db.Exec(`DELETE FROM client_tokens WHERE token_hash = ?`, TokenID(token))
}

// IsClientNotFound reports whether err says the app isn't connected.
func IsClientNotFound(err error) bool {
	return errors.Is(err, errClientNotFound) || errors.Is(err, sql.ErrNoRows)
}
