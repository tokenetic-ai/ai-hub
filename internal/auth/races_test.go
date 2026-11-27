package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func raceStore(t *testing.T) *UserStore {
	t.Helper()
	s, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return NewUserStore(s.Db)
}

// TestOnlyOneFirstAdmin: setup pages racing to make the first admin make
// exactly one; the others are told AI Hub is set up.
func TestOnlyOneFirstAdmin(t *testing.T) {
	us := raceStore(t)
	var made atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := us.CreateFirst(fmt.Sprintf("root%d", i), "root-password", AccountAdmin)
			switch {
			case err == nil:
				made.Add(1)
			case !errors.Is(err, ErrSetupDone):
				t.Errorf("root%d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	list, err := us.List()
	if made.Load() != 1 || err != nil || len(list) != 1 || list[0].Role != AccountAdmin {
		t.Fatalf("made %d, accounts %+v %v", made.Load(), list, err)
	}
	if _, err := us.CreateFirst("late", "late-password", AccountAdmin); !errors.Is(err, ErrSetupDone) || UserErrStatus(err) != 409 {
		t.Errorf("after setup: %v", err)
	}
}

// TestParallelGuessesStayUnderTheLimit: a check in progress counts as a
// wrong password until it's done, so guesses sent all at once get no more
// tries than guesses sent one by one; a right password gives its try back.
func TestParallelGuessesStayUnderTheLimit(t *testing.T) {
	us := raceStore(t)
	now := time.Now()
	var tried atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			done, blocked := us.Attempt("10.0.0.9", now)
			if blocked {
				return
			}
			tried.Add(1)
			time.Sleep(20 * time.Millisecond) // the password check
			done(true)
		}()
	}
	close(start)
	wg.Wait()
	if tried.Load() != LoginFailLimit || !us.Blocked("10.0.0.9", now) {
		t.Fatalf("%d checks ran, blocked %v", tried.Load(), us.Blocked("10.0.0.9", now))
	}
	for range 3 * LoginFailLimit {
		done, blocked := us.Attempt("10.0.0.10", now)
		if blocked {
			t.Fatal("right passwords counted as wrong")
		}
		done(false)
	}
	if _, blocked := us.Attempt("10.0.0.9", now.Add(loginFailWindow+time.Second)); blocked {
		t.Error("still blocked after the window")
	}
}

// TestPasswordChecksTakeTurns: no more than maxPasswordChecks PBKDF2 runs
// at once; the next waits for a free turn.
func TestPasswordChecksTakeTurns(t *testing.T) {
	h, err := hashPassword("some-password")
	if err != nil {
		t.Fatal(err)
	}
	for range maxPasswordChecks {
		passwordTurns <- struct{}{}
	}
	ok := make(chan bool)
	go func() { ok <- checkPassword(h, "some-password") }()
	select {
	case <-ok:
		t.Fatal("a check ran with every turn taken")
	case <-time.After(100 * time.Millisecond):
	}
	<-passwordTurns
	if !<-ok {
		t.Error("the check failed")
	}
	for range maxPasswordChecks - 1 {
		<-passwordTurns
	}
}
