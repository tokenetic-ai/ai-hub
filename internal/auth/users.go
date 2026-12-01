package auth

import (
	"bufio"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// Accounts. An admin can do everything; a user only chats, with the models
// that are running. With no accounts in the database the manager is open as
// it always was and everyone is an admin. The first account is an admin: it
// takes over the chats made until then, and from then on everyone signs in.

const (
	AccountAdmin = "admin"
	AccountUser  = "user"

	SessionCookie     = "ai_hub_session"
	SessionTTL        = 30 * 24 * time.Hour
	SessionRenewAfter = 24 * time.Hour

	minPasswordLen = 8
	maxPasswordLen = 1024

	LoginFailLimit  = 10
	loginFailWindow = 5 * time.Minute
)

// Pbkdf2Iter is OWASP's figure for PBKDF2-HMAC-SHA256. Each hash keeps its
// own count, so raising it later doesn't break stored passwords.
var Pbkdf2Iter = 600_000

var userNameRe = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._@-]{0,63}$`)

var (
	ErrBadLogin     = errors.New("wrong name or password")
	errUserNotFound = errors.New("account not found")
	errNameTaken    = errors.New("that name is taken")
	errFirstAdmin   = errors.New("the first account must be an admin")
	// ErrSetupDone answers the setup page's call to make the first admin
	// once an account exists.
	ErrSetupDone = errors.New("AI Hub is set up already: sign in")
)

type User struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	CreatedAt int64  `json:"created_at,omitempty"`
	LastLogin int64  `json:"last_login,omitempty"`
	Chats     int    `json:"chats,omitempty"`
}

// OpenAdmin is everyone while there are no accounts; anonymous is a request
// that hasn't signed in.
var (
	OpenAdmin = &User{Role: AccountAdmin}
	Anonymous = &User{}
)

type UserCtxKey struct{}

// UserOf returns who made the request; the gate in ServeHTTP sets it on
// every request that reaches the mux.
func UserOf(r *http.Request) *User {
	if u, ok := r.Context().Value(UserCtxKey{}).(*User); ok && u != nil {
		return u
	}
	return Anonymous
}

func IsAdmin(r *http.Request) bool { return UserOf(r).Role == AccountAdmin }

// UserStore keeps accounts and sessions in the chat database. Every request
// reads its session from there, so a password set with -set-password while
// the manager runs counts at once.
type UserStore struct {
	Db *sql.DB
	// any is set once an account exists. An admin can't remove themselves,
	// so the last admin always stays and it never goes back.
	any atomic.Bool

	mu    sync.Mutex
	fails map[string]*BadKeyRun // client address -> wrong passwords this window

	// createMu makes the check for existing accounts and the insert one
	// step, so two setup pages can't both make the first admin.
	createMu sync.Mutex
}

func NewUserStore(db *sql.DB) *UserStore {
	return &UserStore{Db: db, fails: map[string]*BadKeyRun{}}
}

// Enabled reports whether there are accounts, so everyone has to sign in.
// A database error counts as yes: better locked than open.
func (us *UserStore) Enabled() bool {
	if us == nil {
		return false
	}
	if us.any.Load() {
		return true
	}
	var n int
	if err := us.Db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users)`).Scan(&n); err != nil {
		log.Printf("[auth] reading accounts: %v", err)
		return true
	}
	if n == 1 {
		us.any.Store(true)
	}
	return n == 1
}

// maxPasswordChecks caps the PBKDF2 runs at once in all of AI Hub: each is
// slow on purpose, and a flood of sign-ins could otherwise take every CPU.
// The rest wait their turn.
const maxPasswordChecks = 4

var passwordTurns = make(chan struct{}, maxPasswordChecks)

func pbkdf2Key(pw string, salt []byte, iter, n int) ([]byte, error) {
	passwordTurns <- struct{}{}
	defer func() { <-passwordTurns }()
	return pbkdf2.Key(sha256.New, pw, salt, iter, n)
}

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2Key(pw, salt, Pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", Pbkdf2Iter, enc(salt), enc(key)), nil
}

func checkPassword(stored, pw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2Key(pw, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash is checked for names that don't exist, so a wrong name takes as
// long as a wrong password.
var dummyHash = sync.OnceValue(func() string { h, _ := hashPassword("no such account"); return h })

// CleanUserName is name trimmed, or why it can't be an account's name.
func CleanUserName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !userNameRe.MatchString(name) {
		return "", errors.New("a name is 1 to 64 letters or digits, and may also have . _ @ - after the first")
	}
	return name, nil
}

// CheckNewPassword says why pw can't be a password, nil when it can.
func CheckNewPassword(pw string) error {
	if n := len([]rune(pw)); n < minPasswordLen || len(pw) > maxPasswordLen {
		return fmt.Errorf("a password needs at least %d characters", minPasswordLen)
	}
	return nil
}

func TokenID(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (us *UserStore) tx(fn func(*sql.Tx) error) error {
	tx, err := us.Db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Create adds an account. The first must be an admin; it reports first, and
// takes over the chats made while there were no accounts.
func (us *UserStore) Create(name, password, role string) (u User, first bool, err error) {
	return us.create(name, password, role, false)
}

// CreateFirst makes the first account, which must be an admin, for the
// setup page that nobody signed in calls; once an account exists it fails
// with ErrSetupDone.
func (us *UserStore) CreateFirst(name, password, role string) (User, error) {
	u, _, err := us.create(name, password, role, true)
	return u, err
}

func (us *UserStore) create(name, password, role string, onlyFirst bool) (u User, first bool, err error) {
	if name, err = CleanUserName(name); err != nil {
		return u, false, err
	}
	if role != AccountAdmin && role != AccountUser {
		return u, false, errors.New("role must be admin or user")
	}
	if err = CheckNewPassword(password); err != nil {
		return u, false, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return u, false, err
	}
	u = User{ID: store.NewID(), Name: name, Role: role, CreatedAt: store.NowMs()}
	us.createMu.Lock()
	defer us.createMu.Unlock()
	err = us.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
			return err
		}
		if onlyFirst && n > 0 {
			return ErrSetupDone
		}
		first = n == 0
		if first && role != AccountAdmin {
			return errFirstAdmin
		}
		if _, err := tx.Exec(`INSERT INTO users (id, name, role, pass, created_at) VALUES (?, ?, ?, ?, ?)`, u.ID, u.Name, u.Role, hash, u.CreatedAt); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return errNameTaken
			}
			return err
		}
		if first {
			for _, q := range []string{`UPDATE chats SET user_id = ? WHERE user_id = ''`, `UPDATE folders SET user_id = ? WHERE user_id = ''`, `UPDATE projects SET user_id = ? WHERE user_id = ''`} {
				if _, err := tx.Exec(q, u.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return User{}, false, err
	}
	us.any.Store(true)
	return u, first, nil
}

func (us *UserStore) Get(id string) (User, error) {
	var u User
	err := us.Db.QueryRow(`SELECT id, name, role, created_at, last_login FROM users WHERE id = ?`, id).Scan(&u.ID, &u.Name, &u.Role, &u.CreatedAt, &u.LastLogin)
	if errors.Is(err, sql.ErrNoRows) {
		return u, errUserNotFound
	}
	return u, err
}

func (us *UserStore) List() ([]User, error) {
	rows, err := us.Db.Query(`SELECT u.id, u.name, u.role, u.created_at, u.last_login, (SELECT COUNT(*) FROM chats c WHERE c.user_id = u.id)
		FROM users u ORDER BY u.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Name, &u.Role, &u.CreatedAt, &u.LastLogin, &u.Chats); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

type UserPatch struct {
	Name     *string `json:"name"`
	Role     *string `json:"role"`
	Password *string `json:"password"`
}

// Update renames an account, changes its role or sets its password; a new
// password signs it out everywhere except the session keep (a token ID).
func (us *UserStore) Update(id string, p UserPatch, keep string) (User, error) {
	var hash string
	if p.Password != nil {
		if err := CheckNewPassword(*p.Password); err != nil {
			return User{}, err
		}
		var err error
		if hash, err = hashPassword(*p.Password); err != nil {
			return User{}, err
		}
	}
	err := us.tx(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return errUserNotFound
		}
		if p.Name != nil {
			name, err := CleanUserName(*p.Name)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE users SET name = ? WHERE id = ?`, name, id); err != nil {
				if strings.Contains(err.Error(), "UNIQUE") {
					return errNameTaken
				}
				return err
			}
		}
		if p.Role != nil {
			if *p.Role != AccountAdmin && *p.Role != AccountUser {
				return errors.New("role must be admin or user")
			}
			if _, err := tx.Exec(`UPDATE users SET role = ? WHERE id = ?`, *p.Role, id); err != nil {
				return err
			}
		}
		if hash != "" {
			if _, err := tx.Exec(`UPDATE users SET pass = ? WHERE id = ?`, hash, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM client_tokens WHERE user_id = ?`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ? AND id != ?`, id, keep); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return us.Get(id)
}

// Remove deletes an account with its sessions, chats, folders and projects
// (their files go with docService.sweep).
func (us *UserStore) Remove(id string) error {
	return us.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM users WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errUserNotFound
		}
		for _, q := range []string{`DELETE FROM chats WHERE user_id = ?`, `DELETE FROM folders WHERE user_id = ?`, `DELETE FROM projects WHERE user_id = ?`} {
			if _, err = tx.Exec(q, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (us *UserStore) SignOutEverywhere(id string) error {
	if _, err := us.Db.Exec(`DELETE FROM client_tokens WHERE user_id = ?`, id); err != nil {
		return err
	}
	_, err := us.Db.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
	return err
}

// Login checks a name and password.
func (us *UserStore) Login(name, password string) (User, error) {
	var u User
	var hash string
	err := us.Db.QueryRow(`SELECT id, name, role, pass FROM users WHERE name = ?`, strings.TrimSpace(name)).Scan(&u.ID, &u.Name, &u.Role, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		checkPassword(dummyHash(), password)
		return User{}, ErrBadLogin
	}
	if err != nil {
		return User{}, err
	}
	if !checkPassword(hash, password) {
		return User{}, ErrBadLogin
	}
	_, _ = us.Db.Exec(`UPDATE users SET last_login = ? WHERE id = ?`, store.NowMs(), u.ID)
	return u, nil
}

// Verify checks account id's password.
func (us *UserStore) Verify(id, password string) bool {
	var hash string
	if us.Db.QueryRow(`SELECT pass FROM users WHERE id = ?`, id).Scan(&hash) != nil {
		return false
	}
	return checkPassword(hash, password)
}

// NewSession signs account userID in and returns the cookie's token. Only
// its hash is stored.
func (us *UserStore) NewSession(userID string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now()
	_, _ = us.Db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now.UnixMilli())
	_, err := us.Db.Exec(`INSERT INTO sessions (id, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		TokenID(token), userID, now.UnixMilli(), now.Add(SessionTTL).UnixMilli())
	return token, err
}

// Session returns the account a cookie's token is signed in as, and whether
// the session was just extended (the cookie should then be sent again).
func (us *UserStore) Session(token string) (*User, bool) {
	if token == "" || len(token) > 128 {
		return nil, false
	}
	id := TokenID(token)
	var u User
	var exp int64
	err := us.Db.QueryRow(`SELECT u.id, u.name, u.role, s.expires_at FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.id = ?`, id).
		Scan(&u.ID, &u.Name, &u.Role, &exp)
	if err != nil {
		return nil, false
	}
	now := time.Now()
	if now.UnixMilli() >= exp {
		_, _ = us.Db.Exec(`DELETE FROM sessions WHERE id = ?`, id)
		return nil, false
	}
	if time.UnixMilli(exp).Sub(now) > SessionTTL-SessionRenewAfter {
		return &u, false
	}
	_, _ = us.Db.Exec(`UPDATE sessions SET expires_at = ? WHERE id = ?`, now.Add(SessionTTL).UnixMilli(), id)
	return &u, true
}

func (us *UserStore) EndSession(token string) {
	_, _ = us.Db.Exec(`DELETE FROM sessions WHERE id = ?`, TokenID(token))
}

// Attempt reserves one password check from ip under the wrong-password
// limit. The check counts as wrong until done says otherwise, so guesses sent
// all at once get no more tries than guesses sent one by one. blocked is
// true, and nothing is reserved, when ip is at the limit; otherwise call
// done(wrong) once the password is checked.
func (us *UserStore) Attempt(ip string, now time.Time) (done func(wrong bool), blocked bool) {
	us.mu.Lock()
	defer us.mu.Unlock()
	run := us.runLocked(ip, now)
	if run.N >= LoginFailLimit {
		return nil, true
	}
	run.N++
	return func(wrong bool) {
		if wrong {
			return
		}
		us.mu.Lock()
		defer us.mu.Unlock()
		if us.fails[ip] == run && run.N > 0 {
			run.N--
		}
	}, false
}

// runLocked is ip's run of wrong passwords in the current window, a new one
// when the last has ended. us.mu must be held.
func (us *UserStore) runLocked(ip string, now time.Time) *BadKeyRun {
	if len(us.fails) > 4096 {
		for k, r := range us.fails {
			if now.Sub(r.Start) > loginFailWindow {
				delete(us.fails, k)
			}
		}
	}
	run := us.fails[ip]
	if run == nil || now.Sub(run.Start) > loginFailWindow {
		run = &BadKeyRun{Start: now}
		us.fails[ip] = run
	}
	return run
}

// Blocked is true for an address that sent too many wrong passwords lately.
func (us *UserStore) Blocked(ip string, now time.Time) bool {
	us.mu.Lock()
	defer us.mu.Unlock()
	run := us.fails[ip]
	return run != nil && now.Sub(run.Start) <= loginFailWindow && run.N >= LoginFailLimit
}

func SessionToken(r *http.Request) string {
	if c, err := r.Cookie(SessionCookie); err == nil {
		return c.Value
	}
	return ""
}

func SetSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: token, Path: "/", MaxAge: int(SessionTTL / time.Second),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil})
}

func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil})
}

// AuthPublic are what someone who hasn't signed in may load: the page, its
// files, signing in, and what an app needs to ask to be connected (what this
// hub is, asking for a code, and fetching its token once approved).
func AuthPublic(p string) bool {
	return p == "/" || strings.HasPrefix(p, "/static/") || p == "/api/auth/me" || p == "/api/auth/login" ||
		p == "/connect" || p == "/api/hello" || p == "/api/auth/device" || p == "/api/auth/device/token"
}

// OddPath is a path with dot segments or doubled slashes, which the mux
// cleans into another route: never allowed by a prefix.
func OddPath(p string) bool {
	return strings.Contains(p, "/../") || strings.Contains(p, "/./") || strings.Contains(p, "//") || strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "/.")
}

// UserMay reports whether a user who isn't an admin may make this request:
// chatting, their own chats and folders, what a chat uses (the image reader,
// the prompt enhancer, documents, voices, the microphone) and which models
// run. GPUs, logs,
// starting, stopping or changing anything is the admin's.
func UserMay(method, p string) bool {
	if OddPath(p) {
		return false
	}
	read := method == http.MethodGet || method == http.MethodHead
	switch p {
	case "/api/status", "/api/instances", "/api/metrics", "/api/settings", "/api/tools", "/api/cloud":
		// /api/cloud shows a user only their own cloud models and limit.
		return read
	case "/api/chats", "/api/extract", "/api/describe", "/api/enhance", "/api/transcribe", "/api/auth/logout", "/api/auth/password":
		return true
	case "/api/auth/device/approve", "/api/auth/clients":
		// Connecting an app to one's own account, and seeing or removing them.
		return true
	}
	if strings.HasPrefix(p, "/api/auth/clients/") {
		return method == http.MethodDelete
	}
	if strings.HasPrefix(p, "/api/chats/") {
		return true
	}
	if p == "/api/folders" {
		return read || method == http.MethodPost
	}
	if strings.HasPrefix(p, "/api/folders/") {
		return method == http.MethodPatch || method == http.MethodDelete
	}
	if strings.HasPrefix(p, "/api/attachments/") {
		return read
	}
	if rest, ok := strings.CutPrefix(p, "/api/instances/"); ok {
		name, action, _ := strings.Cut(rest, "/")
		if name == "" || name == "all" {
			return false
		}
		switch action {
		case "", "props":
			return read
		case "chat":
			return method == http.MethodPost
		case "warm":
			// Only for on-request models; handleWarm checks.
			return method == http.MethodPost
		}
	}
	return false
}

func LogName(s string) string { return strconv.Quote(textx.TruncateRunes(s, 64)) }

func UserErrStatus(err error) int {
	switch {
	case errors.Is(err, errUserNotFound):
		return http.StatusNotFound
	case errors.Is(err, errNameTaken), errors.Is(err, ErrSetupDone):
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// SetPasswordCLI is -set-password NAME: it sets an account's password, read
// from in, making NAME an admin account if there is none by that name. It
// signs the account out everywhere. For a forgotten password, or to require
// sign-in before anyone opens the page.
func SetPasswordCLI(dbPath, name string, in io.Reader, out io.Writer) error {
	name, err := CleanUserName(name)
	if err != nil {
		return err
	}
	if err := checkDBOwner(dbPath); err != nil {
		return err
	}
	pw, err := readNewPassword(name, in, out)
	if err != nil {
		return err
	}
	chatStore, err := store.OpenChatDB(dbPath)
	if err != nil {
		return err
	}
	defer chatStore.Close()
	us := NewUserStore(chatStore.Db)
	var id string
	switch err := chatStore.Db.QueryRow(`SELECT id FROM users WHERE name = ?`, name).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		u, first, err := us.Create(name, pw, AccountAdmin)
		if err != nil {
			return err
		}
		if first {
			fmt.Fprintf(out, "Admin account %s created in %s. Everyone signs in from now on; the chats so far are %s's.\n", u.Name, dbPath, u.Name)
		} else {
			fmt.Fprintf(out, "Admin account %s created in %s.\n", u.Name, dbPath)
		}
		return nil
	case err != nil:
		return err
	}
	if _, err := us.Update(id, UserPatch{Password: &pw}, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, "Password of %s set; it is signed out everywhere.\n", name)
	return nil
}

// readNewPassword reads the password twice from a terminal, without echo,
// or once (the first line) from a pipe.
func readNewPassword(name string, in io.Reader, out io.Writer) (string, error) {
	f, isFile := in.(*os.File)
	tty := false
	if isFile {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			tty = true
		}
	}
	br := bufio.NewReader(in)
	line := func() (string, error) {
		s, err := br.ReadString('\n')
		if err != nil && (err != io.EOF || s == "") {
			return "", errors.New("no password given on stdin")
		}
		return strings.TrimRight(s, "\r\n"), nil
	}
	if !tty {
		pw, err := line()
		if err != nil {
			return "", err
		}
		return pw, CheckNewPassword(pw)
	}
	stty := func(arg string) {
		c := exec.Command("stty", arg)
		c.Stdin = f
		_ = c.Run()
	}
	stty("-echo")
	defer stty("echo")
	fmt.Fprintf(out, "New password for %s: ", name)
	pw, err := line()
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	if err := CheckNewPassword(pw); err != nil {
		return "", err
	}
	fmt.Fprint(out, "Again: ")
	again, err := line()
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	if again != pw {
		return "", errors.New("the passwords don't match")
	}
	return pw, nil
}

type BadKeyRun struct {
	N     int
	Start time.Time
}
